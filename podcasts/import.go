package podcast

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	podfeed "github.com/it-is-i-lobster-tail/mediavault/podcasts/feed"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

const maxPodcastObject int64 = 512 << 20

var batchIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,96}$`)

type podReservation struct {
	Source      string   `json:"source"`
	ID          string   `json:"id"`
	Bytes       int64    `json:"bytes"`
	Expires     int64    `json:"expires"`
	EpisodeKeys []string `json:"episode_keys,omitempty"`
}

func atomicPodJSON(dir, name string, v any) error {
	f, e := os.CreateTemp(dir, ".pending-")
	if e != nil {
		return e
	}
	defer os.Remove(f.Name())
	e = json.NewEncoder(f).Encode(v)
	if e == nil {
		e = f.Sync()
	}
	e = errors.Join(e, f.Close())
	if e != nil {
		return e
	}
	if e = os.Rename(f.Name(), filepath.Join(dir, name)); e != nil {
		return e
	}
	return audiocore.SyncDir(dir)
}
func boundedDir(r *os.Root, name string, max int) ([]os.DirEntry, error) {
	f, e := r.Open(name)
	if e != nil {
		return nil, e
	}
	defer f.Close()
	es, e := f.ReadDir(max + 1)
	if e != nil && !errors.Is(e, io.EOF) {
		return nil, e
	}
	if len(es) > max {
		return nil, errors.New("directory entry limit exceeded")
	}
	return es, nil
}
func podText(s string, n int, multi bool) bool {
	if len(s) > n || !utf8.ValidString(s) {
		return false
	}
	return strings.IndexFunc(s, func(r rune) bool { return unicode.IsControl(r) && !(multi && (r == '\n' || r == '\t')) }) < 0
}
func (m *Module) ImportPodcasts(ctx context.Context) error {
	p := m.app.C.Podcasts
	if p == nil {
		return nil
	}
	m.podMu.Lock()
	defer m.podMu.Unlock()
	reports, e := os.OpenRoot(p.Reports)
	if e != nil {
		return e
	}
	defer reports.Close()
	input, e := os.OpenRoot(p.Staging)
	if e != nil {
		return e
	}
	defer input.Close()
	files, e := boundedDir(reports, ".", 4096)
	if e != nil {
		return e
	}
	type pending struct {
		name, source string
		generation   int64
	}
	var todo []pending
	var failed bool
	read := func(name string) (podfeed.Batch, error) {
		f, e := catalog.OpenRegular(reports, name)
		if e != nil {
			return podfeed.Batch{}, e
		}
		defer f.Close()
		return podfeed.ReadBatch(f)
	}
	for _, entry := range files {
		n := entry.Name()
		if !strings.HasSuffix(n, ".json") {
			continue
		}
		b, e := read(n)
		if e != nil || !batchIDPattern.MatchString(b.ID) || n != b.ID+".json" {
			failed = true
			continue
		}
		todo = append(todo, pending{n, b.Source, b.Generation})
	}
	slices.SortFunc(todo, func(a, b pending) int {
		if d := strings.Compare(a.source, b.source); d != 0 {
			return d
		}
		if a.generation < b.generation {
			return -1
		}
		if a.generation > b.generation {
			return 1
		}
		return strings.Compare(a.name, b.name)
	})
	for _, item := range todo {
		if e = ctx.Err(); e != nil {
			return e
		}
		b, err := read(item.name)
		if err != nil || b.ID+".json" != item.name || b.Source != item.source || b.Generation != item.generation {
			failed = true
			continue
		}
		if e = m.importPodcastBatch(ctx, input, b); e != nil {
			failed = true
		}
	}
	if e = m.issuePodcastReservations(ctx); e != nil {
		failed = true
	}
	if failed {
		return errors.New("one or more podcast runs need review")
	}
	return nil
}

func (m *Module) importPodcastBatch(ctx context.Context, input *os.Root, b podfeed.Batch) error {
	p := m.app.C.Podcasts
	var src PodcastSource
	for _, s := range p.Sources {
		if b.Source == s.ID {
			src = s
			break
		}
	}
	if b.Version != 1 || src.ID == "" || !batchIDPattern.MatchString(b.ID) || b.Generation <= 0 || len(b.Episodes) > 2000 || !podText(b.Title, 512, false) || !podText(b.Publisher, 512, false) {
		return invalid
	}
	raw, _ := json.Marshal(b)
	hash := fmt.Sprintf("%x", sha256.Sum256(raw))
	var previous string
	e := m.app.Read().QueryRowContext(ctx, "SELECT report_digest FROM podcast_receipts WHERE source=? AND batch=?", b.Source, b.ID).Scan(&previous)
	if e == nil {
		if previous != hash {
			return errors.New("changed committed report")
		}
		return m.podcastAck(src, b.ID)
	}
	if !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	var allowable int64
	if src.Online && b.Reservation != "" {
		rr, err := os.OpenRoot(p.Requests)
		if err != nil {
			return err
		}
		defer rr.Close()
		f, err := catalog.OpenRegular(rr, src.ID+".json")
		if err != nil {
			return err
		}
		var r podReservation
		err = audiocore.Decode(f, &r, 128<<10)
		f.Close()
		if err != nil || r.Source != src.ID || r.ID != b.Reservation || r.Expires != b.ReservationExpires || r.Expires <= time.Now().Unix() || r.Bytes < 0 {
			return errors.New("invalid or expired reservation")
		}
		allowable = r.Bytes
	} else if b.Reservation != "" || b.ReservationExpires != 0 {
		return invalid
	}
	var total int64
	seen := map[string]bool{}
	for _, x := range b.Episodes {
		if x.Key == "" || !podText(x.Key, 512, false) || seen[x.Key] || x.Title == "" || !podText(x.Title, 512, false) || !podText(x.Notes, 16384, true) || !podText(x.Published, 64, false) {
			return invalid
		}
		seen[x.Key] = true
		if x.Published != "" {
			if _, err := time.Parse(time.RFC3339, x.Published); err != nil {
				return invalid
			}
		}
		switch x.Status {
		case "available":
			if !audiocore.HashPattern.MatchString(x.Digest) || x.Bytes <= 0 || x.Bytes > maxPodcastObject || x.DurationMS <= 0 || x.DurationMS > 7*86400*1000 || (x.Codec != "mp3" && x.Codec != "aac" && x.Codec != "flac") || !filepath.IsLocal(x.File) || filepath.Clean(x.File) != x.File || !strings.HasPrefix(x.File, b.ID+"/") {
				return invalid
			}
			total += x.Bytes
		case "pending", "blocked", "unsupported":
			if x.File != "" || x.Digest != "" || x.Bytes != 0 || x.Codec != "" || x.DurationMS < 0 || x.DurationMS > 7*86400*1000 {
				return invalid
			}
		default:
			return invalid
		}
	}
	if !validImage(b.Artwork, b.ID) {
		return invalid
	}
	for _, x := range b.Episodes {
		if !validImage(x.Artwork, b.ID) {
			return invalid
		}
	}
	if src.Online && total > allowable {
		return errors.New("reservation does not cover batch")
	}
	if src.Online && b.Reservation != "" {
		var consumed int
		if e = m.app.Read().QueryRowContext(ctx, "SELECT count(*) FROM podcast_reservation_uses WHERE source=? AND reservation=?", src.ID, b.Reservation).Scan(&consumed); e != nil {
			return e
		}
		if consumed > 0 && total > 0 {
			return errors.New("reservation already consumed")
		}
	}

	// Images are verified and their renditions cached before the write; one
	// that fails is skipped (the show or episode keeps its previous image).
	showArt := m.importImage(ctx, input, b.Artwork)
	epArt := map[string]string{}
	for _, x := range b.Episodes {
		if x.Artwork != nil {
			epArt[x.Key] = m.importImage(ctx, input, x.Artwork)
		}
	}
	published := []string{}
	committed := false
	defer func() {
		if !committed {
			for _, n := range published {
				_ = os.Remove(n)
			}
		}
	}()
	e = m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := m.app.VerifyLibrary(ctx, tx, src.Library, audiocore.KindPodcast); e != nil {
			return e
		}
		before, err := catalogPrints(ctx, tx, "s.source=?", src.ID)
		if err != nil {
			return err
		}
		title := b.Title
		if title == "" {
			title = src.Title
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO podcast_shows(id,source,library,title,publisher) VALUES(?,?,?,?,?) ON CONFLICT(source) DO NOTHING", audiocore.NewID(), src.ID, src.Library, title, b.Publisher)
		if err != nil {
			return err
		}
		var show, library string
		var gen int64
		err = tx.QueryRowContext(ctx, "SELECT id,library,generation FROM podcast_shows WHERE source=?", src.ID).Scan(&show, &library, &gen)
		if err != nil {
			return err
		}
		if library != src.Library || b.Generation <= gen {
			return errors.New("unexpected source generation")
		}
		var used int64
		if err = tx.QueryRowContext(ctx, "SELECT coalesce(sum(size),0) FROM podcast_blobs WHERE library=? AND present=1", library).Scan(&used); err != nil {
			return err
		}
		dir := filepath.Join(p.Store, library)
		if err = os.Mkdir(dir, 0700); err == nil {
			if err = audiocore.SyncDir(p.Store); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrExist) {
			return err
		}
		for _, x := range b.Episodes {
			if _, err = tx.ExecContext(ctx, `INSERT INTO podcast_episodes(id,show_id,source_key,title,notes,published,seen_generation,status,artwork,added_ns) VALUES(?,?,?,?,?,?,?,?,?,?)
    ON CONFLICT(show_id,source_key) DO UPDATE SET title=excluded.title,notes=excluded.notes,published=excluded.published,seen_generation=excluded.seen_generation,status=CASE WHEN podcast_episodes.current_edition IS NULL THEN excluded.status ELSE podcast_episodes.status END,
    artwork=CASE WHEN excluded.artwork<>'' THEN excluded.artwork ELSE podcast_episodes.artwork END`, audiocore.NewID(), show, x.Key, x.Title, x.Notes, x.Published, podSeenGeneration(x.InFeed, b.Generation), x.Status, epArt[x.Key], nowNS()); err != nil {
				return err
			}
			if x.Status != "available" {
				continue
			}
			var present bool
			var bytes int64
			err = tx.QueryRowContext(ctx, "SELECT present,size FROM podcast_blobs WHERE library=? AND digest=?", library, x.Digest).Scan(&present, &bytes)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			if bytes != 0 && bytes != x.Bytes {
				return errors.New("digest length mismatch")
			}
			if !present {
				if used+x.Bytes > p.MaxBytes || audiocore.FreeBytes(p.Store) < uint64(x.Bytes)+32<<20 {
					return errors.New("podcast media capacity exceeded")
				}
				n := filepath.Join(dir, x.Digest)
				mt, err := copyPodcastFile(ctx, input, x.File, n, x.Digest, x.Bytes)
				if err != nil {
					return err
				}
				published = append(published, n)
				if _, err = tx.ExecContext(ctx, `INSERT INTO podcast_blobs VALUES(?,?,?,?,1) ON CONFLICT(library,digest) DO UPDATE SET present=1,mtime=excluded.mtime`, library, x.Digest, x.Bytes, mt); err != nil {
					return err
				}
				used += x.Bytes
			}
			var episode, edition string
			if err = tx.QueryRowContext(ctx, "SELECT id FROM podcast_episodes WHERE show_id=? AND source_key=?", show, x.Key).Scan(&episode); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, "INSERT INTO podcast_editions VALUES(?,?,?,?,?) ON CONFLICT(episode,digest) DO NOTHING", audiocore.NewID(), episode, x.Digest, x.Codec, x.DurationMS); err != nil {
				return err
			}
			if err = tx.QueryRowContext(ctx, "SELECT id FROM podcast_editions WHERE episode=? AND digest=?", episode, x.Digest).Scan(&edition); err != nil {
				return err
			}
			_, err = tx.ExecContext(ctx, "UPDATE podcast_episodes SET current_edition=coalesce(current_edition,?),status='available' WHERE id=? AND (current_edition IS NULL OR current_edition=?)", edition, episode, edition)
			if err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE podcast_shows SET generation=?,title=?,publisher=?,refreshed=?,artwork=CASE WHEN ?<>'' THEN ? ELSE artwork END WHERE id=?", b.Generation, title, b.Publisher, time.Now().Unix(), showArt, showArt, show); err != nil {
			return err
		}
		if err = m.logCatalog(ctx, tx, before, "s.source=?", src.ID); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, "INSERT INTO podcast_receipts VALUES(?,?,?,?,?)", src.ID, b.ID, b.Generation, hash, time.Now().Unix()); err != nil {
			return err
		}
		if src.Online && total > 0 {
			_, err = tx.ExecContext(ctx, "INSERT INTO podcast_reservation_uses VALUES(?,?)", src.ID, b.Reservation)
		}
		return err
	})
	if e != nil {
		return e
	}
	committed = true
	if src.Online {
		if e = m.evictPodcast(ctx, src.Library, 0); e != nil {
			return e
		}
	}
	return m.podcastAck(src, b.ID)
}
func copyPodcastFile(ctx context.Context, root *os.Root, src, dest, digest string, size int64) (int64, error) {
	in, e := catalog.OpenRegular(root, src)
	if e != nil {
		return 0, e
	}
	defer in.Close()
	st, e := in.Stat()
	if e != nil || st.Size() != size {
		return 0, errors.New("podcast file length mismatch")
	}
	out, e := os.CreateTemp(filepath.Dir(dest), ".copy-")
	if e != nil {
		return 0, e
	}
	defer os.Remove(out.Name())
	defer out.Close()
	h := sha256.New()
	n, e := io.Copy(io.MultiWriter(out, h), io.LimitReader(audiocore.ContextReader{Ctx: ctx, R: in}, size+1))
	if e != nil || n != size || hex.EncodeToString(h.Sum(nil)) != digest {
		return 0, errors.New("podcast file digest mismatch")
	}
	if e = out.Sync(); e != nil {
		return 0, e
	}
	st, e = out.Stat()
	if e != nil {
		return 0, e
	}
	if e = out.Close(); e != nil {
		return 0, e
	}
	if e = os.Rename(out.Name(), dest); e != nil {
		return 0, e
	}
	if e = audiocore.SyncDir(filepath.Dir(dest)); e != nil {
		_ = os.Remove(dest)
		return 0, e
	}
	return st.ModTime().UnixNano(), nil
}
func (m *Module) podcastAck(s PodcastSource, batch string) error {
	if !s.Online {
		return nil
	}
	dir := filepath.Join(m.app.C.Podcasts.Requests, "acks")
	if e := os.Mkdir(dir, 0750); e != nil && !errors.Is(e, os.ErrExist) {
		return e
	}
	return atomicPodJSON(dir, batch+".json", map[string]string{"source": s.ID, "id": batch})
}

func (m *Module) issuePodcastReservations(ctx context.Context) error {
	p := m.app.C.Podcasts
	if p.Requests == "" {
		return nil
	}
	rr, e := os.OpenRoot(p.Requests)
	if e != nil {
		return e
	}
	defer rr.Close()
	count := map[string]int64{}
	var totalSources int64
	for _, s := range p.Sources {
		if s.Online {
			count[s.Library]++
			totalSources++
		}
	}
	for _, s := range p.Sources {
		if !s.Online {
			continue
		}
		var old podReservation
		if f, e := catalog.OpenRegular(rr, s.ID+".json"); e == nil {
			_ = audiocore.Decode(f, &old, 128<<10)
			f.Close()
		}
		if old.Source == s.ID && old.Expires > time.Now().Unix()+3600 {
			var uses int
			if e = m.app.Read().QueryRowContext(ctx, "SELECT count(*) FROM podcast_reservation_uses WHERE source=? AND reservation=?", s.ID, old.ID).Scan(&uses); e != nil {
				return e
			}
			if uses == 0 {
				continue
			}
		}
		var used int64
		if e = m.app.Read().QueryRowContext(ctx, "SELECT coalesce(sum(size),0) FROM podcast_blobs WHERE present=1 AND library=?", s.Library).Scan(&used); e != nil {
			return e
		}
		free := max(0, int64(audiocore.FreeBytes(p.Store))-(64<<20))
		capacity := max(0, min((p.MaxBytes-used)/count[s.Library], free/totalSources, 2*maxPodcastObject))
		viewers, e := m.viewers(ctx, s.Library)
		if e != nil {
			return e
		}
		rows, e := m.app.Read().QueryContext(ctx, `SELECT DISTINCT ep.source_key FROM podcast_episodes ep JOIN podcast_shows s ON s.id=ep.show_id
 JOIN podcast_states st ON st.episode=ep.id AND st.pin=1 AND (s.id||':'||st.account) IN (SELECT value FROM json_each(?))
 LEFT JOIN podcast_editions d ON d.id=ep.current_edition LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest
 WHERE s.source=? AND coalesce(b.present,0)=0 ORDER BY ep.source_key LIMIT 50`, viewers, s.ID)
		if e != nil {
			return e
		}
		keys := []string{}
		for rows.Next() {
			var k string
			if e = rows.Scan(&k); e != nil {
				rows.Close()
				return e
			}
			keys = append(keys, k)
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
		if e = atomicPodJSON(p.Requests, s.ID+".json", podReservation{s.ID, audiocore.NewID(), capacity, time.Now().Add(4 * time.Hour).Unix(), keys}); e != nil {
			return e
		}
	}
	return nil
}

func podSeenGeneration(present bool, gen int64) int64 {
	if present {
		return gen
	}
	return 0
}

func validImage(a *podfeed.Artwork, batch string) bool {
	return a == nil || filepath.IsLocal(a.File) && filepath.Clean(a.File) == a.File && strings.HasPrefix(a.File, batch+"/") && audiocore.HashPattern.MatchString(a.Digest) &&
		a.Bytes > 0 && a.Bytes <= podfeed.MaxArtwork && (a.Type == "image/jpeg" || a.Type == "image/png")
}

// importImage verifies a staged show or episode image (size, digest and the
// sniffed JPEG/PNG type) and caches its renditions through the confined
// ffmpeg. It returns the artwork hash, or "" when the image is unusable;
// that never fails the import.
func (m *Module) importImage(ctx context.Context, input *os.Root, a *podfeed.Artwork) string {
	if a == nil {
		return ""
	}
	if m.app.HasArtwork(a.Digest) {
		return a.Digest
	}
	f, e := catalog.OpenRegular(input, a.File)
	if e != nil {
		m.app.Log.Warn("podcast_artwork_unavailable")
		return ""
	}
	b, e := io.ReadAll(io.LimitReader(f, podfeed.MaxArtwork+1))
	f.Close()
	sum := sha256.Sum256(b)
	if e != nil || int64(len(b)) != a.Bytes || hex.EncodeToString(sum[:]) != a.Digest || http.DetectContentType(b) != a.Type {
		m.app.Log.Warn("podcast_artwork_rejected")
		return ""
	}
	if e = m.app.StoreArtwork(ctx, a.Digest, b); e != nil {
		m.app.Log.Warn("podcast_artwork_failed")
		return ""
	}
	return a.Digest
}
