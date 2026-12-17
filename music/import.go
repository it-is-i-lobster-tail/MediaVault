package music

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// Import applies the library's published music manifest. A rejected
// manifest keeps the previous catalog; large removals need the offline
// approval of its digest, as for audiobooks.
func (m *Module) Import(ctx context.Context, lib string) error {
	return m.app.TrackScan(m.app.C.ScanKey(lib, audiocore.KindMusic), func(status *string) error { return m.importManifest(ctx, lib, status) })
}

// Change-feed entries older than this are pruned; older cursors expire.
const feedRetention = 180 * 24 * time.Hour

func shuffleKey() int64 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return int64(binary.BigEndian.Uint32(b[:]) >> 1)
}

func readManifest(a *audiocore.App, name string) (catalog.Manifest, string, error) {
	exchange, e := os.OpenRoot(a.C.ExchangeDir)
	if e != nil {
		return catalog.Manifest{}, "", e
	}
	defer exchange.Close()
	f, e := catalog.OpenRegular(exchange, name)
	if e != nil {
		return catalog.Manifest{}, "", e
	}
	b, e := io.ReadAll(io.LimitReader(f, catalog.MaxMusicManifestBytes+1))
	f.Close()
	if e != nil {
		return catalog.Manifest{}, "", e
	}
	mf, e := catalog.DecodeBytes(b)
	sum := sha256.Sum256(b)
	return mf, hex.EncodeToString(sum[:]), e
}

type oldTrack struct {
	Existing
	fp      string
	artists []string
	genres  []string
}

// plan is the catalog a manifest implies, before it is written.
type plan struct {
	ids     []string         // incoming index -> logical track
	tracks  map[string][]int // logical track -> incoming indexes
	def     map[string]int   // logical track -> default incoming index
	groups  []catalog.MusicTrack
	grouped []Grouped
	fresh   map[string]bool
}

