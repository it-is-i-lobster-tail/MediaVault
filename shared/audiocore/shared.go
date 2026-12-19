package audiocore

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
	"github.com/it-is-i-lobster-tail/mediavault/shared/warmcache"
)

// Kind-neutral routes composed from the module providers: home, sync and
// artwork (search is in search.go). Core never reads module tables;
// modules supply items.

// Wrap is the contract's CatalogItem wrapper {"kind": kind, member: object}.
func Wrap(kind, member string, v any) map[string]any {
	return map[string]any{"kind": kind, member: v}
}

// Timestamp formats Unix nanoseconds as the contract's RFC 3339 UTC seconds.
func Timestamp(ns int64) string {
	return time.Unix(0, ns).UTC().Truncate(time.Second).Format(time.RFC3339)
}

func kindSet(raw string, allowed []string) (map[string]bool, string, error) {
	if raw == "" {
		return nil, "", nil
	}
	set := map[string]bool{}
	for _, k := range strings.Split(raw, ",") {
		if !slices.Contains(allowed, k) || set[k] {
			return nil, "", ErrInvalid
		}
		set[k] = true
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return set, strings.Join(keys, ","), nil
}

func limitParam(r *http.Request, def, max int) (int, error) {
	s := r.URL.Query().Get("limit")
	if s == "" {
		return def, nil
	}
	v, e := strconv.Atoi(s)
	if e != nil || v < 1 || v > max {
		return 0, ErrInvalid
	}
	return v, nil
}

func (a *App) home(w http.ResponseWriter, r *http.Request, p Principal) error {
	lim, e := limitParam(r, 20, 50)
	if e != nil {
		return e
	}
	var all []HomeItem
	for _, m := range a.modules {
		if h, ok := m.(HomeProvider); ok && serves(r.Context(), m) {
			items, e := h.Home(r.Context(), p, lim)
			if e != nil {
				return e
			}
			all = append(all, items...)
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].UpdatedNS > all[j].UpdatedNS })
	added, played, cont := []any{}, []any{}, []any{}
	for _, h := range all {
		item := h.Item
		if item == nil {
			continue // only complete CatalogItem objects are listed (see search)
		}
		switch h.Section {
		case "continue":
			if len(cont) < lim {
				c := map[string]any{"item": item, "position_ms": h.PositionMS, "updated_at": Timestamp(h.UpdatedNS)}
				if h.TrackID != "" {
					c["track_id"] = h.TrackID
				}
				if h.EditionID != "" {
					c["edition_id"] = h.EditionID
				}
				cont = append(cont, c)
			}
		case "played", "recent":
			if len(played) < lim {
				played = append(played, item)
			}
		case "added":
			if len(added) < lim {
				added = append(added, item)
			}
		}
	}
	JSON(w, 200, map[string]any{"recently_added": added, "recently_played": played, "continue_listening": cont})
	return nil
}

var syncKinds = []string{"library", "artist", "album", "music_track", "genre", "book", "show", "episode", "playlist", "favourite",
	"book_progress", "book_bookmark", "episode_progress", "episode_bookmark", "episode_queue"}

type syncGrantsKey struct{}

// syncGrants are the grant lists of the incoming sync cursor (prev) and of
// the one being issued (next), so module cursors need not repeat them.
type syncGrants struct{ prev, next []string }

// CompactSynced lets a module cursor omit its synced-library list when it
// equals the grant list the outer sync cursor carries: it returns an empty
// list and true. Otherwise it returns synced and false.
func CompactSynced(ctx context.Context, synced []string) ([]string, bool) {
	g, ok := ctx.Value(syncGrantsKey{}).(syncGrants)
	if ok && len(synced) > 0 && slices.Equal(synced, g.next) {
		return []string{}, true
	}
	return synced, false
}

// ExpandSynced restores a list CompactSynced omitted: the grant list of the
// sync cursor the module cursor came back in. ok is false when there is
// none (the cursor is then unusable).
func ExpandSynced(ctx context.Context, synced []string, all bool) ([]string, bool) {
	if !all {
		return synced, true
	}
	g, ok := ctx.Value(syncGrantsKey{}).(syncGrants)
	if !ok || len(g.prev) == 0 {
		return nil, false
	}
	return slices.Clone(g.prev), true
}

