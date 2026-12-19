package scan

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/media/mediaworker"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
	"github.com/it-is-i-lobster-tail/mediavault/video/tools/fixtures/manifest"
)

// countingWorker wraps the real worker, counting requests and optionally
// holding probes at a gate.
type countingWorker struct {
	h      http.Handler
	probes atomic.Int64
	images atomic.Int64
	mu     sync.Mutex
	gate   chan struct{} // when set, probes wait for it to close
	hit    chan struct{} // signalled once when a gated probe arrives
}

func (c *countingWorker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case worker.PathProbe:
		c.probes.Add(1)
		c.mu.Lock()
		gate, hit := c.gate, c.hit
		c.mu.Unlock()
		if gate != nil {
			select {
			case hit <- struct{}{}:
			default:
			}
			select {
			case <-gate:
			case <-r.Context().Done():
				return
			}
		}
	case worker.PathImage:
		c.images.Add(1)
	}
	c.h.ServeHTTP(w, r)
}

type e2e struct {
	t      *testing.T
	dir    string
	m      *manifest.Manifest
	db     *sql.DB
	st     *library.Store
	svc    *scanfw.Service
	cw     *countingWorker
	libs   map[string]library.Library
	byName map[string]string // fixture library name -> id
}

func TestEndToEndFixtureLibrary(t *testing.T) {
	if testing.Short() {
		t.Skip("generates the fixture library; skipped in -short mode")
	}
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not found", bin)
		}
	}
	ctx := context.Background()
	dir := t.TempDir()
	gen := exec.CommandContext(ctx, "go", "run", "./tools/fixtures", "-out", dir)
	gen.Dir = "../.."
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generate fixtures: %v\n%s", err, out)
	}
	m, err := manifest.Load(filepath.Join(dir, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}

	d, err := db.Open(ctx, filepath.Join(t.TempDir(), "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	st := librarytest.NewStore(d, nil)

	srv, err := mediaworker.New(ctx, mediaworker.Config{Roots: map[string]string{"fx": dir}, ScratchDir: t.TempDir(), ScratchOnDisk: true, MaxConcurrent: 4,
		Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	cw := &countingWorker{h: srv}
	hs := httptest.NewServer(cw)
	t.Cleanup(hs.Close)

	dataDir := t.TempDir()
	svc, err := New(Deps{Store: st, Worker: worker.NewClient(hs.URL, nil), Roots: map[string]string{"fx": dir},
		DataDir: dataDir, Logger: slog.New(slog.DiscardHandler), Concurrency: 4, RetryBase: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Close(context.Background()) })

	e := &e2e{t: t, dir: dir, m: m, db: d, st: st, svc: svc, cw: cw, libs: map[string]library.Library{}, byName: map[string]string{}}
	for _, l := range m.Libraries {
		lib, err := librarytest.CreateLibrary(ctx, st, l.Name, l.Kind, []library.Folder{{Root: "fx", Path: l.Path}})
		if err != nil {
			t.Fatal(err)
		}
		e.libs[l.Name], e.byName[l.Name] = lib, lib.ID
	}

	start := time.Now()
	for _, l := range m.Libraries {
		sc := e.scan(l.Name)
		t.Logf("first scan of %s: %+v", l.Name, sc.Counters)
	}
	t.Logf("first scan of the fixture library: %v, %d probes, %d image requests", time.Since(start).Round(time.Millisecond), cw.probes.Load(), cw.images.Load())

	t.Run("manifest", func(t *testing.T) {
		e.t = t
		e.checkMovies(m.Library("movies"))
		e.checkShows(m.Library("shows"))
		e.checkYouTube(m.Library("youtube"))
		e.checkIgnoredAndProblems()
		e.checkArtworkFiles(dataDir)
	})
	if t.Failed() {
		e.dumpReport()
	}

	t.Run("rescan changes nothing", func(t *testing.T) {
		e.t = t
		p0, i0 := cw.probes.Load(), cw.images.Load()
		for _, l := range m.Libraries {
			sc := e.scan(l.Name)
			if sc.Counters != (scanfw.Counters{FilesSeen: sc.FilesSeen}) {
				t.Errorf("rescan of %s: %+v", l.Name, sc.Counters)
			}
		}
		if p, i := cw.probes.Load()-p0, cw.images.Load()-i0; p != 0 || i != 0 {
			t.Errorf("rescan made %d probes and %d image requests", p, i)
		}
	})

	t.Run("renames keep items and user data", func(t *testing.T) {
		e.t = t
		userID := e.user()
		acc := library.Access{UserID: userID, AllLibraries: true}
		series := e.itemByFile("shows", "shows/Test Show/Season 01/Test Show - S01E01 - Pilot.mkv", true)
		episode := e.itemByFile("shows", "shows/Test Show/Season 01/Test Show - S01E01 - Pilot.mkv", false)
		matrix := e.itemByFile("movies", "movies/The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv", false)
		for _, id := range []string{series, matrix} {
			if _, err := st.SetFavourite(ctx, acc, id, true); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := st.SetPlayed(ctx, acc, episode, true); err != nil {
			t.Fatal(err)
		}
		mustRename(t, filepath.Join(dir, "shows/Test Show"), filepath.Join(dir, "shows/Test Show (Renamed)"))
		mustRename(t, filepath.Join(dir, "movies/The.Matrix.1999.1080p.BluRay.x264-GROUP.mkv"), filepath.Join(dir, "movies/The Matrix (1999).mkv"))
		p0 := cw.probes.Load()
		e.scan("shows")
		e.scan("movies")
		if p := cw.probes.Load() - p0; p != 0 {
			t.Errorf("renames caused %d probes", p)
		}
		if got := e.itemByFile("shows", "shows/Test Show (Renamed)/Season 01/Test Show - S01E01 - Pilot.mkv", true); got != series {
			t.Errorf("series id %s, want %s", got, series)
		}
		if got := e.itemByFile("shows", "shows/Test Show (Renamed)/Season 01/Test Show - S01E01 - Pilot.mkv", false); got != episode {
			t.Errorf("episode id %s, want %s", got, episode)
		}
		if got := e.itemByFile("movies", "movies/The Matrix (1999).mkv", false); got != matrix {
			t.Errorf("movie id %s, want %s", got, matrix)
		}
		for _, id := range []string{series, matrix} {
			it, err := st.GetItem(ctx, acc, id)
			if err != nil || !it.UserData.Favourite {
				t.Errorf("item %s favourite lost: %v %+v", id, err, it.UserData)
			}
		}
		if it, err := st.GetItem(ctx, acc, episode); err != nil || !it.UserData.Played {
			t.Errorf("episode played state lost: %v %+v", err, it.UserData)
		}
		if n := e.count(`SELECT COUNT(*) FROM items WHERE library_id = ? AND kind = 'series'`, e.byName["shows"]); n != len(m.Library("shows").Series) {
			t.Errorf("series count %d after rename", n)
		}
	})

	t.Run("deleted file: missing, then removed", func(t *testing.T) {
		e.t = t
		rel := "UK Show/Series 2/UK Show - S02E01.mkv"
		ep := e.itemByFile("shows", "shows/"+rel, false)
		if err := os.Remove(filepath.Join(dir, "shows", rel)); err != nil {
			t.Fatal(err)
		}
		e.scan("shows")
		if n := e.count(`SELECT COUNT(*) FROM media_files WHERE rel_path = ? AND missing_since IS NOT NULL`, rel); n != 1 {
			t.Errorf("file not marked missing (%d rows)", n)
		}
		if n := e.count(`SELECT COUNT(*) FROM items WHERE id = ?`, ep); n != 1 {
			t.Errorf("episode removed too early")
		}
		sc := e.scan("shows")
		if n := e.count(`SELECT COUNT(*) FROM media_files WHERE rel_path = ?`, rel); n != 0 {
			t.Errorf("missing file still recorded after the second scan")
		}
		if n := e.count(`SELECT COUNT(*) FROM items WHERE id = ?`, ep); n != 0 {
			t.Errorf("episode not pruned")
		}
		if sc.FilesRemoved != 1 || sc.ItemsRemoved != 2 {
			t.Errorf("counters %+v, want 1 file and 2 items (episode, season) removed", sc.Counters)
		}
	})

	t.Run("cancel mid-scan, then scan again", func(t *testing.T) {
		e.t = t
		lib, err := librarytest.CreateLibrary(ctx, st, "codecs", library.KindMovies, []library.Folder{{Root: "fx", Path: "codecs"}})
		if err != nil {
			t.Fatal(err)
		}
		gate, hit := make(chan struct{}), make(chan struct{}, 1)
		cw.mu.Lock()
		cw.gate, cw.hit = gate, hit
		cw.mu.Unlock()
		sc, err := svc.Start(ctx, lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Start(ctx, lib.ID); err == nil {
			t.Errorf("second concurrent scan was accepted")
		}
		select {
		case <-hit:
		case <-time.After(30 * time.Second):
			t.Fatal("no probe arrived")
		}
		if err := svc.Cancel(ctx, sc.ID); err != nil {
			t.Fatal(err)
		}
		e.wait(sc.ID)
		close(gate)
		cw.mu.Lock()
		cw.gate, cw.hit = nil, nil
		cw.mu.Unlock()
		got, _ := st.GetScan(ctx, sc.ID)
		if got.State != scanfw.Cancelled {
			t.Errorf("state %s (%s), want cancelled", got.State, got.Error)
		}
		sc2, err := svc.Start(ctx, lib.ID)
		if err != nil {
			t.Fatal(err)
		}
		e.wait(sc2.ID)
		if got, _ := st.GetScan(ctx, sc2.ID); got.State != scanfw.Done {
			t.Errorf("later scan: %s (%s)", got.State, got.Error)
		}
		if n := e.count(`SELECT COUNT(*) FROM media_files WHERE library_id = ? AND probed_at IS NULL`, lib.ID); n != 0 {
			t.Errorf("%d files left unprobed", n)
		}
	})
}

func mustRename(t *testing.T, from, to string) {
	t.Helper()
	if err := os.Rename(from, to); err != nil {
		t.Fatal(err)
	}
}

func (e *e2e) wait(scanID string) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := e.svc.Wait(ctx, scanID); err != nil {
		e.t.Fatalf("wait for scan: %v", err)
	}
}

func (e *e2e) scan(name string) scanfw.Scan {
	e.t.Helper()
	sc, err := e.svc.Start(context.Background(), e.byName[name])
	if err != nil {
		e.t.Fatal(err)
	}
	e.wait(sc.ID)
	got, err := e.st.GetScan(context.Background(), sc.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	if got.State != scanfw.Done {
		e.t.Fatalf("scan of %s: %s (%s)", name, got.State, got.Error)
	}
	return got
}

func (e *e2e) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.db.QueryRow(q, args...).Scan(&n); err != nil {
		e.t.Fatalf("%s: %v", q, err)
	}
	return n
}

func (e *e2e) user() string {
	id := "00000000-0000-4000-8000-000000000001"
	if _, err := e.db.Exec(`INSERT INTO users (id, display_name, all_libraries, created_at, updated_at) VALUES (?, 'u', 1, 0, 0)`, id); err != nil {
		e.t.Fatal(err)
	}
	return id
}

// rel strips the library root from a manifest path.
func rel(p string) string {
	_, r, _ := strings.Cut(p, "/")
	return r
}

type dbItem struct {
	ID, Kind, Title, Parent, Series, ExtraKind, Premiered, Overview, Tagline, Rating string
	Year, Season, Index, IndexEnd                                                    *int
	Ext                                                                              map[string]string
}

func (e *e2e) item(id string) dbItem {
	e.t.Helper()
	var it dbItem
	var parent, series, extra, prem, over, tag, rating sql.NullString
	var year, season, idx, idxEnd sql.NullInt64
	var ext string
	err := e.db.QueryRow(`SELECT id, kind, title, parent_id, series_id, extra_kind, premiered, overview, tagline, official_rating, year, season_number, index_number, index_number_end, external_ids FROM items WHERE id = ?`, id).
		Scan(&it.ID, &it.Kind, &it.Title, &parent, &series, &extra, &prem, &over, &tag, &rating, &year, &season, &idx, &idxEnd, &ext)
	if err != nil {
		e.t.Fatalf("item %s: %v", id, err)
	}
	it.Parent, it.Series, it.ExtraKind, it.Premiered, it.Overview, it.Tagline, it.Rating = parent.String, series.String, extra.String, prem.String, over.String, tag.String, rating.String
	p := func(n sql.NullInt64) *int {
		if !n.Valid {
			return nil
		}
		v := int(n.Int64)
		return &v
	}
	it.Year, it.Season, it.Index, it.IndexEnd = p(year), p(season), p(idx), p(idxEnd)
	_ = json.Unmarshal([]byte(ext), &it.Ext)
	return it
}

// itemByFile returns the item a media file belongs to (or its series).
func (e *e2e) itemByFile(lib, p string, series bool) string {
	e.t.Helper()
	var id, sid sql.NullString
	err := e.db.QueryRow(`SELECT m.item_id, i.series_id FROM media_files m LEFT JOIN items i ON i.id = m.item_id WHERE m.library_id = ? AND m.rel_path = ?`, e.byName[lib], rel(p)).Scan(&id, &sid)
	if err != nil {
		e.t.Fatalf("media file %s: %v", p, err)
	}
	if series {
		return sid.String
	}
	return id.String
}

type dbFile struct {
	ID, Item, Version string
	Part              int
}

func (e *e2e) file(lib, p string) (dbFile, bool) {
	var f dbFile
	var item sql.NullString
	err := e.db.QueryRow(`SELECT id, item_id, version_name, part_index FROM media_files WHERE library_id = ? AND rel_path = ?`, e.byName[lib], rel(p)).Scan(&f.ID, &item, &f.Version, &f.Part)
	f.Item = item.String
	return f, err == nil
}

func (e *e2e) artKinds(itemID string) map[string]string {
	rows, err := e.db.Query(`SELECT kind, source FROM artwork WHERE item_id = ?`, itemID)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var k, s string
		_ = rows.Scan(&k, &s)
		out[k] = s
	}
	return out
}

var manifestArt = map[string]string{
	manifest.ArtPoster: "poster", manifest.ArtFanart: "backdrop", manifest.ArtThumb: "thumb",
	manifest.ArtSeasonPoster: "poster", manifest.ArtChannelPoster: "poster",
}

func (e *e2e) checkArt(itemID, what string, arts []manifest.Artwork) {
	have := e.artKinds(itemID)
	for _, a := range arts {
		k := manifestArt[a.Kind]
		if !strings.HasPrefix(have[k], "local:"+rel(a.Path)+"#") {
			e.t.Errorf("%s: %s artwork source %q, want local %s", what, k, have[k], a.Path)
		}
	}
}

func (e *e2e) checkSubs(mediaID, what string, subs []manifest.ExternalSub) {
	for _, s := range subs {
		var lang string
		var forced, sdh int
		var format string
		err := e.db.QueryRow(`SELECT COALESCE(language, ''), forced, sdh, format FROM subtitles WHERE media_file_id = ? AND rel_path = ?`, mediaID, rel(s.Path)).Scan(&lang, &forced, &sdh, &format)
		if err != nil {
			e.t.Errorf("%s: subtitle %s: %v", what, s.Path, err)
			continue
		}
		if lang != s.Language || (forced == 1) != s.Forced || (sdh == 1) != s.SDH || format != s.Format {
			e.t.Errorf("%s: subtitle %s = %s forced=%d sdh=%d %s", what, s.Path, lang, forced, sdh, format)
		}
	}
}

func (e *e2e) checkVersions(lib, what, itemID string, vs []manifest.Version) string {
	first := ""
	for _, v := range vs {
		label := v.Label
		if label == "" {
			label = v.Edition
		}
		for i, p := range v.Paths {
			f, ok := e.file(lib, p)
			if !ok {
				e.t.Errorf("%s: no media file %s", what, p)
				continue
			}
			if first == "" {
				first = f.ID
			}
			part := 0
			if len(v.Paths) > 1 {
				part = i + 1
			}
			if f.Item != itemID || f.Version != label || f.Part != part {
				e.t.Errorf("%s: file %s item=%s version=%q part=%d, want item=%s version=%q part=%d", what, p, f.Item, f.Version, f.Part, itemID, label, part)
			}
		}
	}
	return first
}

func (e *e2e) checkMovies(l *manifest.Library) {
	t := e.t
	for _, mv := range l.Movies {
		id := e.itemByFile("movies", mv.Versions[0].Paths[0], false)
		if id == "" {
			t.Errorf("movie %s: no item", mv.Title)
			continue
		}
		it := e.item(id)
		if it.Kind != "movie" || it.Title != mv.Title || it.Year == nil || *it.Year != mv.Year {
			t.Errorf("movie %s: got %s %q %v", mv.Title, it.Kind, it.Title, it.Year)
		}
		for k, v := range mv.IDs {
			if it.Ext[k] != v {
				t.Errorf("movie %s: external id %s = %q, want %q", mv.Title, k, it.Ext[k], v)
			}
		}
		if d := mv.NFOData; d != nil {
			if it.Overview != d.Plot || it.Tagline != d.Tagline || it.Rating != d.MPAA {
				t.Errorf("movie %s: NFO data not applied: %+v", mv.Title, it)
			}
			var genres []string
			rows, _ := e.db.Query(`SELECT g.name FROM item_genres ig JOIN genres g ON g.id = ig.genre_id WHERE ig.item_id = ? ORDER BY g.name`, id)
			for rows.Next() {
				var g string
				_ = rows.Scan(&g)
				genres = append(genres, g)
			}
			rows.Close()
			want := slices.Clone(d.Genres)
			slices.Sort(want)
			if !slices.Equal(genres, want) {
				t.Errorf("movie %s: genres %v, want %v", mv.Title, genres, want)
			}
			if n := e.count(`SELECT COUNT(*) FROM item_people WHERE item_id = ? AND role = 'actor'`, id); n != len(d.Actors) {
				t.Errorf("movie %s: %d actors, want %d", mv.Title, n, len(d.Actors))
			}
		}
		first := e.checkVersions("movies", "movie "+mv.Title, id, mv.Versions)
		e.checkSubs(first, "movie "+mv.Title, mv.Subtitles)
		e.checkArt(id, "movie "+mv.Title, mv.Artwork)
		for _, x := range mv.Extras {
			f, ok := e.file("movies", x.Path)
			if !ok || f.Item == "" {
				t.Errorf("movie %s: extra %s not recorded", mv.Title, x.Path)
				continue
			}
			xi := e.item(f.Item)
			kind := x.Kind
			if kind == manifest.ExtraGeneric {
				kind = "other"
			}
			if xi.Kind != "extra" || xi.Parent != id || xi.ExtraKind != kind || (x.Title != "" && xi.Title != x.Title) {
				t.Errorf("movie %s: extra %s = %+v", mv.Title, x.Path, xi)
			}
		}
	}
	if n := e.count(`SELECT COUNT(*) FROM items WHERE library_id = ? AND kind = 'movie'`, e.byName["movies"]); n != len(l.Movies) {
		t.Errorf("%d movies, want %d", n, len(l.Movies))
	}
}

func (e *e2e) checkShows(l *manifest.Library) {
	t := e.t
	for _, s := range l.Series {
		sid := e.itemByFile("shows", s.Episodes[0].Versions[0].Paths[0], true)
		if sid == "" {
			t.Errorf("series %s: no item", s.Title)
			continue
		}
		si := e.item(sid)
		if si.Kind != "series" || si.Title != s.Title || (s.Year != 0 && (si.Year == nil || *si.Year != s.Year)) {
			t.Errorf("series %s: %+v", s.Title, si)
		}
		for k, v := range s.IDs {
			if si.Ext[k] != v {
				t.Errorf("series %s: external id %s = %q, want %q", s.Title, k, si.Ext[k], v)
			}
		}
		if s.NFOData != nil && si.Overview != s.NFOData.Plot {
			t.Errorf("series %s: overview %q", s.Title, si.Overview)
		}
		e.checkArt(sid, "series "+s.Title, s.Artwork)
		for _, se := range s.Seasons {
			var id string
			err := e.db.QueryRow(`SELECT id FROM items WHERE parent_id = ? AND kind = 'season' AND index_number = ?`, sid, se.Number).Scan(&id)
			if err != nil {
				t.Errorf("series %s: season %d: %v", s.Title, se.Number, err)
				continue
			}
			e.checkArt(id, "season "+se.Dir, se.Artwork)
		}
		for _, ep := range s.Episodes {
			what := "episode " + ep.Versions[0].Paths[0]
			id := e.itemByFile("shows", ep.Versions[0].Paths[0], false)
			if id == "" {
				t.Errorf("%s: no item", what)
				continue
			}
			ei := e.item(id)
			wantSeason, wantIdx, wantEnd := ep.Season, 0, 0
			switch {
			case ep.AirDate != "" && len(ep.Numbers) == 0:
				wantSeason = atoiSafe(ep.AirDate[:4])
				if ei.Premiered != ep.AirDate {
					t.Errorf("%s: premiered %q", what, ei.Premiered)
				}
			case ep.Absolute != 0:
				wantSeason, wantIdx = 1, ep.Absolute
			default:
				wantIdx = ep.Numbers[0]
				if len(ep.Numbers) > 1 {
					wantEnd = ep.Numbers[len(ep.Numbers)-1]
				}
			}
			if ei.Series != sid || ei.Season == nil || *ei.Season != wantSeason || ei.Index == nil ||
				(wantIdx != 0 && *ei.Index != wantIdx) || (wantEnd != 0 && (ei.IndexEnd == nil || *ei.IndexEnd != wantEnd)) {
				t.Errorf("%s: %+v season=%v index=%v end=%v, want %d %d %d", what, ei, deref(ei.Season), deref(ei.Index), deref(ei.IndexEnd), wantSeason, wantIdx, wantEnd)
			}
			wantTitle := ep.Title
			if len(ep.Titles) > 0 {
				wantTitle = strings.Join(ep.Titles, " / ")
			}
			if wantTitle != "" && ei.Title != wantTitle {
				t.Errorf("%s: title %q, want %q", what, ei.Title, wantTitle)
			}
			e.checkVersions("shows", what, id, ep.Versions)
			if ep.Thumb != "" {
				e.checkArt(id, what, []manifest.Artwork{{Path: ep.Thumb, Kind: manifest.ArtThumb}})
			} else if src := e.artKinds(id)["thumb"]; !strings.HasPrefix(src, "frame:") {
				t.Errorf("%s: thumb source %q, want a frame", what, src)
			}
		}
	}
	if n := e.count(`SELECT COUNT(*) FROM items WHERE library_id = ? AND kind = 'series'`, e.byName["shows"]); n != len(l.Series) {
		t.Errorf("%d series, want %d", n, len(l.Series))
	}
}

func deref(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func (e *e2e) checkYouTube(l *manifest.Library) {
	t := e.t
	for _, c := range l.Channels {
		var cid string
		for _, v := range c.Videos {
			id := e.itemByFile("youtube", v.Path, false)
			if id == "" {
				t.Errorf("video %s: no item", v.Path)
				continue
			}
			vi := e.item(id)
			if cid == "" {
				cid = vi.Parent
			}
			if vi.Kind != "video" || vi.Parent != cid || vi.Title != v.Title || vi.Premiered != v.UploadDate || vi.Ext["youtube"] != v.VideoID {
				t.Errorf("video %s: %+v", v.Path, vi)
			}
			f, _ := e.file("youtube", v.Path)
			e.checkSubs(f.ID, "video "+v.Path, v.Subtitles)
			if v.Thumb != "" {
				e.checkArt(id, "video "+v.Path, []manifest.Artwork{{Path: v.Thumb, Kind: manifest.ArtThumb}})
			}
		}
		if cid == "" {
			continue
		}
		ci := e.item(cid)
		if ci.Kind != "channel" || ci.Title != c.Name || ci.Ext["youtube"] != c.ChannelID {
			t.Errorf("channel %s: %+v", c.Name, ci)
		}
		e.checkArt(cid, "channel "+c.Name, c.Artwork)
	}
	if n := e.count(`SELECT COUNT(*) FROM items WHERE library_id = ? AND kind = 'channel'`, e.byName["youtube"]); n != len(l.Channels) {
		t.Errorf("%d channels, want %d", n, len(l.Channels))
	}
}

func (e *e2e) checkIgnoredAndProblems() {
	t := e.t
	for _, ig := range e.m.Ignored {
		lib, _, _ := strings.Cut(ig.Path, "/")
		r := rel(ig.Path)
		if n := e.count(`SELECT COUNT(*) FROM media_files WHERE library_id = ? AND (rel_path = ? OR rel_path LIKE ? || '/%')`, e.byName[lib], r, r); n != 0 {
			t.Errorf("ignored %s produced %d media files", ig.Path, n)
		}
	}
	for _, p := range e.m.Problems {
		// Report paths are "<root>:<path inside the root>"; the fixture
		// library is the media root "fx".
		if n := e.count(`SELECT COUNT(*) FROM scan_entries WHERE rel_path = ?`, "fx:"+p.Path); n == 0 {
			t.Errorf("problem %s (%s) not in the scan report", p.Path, p.Code)
		}
		if p.Code == "unparsed_episode" {
			if n := e.count(`SELECT COUNT(*) FROM scan_entries WHERE rel_path = ? AND code = ?`, "fx:"+p.Path, CodeUnparsedEpisode); n == 0 {
				t.Errorf("problem %s not reported as unparsed_episode", p.Path)
			}
		}
		lib, _, _ := strings.Cut(p.Path, "/")
		if f, ok := e.file(lib, p.Path); ok && f.Item != "" {
			t.Errorf("problem %s is attached to item %s", p.Path, f.Item)
		}
	}
}

// checkArtworkFiles verifies every artwork row has its three files and that
// the etag is the SHA-256 of the large one.
func (e *e2e) checkArtworkFiles(dataDir string) {
	rows, err := e.db.Query(`SELECT id, etag, width FROM artwork`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var id, etag string
		var width int
		_ = rows.Scan(&id, &etag, &width)
		n++
		for _, size := range []string{"small", "medium", "large"} {
			rel, ok := ArtworkRelPath(id, size)
			if !ok {
				e.t.Fatalf("bad artwork id %q", id)
			}
			b, err := os.ReadFile(filepath.Join(dataDir, rel))
			if err != nil || len(b) < 4 || b[0] != 0xff || b[1] != 0xd8 {
				e.t.Errorf("artwork %s %s: not a JPEG (%v)", id, size, err)
				continue
			}
			if size == "large" {
				sum := sha256.Sum256(b)
				if hex.EncodeToString(sum[:]) != etag || width <= 0 {
					e.t.Errorf("artwork %s: etag/width mismatch", id)
				}
			}
		}
	}
	if n == 0 {
		e.t.Error("no artwork rows")
	}
	if entries, _ := os.ReadDir(filepath.Join(dataDir, "artwork", "tmp")); len(entries) != 0 {
		e.t.Errorf("%d temporary artwork files left behind", len(entries))
	}
}

func (e *e2e) dumpReport() {
	rows, err := e.db.Query(`SELECT severity, code, rel_path, message FROM scan_entries ORDER BY id`)
	if err != nil {
		return
	}
	defer rows.Close()
	seen := map[string]bool{}
	for rows.Next() {
		var s, c, r, m string
		_ = rows.Scan(&s, &c, &r, &m)
		k := c + r
		if !seen[k] {
			seen[k] = true
			e.t.Logf("report: %s %s %s: %s", s, c, r, m)
		}
	}
}