func (m *Module) importManifest(ctx context.Context, lib string, status *string) error {
	a := m.app
	rootPath := a.C.LibraryRoot(lib, audiocore.KindMusic)
	if rootPath == "" {
		return errors.New("unknown music library")
	}
	primary := a.C.LibraryKind(lib) == audiocore.KindMusic
	mf, manifestDigest, e := readManifest(a, catalog.ManifestFile(lib, audiocore.KindMusic, primary))
	if errors.Is(e, os.ErrNotExist) {
		return e
	}
	if e != nil || !mf.Complete || mf.LibraryID != lib || mf.MediaKind != audiocore.KindMusic {
		return errors.New("incomplete or invalid manifest")
	}
	var previous int64
	var lastDigest string
	var unapproved, peak int
	e = a.Read().QueryRowContext(ctx, "SELECT generation,digest,unapproved_removed,peak_tracks FROM music_scans WHERE library_id=?", lib).Scan(&previous, &lastDigest, &unapproved, &peak)
	if e != nil && !errors.Is(e, sql.ErrNoRows) {
		return e
	}
	if mf.Generation == previous && manifestDigest == lastDigest {
		return nil
	}
	if mf.Generation <= previous {
		return errors.New("nonmonotonic manifest")
	}
	root, e := os.OpenRoot(rootPath)
	if e != nil {
		return e
	}
	defer root.Close()
	*status = "media_mount_or_content_mismatch"
	if e = catalog.CheckSentinel(root, lib); e != nil {
		return e
	}
	// Existing catalog of this library.
	type oldFile struct {
		ExistingFile
		size, mtime int64
	}
	var files []ExistingFile
	known := map[string]oldFile{}
	rows, e := a.Read().QueryContext(ctx, "SELECT path,digest,track_id,size,mtime_ns FROM music_files WHERE library_id=?", lib)
	if e != nil {
		return e
	}
	for rows.Next() {
		var f oldFile
		if e = rows.Scan(&f.Path, &f.Digest, &f.Track, &f.size, &f.mtime); e != nil {
			rows.Close()
			return e
		}
		files = append(files, f.ExistingFile)
		known[f.Path] = f
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	old := map[string]*oldTrack{}
	var existing []Existing
	rows, e = a.Read().QueryContext(ctx, `SELECT id,mb_recording,mb_release,available,fp FROM music_tracks WHERE library_id=? ORDER BY id`, lib)
	if e != nil {
		return e
	}
	for rows.Next() {
		t := &oldTrack{}
		if e = rows.Scan(&t.ID, &t.Recording, &t.Release, &t.Available, &t.fp); e != nil {
			rows.Close()
			return e
		}
		old[t.ID] = t
		existing = append(existing, t.Existing)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	// Every new or changed file is verified against its digest before use.
	for _, t := range mf.Tracks {
		k, ok := known[t.Path]
		if !ok || k.Digest != t.Digest || k.size != t.Size || k.mtime != t.MTimeNS {
			x, e := a.OpenVerified(ctx, root, t.Path, t.Digest, t.Size, t.MTimeNS)
			if e != nil {
				return e
			}
			x.Close()
			continue
		}
		f, e := catalog.OpenRegular(root, t.Path)
		if e != nil {
			return e
		}
		st, e := f.Stat()
		f.Close()
		if e != nil || st.Size() != t.Size || st.ModTime().UnixNano() != t.MTimeNS {
			return errors.New("indexed attributes mismatch")
		}
	}
	if e = catalog.CheckSentinel(root, lib); e != nil {
		return e
	}
	// Files the scanner could not read this time keep their previous record.
	kept := map[string]bool{}
	keptTracks := map[string]bool{}
	for _, x := range mf.Errors {
		if x.Code == "invalid_path" || x.Code == "special_file" {
			continue // no longer a readable file: not kept
		}
		if f, ok := known[x.Path]; ok {
			kept[x.Path] = true
			keptTracks[f.Track] = true
		}
		if x.Code == catalog.UnreadableDirectory {
			// A folder the scanner could not list: everything known under it
			// keeps its record, so it never counts as removed.
			for path, f := range known {
				if catalog.UnderDirectory(path, x.Path) {
					kept[path] = true
					keptTracks[f.Track] = true
				}
			}
		}
	}
	if mf.Overflow > 0 {
		// An overflowing manifest leaves files out: nothing it omits is
		// removed.
		listed := make(map[string]bool, len(mf.Tracks)+len(mf.Errors))
		for _, t := range mf.Tracks {
			listed[t.Path] = true
		}
		for _, x := range mf.Errors {
			listed[x.Path] = true
		}
		for path, f := range known {
			if !listed[path] {
				kept[path] = true
				keptTracks[f.Track] = true
			}
		}
	}
	p := plan{tracks: map[string][]int{}, def: map[string]int{}, groups: mf.Tracks}
	p.ids, p.fresh = Match(mf.Tracks, existing, files, audiocore.NewID)
	p.grouped = Group(lib, mf.Tracks)
	for i, id := range p.ids {
		p.tracks[id] = append(p.tracks[id], i)
	}
	for id, idx := range p.tracks {
		p.def[id] = DefaultVersion(mf.Tracks, idx)
	}
	active, removed := 0, 0
	for id, t := range old {
		if t.Available {
			active++
			if _, ok := p.tracks[id]; !ok && !keptTracks[id] {
				removed++
			}
		}
	}
	*status = "manifest_requires_removal_approval"
	// Removals accepted without approval accumulate against the largest
	// track count since the last approval, so repeated small removals cannot
	// erode a library: an approval is needed once they reach three tracks
	// and a fifth of that peak, or when every track would go.
	peak = max(peak, active)
	needsApproval := removed > 0 && (removed == active || (unapproved+removed >= 3 && (unapproved+removed)*5 >= peak))
	if needsApproval {
		var granted string
		if e = a.Read().QueryRowContext(ctx, "SELECT digest FROM removal_approvals WHERE library_id=?", lib).Scan(&granted); e != nil || granted != manifestDigest {
			return errors.New("offline approval required for manifest digest " + manifestDigest)
		}
	}
	m.storeArtwork(ctx, root, mf, p)
	*status = "catalog_database_write_failed"
	return a.Write(ctx, func(tx *sql.Tx) error {
		if e := m.loadLinks(ctx, tx, lib, old); e != nil {
			return e
		}
		oldAlbums, e := fingerprints(ctx, tx, albumFP, lib)
		if e != nil {
			return e
		}
		if e = m.writePlan(ctx, tx, lib, p, kept, removed > 0); e != nil {
			return e
		}
		if e = refreshAlbums(ctx, tx, lib); e != nil {
			return e
		}
		if e = m.logChanges(ctx, tx, lib, mf.Generation, old, oldAlbums); e != nil {
			return e
		}
		var now int
		if e = tx.QueryRowContext(ctx, "SELECT count(*) FROM music_tracks WHERE library_id=? AND available=1", lib).Scan(&now); e != nil {
			return e
		}
		cum, top := unapproved+removed, max(peak, now)
		if needsApproval {
			cum, top = 0, now
		}
		codes := map[string]int{}
		for _, x := range mf.Errors {
			codes[x.Code]++
		}
		codesJSON, _ := json.Marshal(codes)
		if _, e = tx.ExecContext(ctx, `INSERT INTO music_scans(library_id,generation,digest,accepted_ns,files,errors,overflow,error_codes,unapproved_removed,peak_tracks) VALUES(?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(library_id) DO UPDATE SET generation=excluded.generation,digest=excluded.digest,accepted_ns=excluded.accepted_ns,files=excluded.files,errors=excluded.errors,
 overflow=excluded.overflow,error_codes=excluded.error_codes,unapproved_removed=excluded.unapproved_removed,peak_tracks=excluded.peak_tracks`,
			lib, mf.Generation, manifestDigest, time.Now().UnixNano(), len(mf.Tracks), len(mf.Errors), mf.Overflow, string(codesJSON), cum, top); e != nil {
			return e
		}
		if primary {
			if _, e = tx.ExecContext(ctx, `INSERT INTO audio_scans(library_id,generation,digest,accepted_ns,files,errors,media_kind) VALUES(?,?,?,?,?,?,'music') ON CONFLICT(library_id) DO UPDATE SET generation=excluded.generation,digest=excluded.digest,accepted_ns=excluded.accepted_ns,files=excluded.files,errors=excluded.errors,media_kind=excluded.media_kind`,
				lib, mf.Generation, manifestDigest, time.Now().UnixNano(), len(mf.Tracks), len(mf.Errors)); e != nil {
				return e
			}
		}
		if needsApproval {
			if _, e = tx.ExecContext(ctx, "DELETE FROM removal_approvals WHERE library_id=? AND digest=?", lib, manifestDigest); e != nil {
				return e
			}
		}
		return pruneFeed(ctx, tx)
	})
}

// storeArtwork caches resized copies of every new artwork hash the plan
// uses. Failures only leave that artwork unserved; they never fail an import.
func (m *Module) storeArtwork(ctx context.Context, root *os.Root, mf catalog.Manifest, p plan) {
	used := map[string]bool{}
	for _, i := range p.def {
		if h := mf.Tracks[i].Artwork; h != "" {
			used[h] = true
		}
	}
	ffmpeg := m.app.C.FFmpegPath()
	for _, art := range mf.Artwork {
		if !used[art.Hash] || m.app.HasArtwork(art.Hash) {
			continue
		}
		var size int64
		for _, t := range mf.Tracks {
			if t.Path == art.Path {
				size = t.Size
			}
		}
		if !art.Embedded {
			size = art.Size
		}
		f, e := m.app.OpenVerified(ctx, root, art.Path, art.Digest, size, art.MTimeNS)
		if e != nil {
			m.app.Log.Warn("music_artwork_unavailable")
			continue
		}
		var image []byte
		if art.Embedded {
			image, e = catalog.ExtractPicture(ctx, ffmpeg, f)
		} else {
			image, e = io.ReadAll(io.LimitReader(f, catalog.MaxArtworkBytes+1))
		}
		f.Close()
		if e == nil {
			e = m.app.StoreArtwork(ctx, art.Hash, image)
		}
		if e != nil {
			m.app.Log.Warn("music_artwork_failed")
		}
	}
}

func nullable(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

func (m *Module) loadLinks(ctx context.Context, tx *sql.Tx, lib string, old map[string]*oldTrack) error {
	for q, set := range map[string]func(*oldTrack, string){
		"SELECT ta.track_id,ta.artist_id FROM music_track_artists ta JOIN music_tracks t ON t.id=ta.track_id WHERE t.library_id=? ORDER BY ta.track_id,ta.ordinal": func(t *oldTrack, v string) { t.artists = append(t.artists, v) },
		"SELECT tg.track_id,tg.genre_id FROM music_track_genres tg JOIN music_tracks t ON t.id=tg.track_id WHERE t.library_id=? ORDER BY tg.track_id,tg.genre_id":  func(t *oldTrack, v string) { t.genres = append(t.genres, v) },
	} {
		rows, e := tx.QueryContext(ctx, q, lib)
		if e != nil {
			return e
		}
		for rows.Next() {
			var id, v string
			if e = rows.Scan(&id, &v); e != nil {
				rows.Close()
				return e
			}
			if t := old[id]; t != nil {
				set(t, v)
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return e
		}
	}
	return nil
}

type albumPlan struct {
	g      Grouped
	tracks []int // incoming default indexes in album order
}

func (m *Module) writePlan(ctx context.Context, tx *sql.Tx, lib string, p plan, kept map[string]bool, anyRemoved bool) error {
	now := time.Now().UnixNano()
	tracks := p.groups
	exec := func(q string, args ...any) error { _, e := tx.ExecContext(ctx, q, args...); return e }
	artist := func(c Credit) (string, error) {
		id := artistID(c.Name, c.MBID)
		return id, exec(`INSERT INTO music_artists VALUES(?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name,sort_name=excluded.sort_name,mbid=excluded.mbid`, id, c.Name, c.Sort, c.MBID, now, shuffleKey())
	}
	albums := map[string]*albumPlan{}
	for _, id := range sortedKeys(p.def) {
		i := p.def[id]
		g := p.grouped[i]
		if albums[g.AlbumID] == nil {
			albums[g.AlbumID] = &albumPlan{g: g}
		}
		albums[g.AlbumID].tracks = append(albums[g.AlbumID].tracks, i)
	}
	for _, aid := range sortedKeys(albums) {
		ap := albums[aid]
		sort.Slice(ap.tracks, func(x, y int) bool {
			a, b := tracks[ap.tracks[x]], tracks[ap.tracks[y]]
			if a.Disc != b.Disc {
				return a.Disc < b.Disc
			}
			if a.Number != b.Number {
				return a.Number < b.Number
			}
			return catalog.NaturalLess(a.Path, b.Path)
		})
		first := tracks[ap.tracks[0]]
		title := first.Album
		if title == "" {
			title = "Unknown Album"
		}
		var year, orig, discs int
		var release, group, art string
		var gain, peak *float64
		compilation := false
		for _, i := range ap.tracks {
			t := tracks[i]
			compilation = compilation || p.grouped[i].Compilation
			if year == 0 {
				year = t.Year
			}
			if orig == 0 {
				orig = t.OriginalYear
			}
			discs = max(discs, t.Disc, t.DiscTotal)
			if b := t.MusicBrainz; b != nil {
				if release == "" {
					release = b.Release
				}
				if group == "" {
					group = b.ReleaseGroup
				}
			}
			if r := t.ReplayGain; r != nil && gain == nil && peak == nil {
				gain, peak = r.AlbumGain, r.AlbumPeak
			}
			if art == "" {
				art = t.Artwork
			}
		}
		artistKey, e := artist(ap.g.AlbumArtist)
		if e != nil {
			return e
		}
		if e = exec(`INSERT INTO music_albums VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,0,?,1,?,'')
 ON CONFLICT(id) DO UPDATE SET title=excluded.title,sort_title=excluded.sort_title,artist_id=excluded.artist_id,compilation=excluded.compilation,year=excluded.year,original_year=excluded.original_year,
 mb_release=excluded.mb_release,mb_release_group=excluded.mb_release_group,rg_gain=excluded.rg_gain,rg_peak=excluded.rg_peak,artwork=excluded.artwork,disc_count=excluded.disc_count`,
			aid, lib, title, title, artistKey, compilation, year, orig, release, group, nullable(gain), nullable(peak), art, max(discs, 1), now, shuffleKey()); e != nil {
			return e
		}
	}
	incomingPath := map[string]bool{}
	for _, t := range tracks {
		incomingPath[t.Path] = true
	}
	// Remove file records of vanished files before re-pointing paths.
	rows, e := tx.QueryContext(ctx, "SELECT path FROM music_files WHERE library_id=?", lib)
	if e != nil {
		return e
	}
	var gone []string
	for rows.Next() {
		var path string
		if e = rows.Scan(&path); e != nil {
			rows.Close()
			return e
		}
		if !incomingPath[path] && !kept[path] {
			gone = append(gone, path)
		}
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, path := range gone {
		if e = exec("DELETE FROM music_files WHERE library_id=? AND path=?", lib, path); e != nil {
			return e
		}
	}
	for _, id := range sortedKeys(p.def) {
		i := p.def[id]
		t, g := tracks[i], p.grouped[i]
		var mb catalog.MusicBrainzIDs
		if t.MusicBrainz != nil {
			mb = *t.MusicBrainz
		}
		var rg catalog.ReplayGain
		if t.ReplayGain != nil {
			rg = *t.ReplayGain
		}
		mbArtists, _ := json.Marshal(append([]string{}, mb.Artists...))
		artistSort := g.Artists[0].Sort
		if e = exec(`INSERT INTO music_tracks VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,1,0,?,?,'')
 ON CONFLICT(id) DO UPDATE SET album_id=excluded.album_id,title=excluded.title,sort_title=excluded.sort_title,artist_sort=excluded.artist_sort,disc=excluded.disc,number=excluded.number,year=excluded.year,
 compilation=excluded.compilation,mb_recording=excluded.mb_recording,mb_track=excluded.mb_track,mb_release=excluded.mb_release,mb_artists=excluded.mb_artists,rg_track_gain=excluded.rg_track_gain,
 rg_track_peak=excluded.rg_track_peak,rg_album_gain=excluded.rg_album_gain,rg_album_peak=excluded.rg_album_peak,artwork=excluded.artwork,version=excluded.version,path=excluded.path,size=excluded.size,
 mtime_ns=excluded.mtime_ns,codec=excluded.codec,container=excluded.container,bitrate_kbps=excluded.bitrate_kbps,sample_rate=excluded.sample_rate,bit_depth=excluded.bit_depth,channels=excluded.channels,
 lossless=excluded.lossless,duration_ms=excluded.duration_ms,available=1,vanished_ns=0`,
			id, lib, g.AlbumID, t.Title, t.Title, artistSort, t.Disc, t.Number, t.Year, g.Compilation, mb.Recording, mb.Track, mb.Release, string(mbArtists),
			nullable(rg.TrackGain), nullable(rg.TrackPeak), nullable(rg.AlbumGain), nullable(rg.AlbumPeak), t.Artwork,
			t.Digest, t.Path, t.Size, t.MTimeNS, t.Codec, t.Container, t.BitrateKbps, t.SampleRate, t.BitDepth, t.Channels, t.Lossless, t.DurationMS,
			now, p.fresh[id] && anyRemoved, shuffleKey()); e != nil {
			return e
		}
		if e = exec("DELETE FROM music_track_artists WHERE track_id=?", id); e != nil {
			return e
		}
		for n, c := range g.Artists {
			aid, e := artist(c)
			if e != nil {
				return e
			}
			if e = exec("INSERT INTO music_track_artists VALUES(?,?,?) ON CONFLICT DO NOTHING", id, n, aid); e != nil {
				return e
			}
		}
		if e = exec("DELETE FROM music_track_genres WHERE track_id=?", id); e != nil {
			return e
		}
		for _, name := range t.Genres {
			gid := genreID(name)
			if e = exec("INSERT INTO music_genres VALUES(?,?) ON CONFLICT(id) DO UPDATE SET name=excluded.name", gid, name); e != nil {
				return e
			}
			if e = exec("INSERT INTO music_track_genres VALUES(?,?) ON CONFLICT DO NOTHING", id, gid); e != nil {
				return e
			}
		}
	}
	for i, t := range tracks {
		if e = exec(`INSERT INTO music_files VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(library_id,path) DO UPDATE SET digest=excluded.digest,track_id=excluded.track_id,size=excluded.size,
 mtime_ns=excluded.mtime_ns,codec=excluded.codec,container=excluded.container,bitrate_kbps=excluded.bitrate_kbps,sample_rate=excluded.sample_rate,bit_depth=excluded.bit_depth,channels=excluded.channels,
 lossless=excluded.lossless,duration_ms=excluded.duration_ms`,
			lib, t.Path, t.Digest, p.ids[i], t.Size, t.MTimeNS, t.Codec, t.Container, t.BitrateKbps, t.SampleRate, t.BitDepth, t.Channels, t.Lossless, t.DurationMS); e != nil {
			return e
		}
	}
	// A track without any file left is a logical removal: it stays for the
	// playlists and favourites that name it, unavailable.
	return exec(`UPDATE music_tracks SET available=0,vanished_ns=? WHERE library_id=? AND available=1 AND NOT EXISTS(SELECT 1 FROM music_files f WHERE f.track_id=music_tracks.id)`, now, lib)
}

// refreshAlbums recomputes album aggregates and the library's genre counts
// from available tracks.
func refreshAlbums(ctx context.Context, tx *sql.Tx, lib string) error {
	if _, e := tx.ExecContext(ctx, "DELETE FROM music_genre_stats WHERE library_id=?", lib); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `INSERT INTO music_genre_stats SELECT t.library_id,tg.genre_id,count(DISTINCT t.album_id),count(*) FROM music_tracks t JOIN music_track_genres tg ON tg.track_id=t.id
 WHERE t.library_id=? AND t.available=1 GROUP BY t.library_id,tg.genre_id`, lib); e != nil {
		return e
	}
	if _, e := tx.ExecContext(ctx, `UPDATE music_albums SET
 track_count=(SELECT count(*) FROM music_tracks t WHERE t.album_id=music_albums.id AND t.available=1),
 duration_ms=(SELECT coalesce(sum(t.duration_ms),0) FROM music_tracks t WHERE t.album_id=music_albums.id AND t.available=1),
 available=CASE WHEN EXISTS(SELECT 1 FROM music_tracks t WHERE t.album_id=music_albums.id AND t.available=1) THEN 1 ELSE 0 END WHERE library_id=?`, lib); e != nil {
		return e
	}
	return refreshArtistStats(ctx, tx, lib)
}

// refreshArtistStats recomputes per-library artist counts and artwork, so
// artist pages and visibility do not aggregate every credit per request.
func refreshArtistStats(ctx context.Context, tx *sql.Tx, lib string) error {
	for _, q := range []string{
		"DELETE FROM music_artist_stats WHERE library_id=?1",
		`INSERT INTO music_artist_stats SELECT ?1,artist_id,sum(albums),sum(tracks),'',0,'' FROM (
 SELECT al.artist_id,count(*) albums,0 tracks FROM music_albums al WHERE al.library_id=?1 AND al.available=1 GROUP BY al.artist_id
 UNION ALL SELECT ta.artist_id,0,count(DISTINCT t.id) FROM music_track_artists ta JOIN music_tracks t ON t.id=ta.track_id WHERE t.library_id=?1 AND t.available=1 GROUP BY ta.artist_id)
 GROUP BY artist_id`,
		`UPDATE music_artist_stats SET (artwork,artwork_year,artwork_album)=(SELECT al.artwork,al.year,al.id FROM music_albums al
 WHERE al.artist_id=music_artist_stats.artist_id AND al.library_id=?1 AND al.available=1 AND al.artwork<>'' ORDER BY al.year DESC,al.id LIMIT 1)
 WHERE library_id=?1 AND album_count>0 AND EXISTS(SELECT 1 FROM music_albums al WHERE al.artist_id=music_artist_stats.artist_id AND al.library_id=?1 AND al.available=1 AND al.artwork<>'')`,
	} {
		if _, e := tx.ExecContext(ctx, q, lib); e != nil {
			return e
		}
	}
	return nil
}

const trackFP = `SELECT t.*,(SELECT group_concat(artist_id,',') FROM (SELECT artist_id FROM music_track_artists WHERE track_id=t.id ORDER BY ordinal)),
 (SELECT group_concat(genre_id,',') FROM (SELECT genre_id FROM music_track_genres WHERE track_id=t.id ORDER BY genre_id)) FROM music_tracks t WHERE t.library_id=?`
const albumFP = `SELECT a.*,(SELECT group_concat(DISTINCT tg.genre_id) FROM music_tracks t JOIN music_track_genres tg ON tg.track_id=t.id WHERE t.album_id=a.id AND t.available=1) FROM music_albums a WHERE a.library_id=?`

// fingerprints hashes every column of every row (except fp and shuffle) by
// the row's first column, the ID.
func fingerprints(ctx context.Context, tx *sql.Tx, q, lib string) (map[string]string, error) {
	rows, e := tx.QueryContext(ctx, q, lib)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	cols, e := rows.Columns()
	if e != nil {
		return nil, e
	}
	out := map[string]string{}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	for rows.Next() {
		if e = rows.Scan(ptrs...); e != nil {
			return nil, e
		}
		h := sha256.New()
		for i, c := range cols {
			if c == "fp" || c == "shuffle" || c == "added_ns" || c == "vanished_ns" || c == "unmatched" {
				continue
			}
			fmt.Fprintf(h, "%v\x00", vals[i])
		}
		out[fmt.Sprint(vals[0])] = hex.EncodeToString(h.Sum(nil)[:16])
	}
	return out, rows.Err()
}

// logChanges compares fingerprints before and after the write and appends a
// change-feed entry for every changed track and album, and for the artists
// and genres linked to them before or after.
func (m *Module) logChanges(ctx context.Context, tx *sql.Tx, lib string, gen int64, old map[string]*oldTrack, oldAlbums map[string]string) error {
	now := time.Now().UnixNano()
	newTracks, e := fingerprints(ctx, tx, trackFP, lib)
	if e != nil {
		return e
	}
	newAlbums, e := fingerprints(ctx, tx, albumFP, lib)
	if e != nil {
		return e
	}
	log := func(kind, id string) error {
		_, e := tx.ExecContext(ctx, "INSERT INTO music_changes(library_id,kind,item_id,generation,at_ns) VALUES(?,?,?,?,?)", lib, kind, id, gen, now)
		return e
	}
	// Artists and genres linked to a changed track, before or after.
	artists, genres := map[string]bool{}, map[string]bool{}
	var changedTracks []string
	for _, id := range sortedKeys(newTracks) {
		fp := newTracks[id]
		if t := old[id]; t != nil {
			if fp == t.fp {
				continue
			}
			for _, a := range t.artists {
				artists[a] = true
			}
			for _, g := range t.genres {
				genres[g] = true
			}
		}
		changedTracks = append(changedTracks, id)
		if _, e = tx.ExecContext(ctx, "UPDATE music_tracks SET fp=? WHERE id=?", fp, id); e != nil {
			return e
		}
		if e = log("music_track", id); e != nil {
			return e
		}
		for q, set := range map[string]map[string]bool{"SELECT artist_id FROM music_track_artists WHERE track_id=?": artists, "SELECT genre_id FROM music_track_genres WHERE track_id=?": genres} {
			rows, e := tx.QueryContext(ctx, q, id)
			if e != nil {
				return e
			}
			for rows.Next() {
				var v string
				if e = rows.Scan(&v); e != nil {
					rows.Close()
					return e
				}
				set[v] = true
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				return e
			}
		}
	}
	for _, id := range sortedKeys(newAlbums) {
		if newAlbums[id] == oldAlbums[id] {
			continue
		}
		var artist string
		if e = tx.QueryRowContext(ctx, "UPDATE music_albums SET fp=? WHERE id=? RETURNING artist_id", newAlbums[id], id).Scan(&artist); e != nil {
			return e
		}
		artists[artist] = true
		if e = log("album", id); e != nil {
			return e
		}
	}
	for _, a := range sortedKeys(artists) {
		if e = log("artist", a); e != nil {
			return e
		}
	}
	for _, g := range sortedKeys(genres) {
		if e = log("genre", g); e != nil {
			return e
		}
	}
	return m.reindex(ctx, tx, changedTracks)
}

// searchIndex maintains music_search. On SQLite it goes through
// music_search_rows, which maps (kind, id) to the FTS rowid: FTS5 cannot
// index its UNINDEXED columns, so deleting "WHERE kind=? AND id=?" would
// scan the whole table per row. On PostgreSQL music_search is an ordinary
// table keyed by (kind, id), and a trigger computes its search terms.
type searchIndex struct {
	find, drop, unmap, add, mapRow *sql.Stmt
}

func newSearchIndex(ctx context.Context, tx *sql.Tx, dialect db.Dialect) (*searchIndex, error) {
	s := &searchIndex{}
	stmts := []struct {
		st **sql.Stmt
		q  string
	}{{&s.find, "SELECT row FROM music_search_rows WHERE kind=? AND id=?"}, {&s.drop, "DELETE FROM music_search WHERE rowid=?"},
		{&s.unmap, "DELETE FROM music_search_rows WHERE kind=? AND id=?"}, {&s.add, "INSERT INTO music_search(kind,id,name,extra) VALUES(?,?,?,?)"},
		{&s.mapRow, "INSERT INTO music_search_rows VALUES(?,?,?)"}}
	if dialect == db.Postgres {
		stmts = stmts[:2]
		stmts[0].st, stmts[0].q = &s.unmap, "DELETE FROM music_search WHERE kind=? AND id=?"
		stmts[1].st, stmts[1].q = &s.add, "INSERT INTO music_search(kind,id,name,extra) VALUES(?,?,?,?)"
	}
	for _, x := range stmts {
		st, e := tx.PrepareContext(ctx, x.q)
		if e != nil {
			s.Close()
			return nil, e
		}
		*x.st = st
	}
	return s, nil
}

func (s *searchIndex) Close() {
	for _, st := range []*sql.Stmt{s.find, s.drop, s.unmap, s.add, s.mapRow} {
		if st != nil {
			st.Close()
		}
	}
}

// set replaces the row of (kind, id); present=false only removes it.
func (s *searchIndex) set(ctx context.Context, kind, id string, present bool, name, extra string) error {
	if s.find == nil {
		if _, e := s.unmap.ExecContext(ctx, kind, id); e != nil || !present {
			return e
		}
		_, e := s.add.ExecContext(ctx, kind, id, name, extra)
		return e
	}
	var row int64
	switch e := s.find.QueryRowContext(ctx, kind, id).Scan(&row); {
	case e == nil:
		if _, e = s.drop.ExecContext(ctx, row); e != nil {
			return e
		}
		if _, e = s.unmap.ExecContext(ctx, kind, id); e != nil {
			return e
		}
	case !errors.Is(e, sql.ErrNoRows):
		return e
	}
	if !present {
		return nil
	}
	r, e := s.add.ExecContext(ctx, kind, id, name, extra)
	if e != nil {
		return e
	}
	if row, e = r.LastInsertId(); e != nil {
		return e
	}
	_, e = s.mapRow.ExecContext(ctx, kind, id, row)
	return e
}

// reindex refreshes the full-text rows of the changed tracks, their albums
// and their artists.
func (m *Module) reindex(ctx context.Context, tx *sql.Tx, tracks []string) error {
	if len(tracks) == 0 {
		return nil
	}
	ix, e := newSearchIndex(ctx, tx, db.DialectOf(m.app.Read()))
	if e != nil {
		return e
	}
	defer ix.Close()
	trackRow, e := tx.PrepareContext(ctx, `SELECT t.title,t.album_id,al.title,t.available,coalesce((SELECT group_concat(a.name,' ') FROM music_track_artists ta JOIN music_artists a ON a.id=ta.artist_id WHERE ta.track_id=t.id),'')
 FROM music_tracks t JOIN music_albums al ON al.id=t.album_id WHERE t.id=?`)
	if e != nil {
		return e
	}
	defer trackRow.Close()
	trackArtists, e := tx.PrepareContext(ctx, "SELECT artist_id FROM music_track_artists WHERE track_id=?")
	if e != nil {
		return e
	}
	defer trackArtists.Close()
	albums, artists := map[string]bool{}, map[string]bool{}
	for _, id := range tracks {
		var title, album, albumTitle, names string
		var available bool
		if e := trackRow.QueryRowContext(ctx, id).Scan(&title, &album, &albumTitle, &available, &names); e != nil {
			return e
		}
		albums[album] = true
		if e := ix.set(ctx, "music_track", id, available, title, names+" "+albumTitle); e != nil {
			return e
		}
		rows, e := trackArtists.QueryContext(ctx, id)
		if e != nil {
			return e
		}
		for rows.Next() {
			var a string
			_ = rows.Scan(&a)
			artists[a] = true
		}
		rows.Close()
	}
	for _, id := range sortedKeys(albums) {
		var title, artist, name string
		if e := tx.QueryRowContext(ctx, "SELECT al.title,al.artist_id,a.name FROM music_albums al JOIN music_artists a ON a.id=al.artist_id WHERE al.id=?", id).Scan(&title, &artist, &name); e != nil {
			return e
		}
		artists[artist] = true
		if e := ix.set(ctx, "album", id, true, title, name); e != nil {
			return e
		}
	}
	for _, id := range sortedKeys(artists) {
		var name string
		if e := tx.QueryRowContext(ctx, "SELECT name FROM music_artists WHERE id=?", id).Scan(&name); e != nil {
			return e
		}
		if e := ix.set(ctx, "artist", id, true, name, ""); e != nil {
			return e
		}
	}
	return nil
}

func pruneFeed(ctx context.Context, tx *sql.Tx) error {
	var through sql.NullInt64
	cutoff := time.Now().Add(-feedRetention).UnixNano()
	if e := tx.QueryRowContext(ctx, "SELECT max(seq) FROM music_changes WHERE at_ns<?", cutoff).Scan(&through); e != nil || !through.Valid {
		return e
	}
	if _, e := tx.ExecContext(ctx, "DELETE FROM music_changes WHERE seq<=?", through.Int64); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, "UPDATE music_feed SET pruned_through=CASE WHEN pruned_through>? THEN pruned_through ELSE ? END", through.Int64, through.Int64)
	return e
}