type syncCursor struct {
	V       int               `json:"v"`
	Kinds   string            `json:"k"`
	Account string            `json:"a"`
	Grants  []string          `json:"g"`
	Modules map[string]string `json:"m"`
	// Off names the enabled modules the cursor was issued without (through
	// the edge, those whose service is off there). A cursor is good only
	// for requests with the same set: a module left out has sent nothing
	// meanwhile, so the client starts again rather than resume without it.
	Off      []string `json:"o,omitempty"`
	Snapshot bool     `json:"s,omitempty"`
}

// offModules names the enabled modules that do not serve the request of
// ctx, in registration order; nil when every one does.
func (a *App) offModules(ctx context.Context) []string {
	var out []string
	for _, m := range a.modules {
		if enabled(m) && !serves(ctx, m) {
			out = append(out, m.Name())
		}
	}
	return out
}

func (a *App) visibleMedia(ctx context.Context, lib string) ([]string, bool) {
	f, ok := a.Folders()[lib]
	return []string{f.Kind}, ok && kindOn(ctx, f.Kind)
}

// VisibleLibraries is libs without the libraries the request of ctx may
// not see (visibleMedia), in the same order. The change feeds track
// these grants, so a sync cursor names no library of a service that is
// off; directly it is libs.
func (a *App) VisibleLibraries(ctx context.Context, libs []string) []string {
	return slices.DeleteFunc(append([]string{}, libs...), func(lib string) bool {
		_, ok := a.visibleMedia(ctx, lib)
		return !ok
	})
}

func (a *App) sync(w http.ResponseWriter, r *http.Request, p Principal) error {
	ctx := r.Context()
	kinds, kindKey, e := kindSet(r.URL.Query().Get("kinds"), syncKinds)
	if e != nil {
		return e
	}
	lim, e := limitParam(r, 200, 500)
	if e != nil {
		return e
	}
	// No cursor starts a full snapshot; a cursor continues exactly the state
	// it encodes (decoded into a zero value, so an omitted "s" is false).
	off := a.offModules(ctx)
	cur := syncCursor{V: 1, Kinds: kindKey, Account: syncAccount(p.AccountID), Modules: map[string]string{}, Off: off, Snapshot: true}
	if raw := r.URL.Query().Get("cursor"); raw != "" {
		var got syncCursor
		b, ok := a.openSyncCursor(p.AccountID, raw)
		if !ok {
			return ErrCursorExpired
		}
		// Only authenticated references can fetch state. Inline cursors from
		// earlier releases still decode directly.
		if len(b) == sha256.Size+1 && b[0] == '@' {
			var payload string
			err := a.db.QueryRowContext(ctx, "SELECT payload FROM audio_sync_cursors WHERE account_id=? AND digest=? AND expires_at>?", p.AccountID, hex.EncodeToString(b[1:]), time.Now().Unix()).Scan(&payload)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrCursorExpired
			}
			if err != nil {
				return err
			}
			b = []byte(payload)
		}
		if Decode(strings.NewReader(string(b)), &got, int64(len(b))) != nil || got.V != 1 || got.Modules == nil || got.Grants == nil {
			return ErrCursorExpired
		}
		// A cursor belongs to the account that received it, to its kinds
		// and to the modules that served it.
		if got.Kinds != kindKey || got.Account != cur.Account || !slices.Equal(got.Off, off) {
			return ErrCursorExpired
		}
		cur = got
	}
	granted := a.VisibleLibraries(ctx, p.Scope.View.Libraries)
	changes := []any{}
	var seen []Change
	want := func(k string) bool { return kinds == nil || kinds[k] }
	// Advance library membership only for changes that fit on this page.
	nextLibs := []string{}
	for _, lib := range cur.Grants {
		if slices.Contains(granted, lib) || len(changes) == lim {
			nextLibs = append(nextLibs, lib)
			continue
		}
		if want("library") {
			changes = append(changes, map[string]any{"op": "delete", "kind": "library", "id": lib, "reason": "access_revoked"})
		}
	}
	for _, lib := range granted {
		if len(changes) == lim {
			break
		}
		if slices.Contains(cur.Grants, lib) {
			continue
		}
		nextLibs = append(nextLibs, lib)
		if want("library") {
			media, _ := a.visibleMedia(ctx, lib)
			var name string
			if err := a.db.QueryRowContext(ctx, "SELECT name FROM libraries WHERE id=?", lib).Scan(&name); err != nil {
				return err
			}
			changes = append(changes, map[string]any{"op": "upsert", "kind": "library", "id": lib, "reason": "access_granted",
				"library": map[string]any{"library_id": lib, "name": name, "media": media}})
		}
	}
	slices.Sort(nextLibs)
	granted = nextLibs
	ctx = context.WithValue(ctx, syncGrantsKey{}, syncGrants{prev: cur.Grants, next: granted})
	cur.Grants = granted
	more := false
	for _, m := range a.modules {
		f, ok := m.(ChangeFeed)
		if !ok || !serves(ctx, m) {
			continue
		}
		// A module with no room left is still called (limit 0) so it
		// re-encodes its cursor against the grant list being issued.
		room := max(lim-len(changes), 0)
		if room == 0 {
			more = true
		}
		list, next, again, e := f.ChangesSince(ctx, p, cur.Modules[m.Name()], room)
		if e != nil {
			return e
		}
		cur.Modules[m.Name()] = next
		more = more || again
		for _, c := range list {
			if !want(c.Kind) {
				continue
			}
			v := map[string]any{"op": "upsert", "kind": c.Kind, "id": c.ID}
			if c.Removed {
				var one int
				err := a.db.QueryRowContext(ctx, "SELECT 1 FROM audio_sync_seen WHERE account_id=? AND kind=? AND item_id=? LIMIT 1", p.AccountID, c.Kind, c.ID).Scan(&one)
				if errors.Is(err, sql.ErrNoRows) {
					continue
				}
				if err != nil {
					return err
				}
				v["op"] = "delete"
			} else if c.Item != nil {
				seen = append(seen, c)
				for _, scope := range c.Also {
					extra := c
					extra.Scope = scope
					seen = append(seen, extra)
				}
				member := c.Member
				if member == "" {
					member = "item"
				}
				v[member] = c.Item
			}
			if c.Reason != "" {
				v["reason"] = c.Reason
			}
			changes = append(changes, v)
		}
	}
	snapshot := cur.Snapshot
	cur.Snapshot = more && snapshot
	b, _ := json.Marshal(cur)
	next := a.sealSyncCursor(p.AccountID, b)
	// Keep small cursors stateless. Large checkpoints are content addressed
	// so another device advancing never overwrites an earlier page.
	overflow := len(next) > 2048
	if len(seen) > 0 || overflow {
		if err := a.Write(ctx, func(tx *sql.Tx) error {
			if overflow {
				digest := sha256.Sum256(b)
				next = a.sealSyncCursor(p.AccountID, append([]byte{'@'}, digest[:]...))
				_, err := tx.ExecContext(ctx, `INSERT INTO audio_sync_cursors(account_id,digest,payload,expires_at) VALUES(?,?,?,?)
 ON CONFLICT(account_id,digest) DO UPDATE SET expires_at=excluded.expires_at`, p.AccountID, hex.EncodeToString(digest[:]), string(b), time.Now().Add(ChangeRetention).Unix())
				if err != nil {
					return err
				}
			}
			for _, c := range seen {
				if _, e := tx.ExecContext(ctx, "INSERT INTO audio_sync_seen(account_id,scope,kind,item_id) VALUES(?,?,?,?) ON CONFLICT DO NOTHING", p.AccountID, c.Scope, c.Kind, c.ID); e != nil {
					return e
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	JSON(w, 200, map[string]any{"changes": changes, "next_cursor": next, "has_more": more, "full_snapshot": snapshot})
	return nil
}

// syncTagLen is the length of a sync cursor's authentication tag.
const syncTagLen = 16

// syncTag is HMAC-SHA256 (truncated) over the cursor payload, bound to the
// account, under the key file's sync-cursor key. Open checked the key and
// the App holds its own copy, which nothing zeroes, so it cannot fail.
func (a *App) syncTag(account string, payload []byte) []byte {
	msg := append([]byte("mediavault-audio-sync-cursor\x00"), account...)
	msg = append(append(msg, 0), payload...)
	t, e := a.syncKey.MAC(sha256.New, msg)
	if e != nil {
		panic(e)
	}
	return t[:syncTagLen]
}

// sealSyncCursor encodes tag||payload as unpadded base64url.
func (a *App) sealSyncCursor(account string, payload []byte) string {
	return base64.RawURLEncoding.EncodeToString(append(a.syncTag(account, payload), payload...))
}

// openSyncCursor returns the payload of a cursor this server issued to
// account; anything else (forged, altered, another account's, truncated,
// pre-tag format) is not ok.
func (a *App) openSyncCursor(account, raw string) ([]byte, bool) {
	if len(raw) > 2048 {
		return nil, false
	}
	b, e := base64.RawURLEncoding.DecodeString(raw)
	if e != nil || len(b) <= syncTagLen {
		return nil, false
	}
	tag, payload := b[:syncTagLen], b[syncTagLen:]
	return payload, hmac.Equal(tag, a.syncTag(account, payload))
}

// syncAccount binds a sync cursor to its account without carrying the id.
func syncAccount(account string) string {
	h := sha256.Sum256([]byte("mediavault-audio-sync-cursor\x00" + account))
	return hex.EncodeToString(h[:8])
}

// ArtworkSizes are the longest-edge pixel sizes stored for every artwork
// hash; the largest is served when no size is requested. Images are never
// upscaled.
var ArtworkSizes = []int{1200, 600, 300, 96}

// ArtworkGridSizes are the sizes the apps' grids and lists show, smallest
// first: the ones the warm-up reads after start-up.
var ArtworkGridSizes = []int{96, 300}

// ArtworkPath is the cached JPEG of hash at size below the state directory.
func (a *App) ArtworkPath(hash string, size int) string {
	return filepath.Join(a.C.StateDir, "artwork", hash[:2], hash+artworkSuffix(size))
}

// artworkSuffix is how the file name of an artwork size ends.
func artworkSuffix(size int) string { return "-" + strconv.Itoa(size) + ".jpg" }

// WarmArtwork reads the grid sizes of artwork once (artwork_warm_bytes),
// through a root on the state directory, so that a restart does not leave
// every thumbnail cold. It returns when done or soon after ctx ends.
func (a *App) WarmArtwork(ctx context.Context) {
	budget := a.C.ArtworkWarmBudget()
	if budget <= 0 {
		return
	}
	root, e := os.OpenRoot(a.C.StateDir)
	if e != nil {
		a.Log.Warn("artwork warm-up: open the state directory", "error", logging.Pathless(e))
		return
	}
	defer root.Close()
	suffixes := make([]string, len(ArtworkGridSizes))
	for i, s := range ArtworkGridSizes {
		suffixes[i] = artworkSuffix(s)
	}
	warmcache.Warm(ctx, root, warmcache.Options{
		Label: "audio artwork", Dir: "artwork", Suffixes: suffixes, Budget: budget,
		Delay: warmcache.DefaultDelay, Pause: warmcache.DefaultPause, Logger: a.Log,
	})
}

// HasArtwork reports whether every size of hash is cached.
func (a *App) HasArtwork(hash string) bool {
	for _, s := range ArtworkSizes {
		if st, e := os.Stat(a.ArtworkPath(hash, s)); e != nil || !st.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// StoreArtwork verifies image against hash and caches every size as JPEG,
// resized by the configured ffmpeg confined to one descriptor, the file
// protocol and still-image demuxers. Files are written atomically.
func (a *App) StoreArtwork(ctx context.Context, hash string, image []byte) error {
	sum := sha256.Sum256(image)
	if !HashPattern.MatchString(hash) || hex.EncodeToString(sum[:]) != hash || len(image) > catalog.MaxArtworkBytes {
		return errors.New("artwork does not match its hash")
	}
	ffmpeg := a.C.FFmpegPath()
	if st, e := os.Stat(ffmpeg); e != nil || !st.Mode().IsRegular() {
		return errors.New("ffmpeg unavailable")
	}
	src, e := os.CreateTemp(a.C.ScratchDir, ".artwork-")
	if e != nil {
		return e
	}
	defer os.Remove(src.Name())
	defer src.Close()
	if _, e = src.Write(image); e != nil {
		return e
	}
	dir := filepath.Dir(a.ArtworkPath(hash, ArtworkSizes[0]))
	if e = os.MkdirAll(dir, 0700); e != nil {
		return e
	}
	for _, size := range ArtworkSizes {
		n := strconv.Itoa(size)
		out, e := catalog.RunConfined(ctx, ffmpeg, src, 8<<20, 30*time.Second, "-nostdin", "-v", "error", "-protocol_whitelist", "file",
			"-format_whitelist", "png_pipe,jpeg_pipe,webp_pipe,bmp_pipe,gif_pipe", "-i", catalog.FDPath(), "-frames:v", "1",
			"-vf", "scale=w='min("+n+",iw)':h='min("+n+",ih)':force_original_aspect_ratio=decrease", "-f", "mjpeg", "-q:v", "3", "pipe:1")
		if e != nil || len(out) < 4 || out[0] != 0xff || out[1] != 0xd8 {
			return errors.New("artwork resize failed")
		}
		tmp, e := os.CreateTemp(dir, ".tmp-")
		if e != nil {
			return e
		}
		_, e = tmp.Write(out)
		if e == nil {
			e = tmp.Sync()
		}
		if e2 := tmp.Close(); e == nil {
			e = e2
		}
		if e == nil {
			e = os.Rename(tmp.Name(), a.ArtworkPath(hash, size))
		}
		if e != nil {
			os.Remove(tmp.Name())
			return e
		}
	}
	return nil
}

func (a *App) artwork(w http.ResponseWriter, r *http.Request, p Principal) error {
	hash := r.PathValue("hash")
	size := ArtworkSizes[0]
	if s := r.URL.Query().Get("size"); s != "" {
		v, e := strconv.Atoi(s)
		if e != nil || !slices.Contains(ArtworkSizes, v) {
			return ErrInvalid
		}
		size = v
	}
	if !HashPattern.MatchString(hash) {
		return ErrInvalid
	}
	visible := false
	for _, m := range a.modules {
		if v, ok := m.(ArtworkProvider); ok && serves(r.Context(), m) && !visible {
			ok, e := v.ArtworkVisible(r.Context(), p, hash)
			if e != nil {
				return e
			}
			visible = ok
		}
	}
	if !visible {
		return ErrNotFound
	}
	f, e := os.Open(a.ArtworkPath(hash, size))
	if e != nil {
		return ErrNotFound
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil {
		return e
	}
	w.Header().Set("Cache-Control", "private, max-age=31536000, immutable")
	w.Header().Set("Content-Type", "image/jpeg")
	// Renditions are small and immutable: always whole (200 or 304, the
	// only answers the spec gives them), never partial, so Range,
	// If-Range and If-Match are ignored.
	r = r.Clone(r.Context())
	r.Header.Del("Range")
	r.Header.Del("If-Range")
	r.Header.Del("If-Match")
	e = httprange.ServeRange(w, r, st.Size(), httprange.ETag(hash+"-"+strconv.Itoa(size)), httprange.RangeOptions{}, func(httprange.ByteRange) (io.ReadCloser, error) {
		return io.NopCloser(f), nil
	})
	if e != nil && r.Context().Err() == nil {
		// Only a failure after the status line is left: abort rather than
		// end a truncated 200 cleanly. A client that left needs nothing.
		panic(http.ErrAbortHandler)
	}
	return nil
}

// SyncDir fsyncs a directory after a rename or create inside it.
func SyncDir(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
