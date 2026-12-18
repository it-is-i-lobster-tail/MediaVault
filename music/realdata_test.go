package music

import (
	"context"
	"encoding/json"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/warmcache"
)

// TestRealLibrary imports a real music library and measures what a person
// with that library would notice. It runs only when
// MEDIAVAULT_TEST_REALDATA_ROOT names the library's root, which holds a
// .mediavault-library sentinel naming "demo" (the root is not written to),
// and MEDIAVAULT_TEST_REALDATA_MANIFEST the manifest
// mediavault-catalog-indexer wrote for it with -library demo -kind music.
// MEDIAVAULT_TEST_REALDATA_OUT, when set, receives the figures as JSON.
// MEDIAVAULT_TEST_REALDATA_NO_ARTWORK=1 skips artwork (every resize fails),
// for quick runs of the catalog and search alone;
// MEDIAVAULT_TEST_REALDATA_ANALYZE=1 runs ANALYZE before the searches (on
// PostgreSQL a large import leaves the planner without statistics until
// autovacuum's next pass). core/docs/storage-layout.md ("Search, real
// data") has the figures of a run and how its library was built.
//
// Measured: the first import (catalog rows, search changes and artwork
// resizing in one) and, apart, the catalog's share of it; the index
// catching up afterwards; the index build of a restart (from the database
// alone); the live heap the index adds; the database's size; end-to-end
// search latency through GET /v1/search, and the index's own, for prefix,
// one-word, multi-word and typo queries drawn from the library's own text;
// and the artwork warm-up after the page cache is dropped (when the host
// lets the process drop it).
func TestRealLibrary(t *testing.T) {
	root, manifest := os.Getenv("MEDIAVAULT_TEST_REALDATA_ROOT"), os.Getenv("MEDIAVAULT_TEST_REALDATA_MANIFEST")
	if root == "" || manifest == "" {
		t.Skip("MEDIAVAULT_TEST_REALDATA_ROOT and MEDIAVAULT_TEST_REALDATA_MANIFEST not set")
	}
	raw, e := os.ReadFile(manifest)
	if e != nil {
		t.Fatal(e)
	}
	var mf catalog.Manifest
	if e := json.Unmarshal(raw, &mf); e != nil {
		t.Fatal(e)
	}
	res := map[string]any{"tracks": len(mf.Tracks), "artwork_sources": len(mf.Artwork), "manifest_errors": len(mf.Errors)}
	var mediaBytes int64
	for _, tr := range mf.Tracks {
		mediaBytes += tr.Size
	}
	res["media_bytes"] = mediaBytes

	var mod *Module
	f := audiocoretest.New(t, func() []audiocore.Module { mod = New(); return []audiocore.Module{mod} })
	f.App.C.LibraryKinds = map[string]string{"demo": audiocore.KindMusic}
	f.Config.Libraries["demo"] = root
	if os.Getenv("MEDIAVAULT_TEST_REALDATA_NO_ARTWORK") == "1" {
		f.App.C.FFmpeg = "/nonexistent/ffmpeg" // catalog only: every resize fails and is skipped
	}
	h := f.Handler()
	alice, _ := f.Enroll(t, h, "alice-phone", "alice")
	l := &lib{t: t, f: f, h: h, id: "demo"}
	l.grant("alice", "demo")
	if e := os.WriteFile(filepath.Join(f.Config.ExchangeDir, "demo.json"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	ctx := context.Background()

	heap0 := liveHeap()
	start := time.Now()
	if e := f.App.Import(ctx, "demo"); e != nil {
		t.Fatal(e)
	}
	res["import_s"] = time.Since(start).Seconds()
	start = time.Now()
	l.catchUp()
	res["index_catch_up_s"] = time.Since(start).Seconds()
	res["heap_after_import_mb"] = float64(liveHeap()-heap0) / 1e6
	for _, s := range f.App.SearchStatus() {
		if s.Scope == audiocore.ScopeMusic {
			res["index_documents"] = s.Documents
			res["index_bytes_mb"] = float64(s.Bytes) / 1e6
		}
	}
	var counts [3]int
	for i, q := range []string{"music_tracks", "music_albums", "music_artists"} {
		if e := f.DB.QueryRow("SELECT count(*) FROM " + q).Scan(&counts[i]); e != nil {
			t.Fatal(e)
		}
	}
	res["db_tracks"], res["db_albums"], res["db_artists"] = counts[0], counts[1], counts[2]

	// A restart: the index is built from the database alone.
	f.App.Close()
	runtime.GC()
	heapClosed := liveHeap()
	start = time.Now()
	f.Open(t)
	h = f.Handler()
	l.f, l.h = f, h
	l.catchUp()
	res["restart_ready_s"] = time.Since(start).Seconds()
	for _, s := range f.App.SearchStatus() {
		if s.Scope == audiocore.ScopeMusic {
			res["restart_build_s"] = s.BuildDuration.Seconds()
			res["index_bytes_mb"] = float64(s.Bytes) / 1e6
		}
	}
	res["index_heap_mb"] = float64(liveHeap()-heapClosed) / 1e6

	if db.DialectOf(f.DB) == db.Postgres {
		res["database"] = "postgres"
		var n int64
		if e := f.DB.QueryRow(`SELECT CAST(COALESCE(SUM(pg_total_relation_size(c.oid)),0) AS BIGINT) FROM pg_class c JOIN pg_namespace s ON s.oid=c.relnamespace WHERE s.nspname=current_schema() AND c.relkind IN ('r','m')`).Scan(&n); e != nil {
			t.Fatal(e)
		}
		res["db_mb"] = float64(n) / 1e6
	} else {
		res["database"] = "sqlite"
		if _, e := f.DB.Exec("PRAGMA wal_checkpoint(TRUNCATE)"); e != nil {
			t.Logf("checkpoint: %v", e)
		}
		res["db_mb"] = float64(dirBytes(f.Config.StateDir, func(p string) bool { return strings.Contains(filepath.Base(p), ".db") })) / 1e6
	}

	if os.Getenv("MEDIAVAULT_TEST_REALDATA_ANALYZE") == "1" {
		if _, e := f.DB.Exec("ANALYZE"); e != nil {
			t.Fatal(e)
		}
	}

	// Queries from the library's own words.
	rng := rand.New(rand.NewPCG(1, 2))
	var words [][]string
	for _, tr := range mf.Tracks {
		for _, s := range append([]string{tr.Title, tr.Album}, tr.Artists...) {
			if w := realWords(s); len(w) > 0 {
				words = append(words, w)
			}
		}
	}
	pick := func(min, n int) []string {
		for range 1_000_000 {
			w := words[rng.IntN(len(words))]
			if len(w) < n {
				continue
			}
			i := rng.IntN(len(w) - n + 1)
			ok := true
			for _, x := range w[i : i+n] {
				ok = ok && utf8.RuneCountInString(x) >= min
			}
			if ok {
				return w[i : i+n]
			}
		}
		t.Fatalf("no %d words of %d runes in a row", n, min)
		return nil
	}
	const perKind = 400
	kinds := []struct {
		name string
		make func() string
	}{
		{"prefix3", func() string { return string([]rune(pick(4, 1)[0])[:3]) }},
		{"word", func() string { return pick(3, 1)[0] }},
		{"two_words", func() string { return strings.Join(pick(2, 2), " ") }},
		{"three_words", func() string { return strings.Join(pick(2, 3), " ") }},
		{"typo", func() string { return typo(rng, pick(6, 1)[0]) }},
	}
	searches := map[string]any{}
	for _, k := range kinds {
		var ds, ix []time.Duration
		hits := 0
		for i := range perKind {
			if i%200 == 0 {
				h = f.Handler() // a fresh per-device rate limiter (600/min)
			}
			q := k.make()
			s := time.Now()
			mod.ix.Search(search.Query{Text: q, Scopes: search.Scopes{IDs: []string{"demo"}}, Limit: 80})
			ix = append(ix, time.Since(s))
			target := "/v1/search?scope=music&limit=20&q=" + url.QueryEscape(q)
			s = time.Now()
			w := audiocoretest.Serve(h, audiocoretest.Request(alice, "GET", target, "", nil))
			ds = append(ds, time.Since(s))
			if w.Code != 200 {
				t.Fatalf("%s: %d %s", target, w.Code, w.Body)
			}
			var body struct {
				Results []json.RawMessage `json:"results"`
			}
			_ = json.Unmarshal(w.Body.Bytes(), &body)
			if len(body.Results) > 0 {
				hits++
			}
		}
		slices.Sort(ds)
		slices.Sort(ix)
		ms := func(ds []time.Duration, p int) float64 {
			return float64(ds[min(len(ds)-1, len(ds)*p/100)].Microseconds()) / 1000
		}
		searches[k.name] = map[string]any{"p50_ms": ms(ds, 50), "p95_ms": ms(ds, 95), "p99_ms": ms(ds, 99), "max_ms": ms(ds, 100),
			"index_p50_ms": ms(ix, 50), "index_p95_ms": ms(ix, 95), "index_p99_ms": ms(ix, 99), "found_pct": 100 * hits / perKind}
	}
	res["search"] = searches

	// Artwork: what the import cached, and the warm-up a restart runs.
	art := filepath.Join(f.Config.StateDir, "artwork")
	if e := os.MkdirAll(art, 0700); e != nil {
		t.Fatal(e)
	}
	res["artwork_mb"] = float64(dirBytes(art, func(string) bool { return true })) / 1e6
	res["artwork_grid_mb"] = float64(dirBytes(art, func(p string) bool {
		return strings.HasSuffix(p, "-96.jpg") || strings.HasSuffix(p, "-300.jpg")
	})) / 1e6
	res["page_cache_dropped"] = dropCaches()
	sr, e := os.OpenRoot(f.Config.StateDir)
	if e != nil {
		t.Fatal(e)
	}
	defer sr.Close()
	wr := warmcache.Warm(ctx, sr, warmcache.Options{Label: "audio artwork", Dir: "artwork", Suffixes: []string{"-96.jpg", "-300.jpg"},
		Budget: warmcache.DefaultBudget, Pause: warmcache.DefaultPause, Logger: audiocoretest.Quiet()})
	res["warm_files"], res["warm_mb"], res["warm_s"] = wr.Files, float64(wr.Bytes)/1e6, wr.Duration.Seconds()

	if os.Getenv("MEDIAVAULT_TEST_REALDATA_NO_ARTWORK") == "1" {
		writeResult(t, res)
		return
	}
	// The import again into an empty database with every artwork already
	// cached: the catalog's share of the first import, without the resizing.
	g := audiocoretest.New(t, modules)
	g.App.C.LibraryKinds = map[string]string{"demo": audiocore.KindMusic}
	g.Config.Libraries["demo"] = root
	if e := os.WriteFile(filepath.Join(g.Config.ExchangeDir, "demo.json"), raw, 0600); e != nil {
		t.Fatal(e)
	}
	if e := filepath.WalkDir(art, func(p string, d os.DirEntry, e error) error {
		if e != nil {
			return e
		}
		dst := filepath.Join(g.Config.StateDir, "artwork", strings.TrimPrefix(p, art))
		if d.IsDir() {
			return os.MkdirAll(dst, 0700)
		}
		return os.Link(p, dst)
	}); e != nil {
		t.Fatal(e)
	}
	start = time.Now()
	if e := g.App.Import(ctx, "demo"); e != nil {
		t.Fatal(e)
	}
	res["import_catalog_only_s"] = time.Since(start).Seconds()
	writeResult(t, res)
}

func writeResult(t *testing.T, res map[string]any) {
	out, _ := json.MarshalIndent(res, "", "  ")
	t.Logf("%s", out)
	if p := os.Getenv("MEDIAVAULT_TEST_REALDATA_OUT"); p != "" {
		if e := os.WriteFile(p, out, 0600); e != nil {
			t.Fatal(e)
		}
	}
}

func liveHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

func dirBytes(dir string, keep func(string) bool) int64 {
	var n int64
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, e error) error {
		if e == nil && d.Type().IsRegular() && keep(p) {
			if i, e := d.Info(); e == nil {
				n += i.Size()
			}
		}
		return nil
	})
	return n
}

// dropCaches empties the page cache so the warm-up reads from the disk;
// false when the host does not allow it (the figure is then a warm one).
func dropCaches() bool {
	exec := func() error {
		fd, e := os.OpenFile("/proc/sys/vm/drop_caches", os.O_WRONLY, 0)
		if e != nil {
			return e
		}
		defer fd.Close()
		_, e = fd.WriteString("3\n")
		return e
	}
	return exec() == nil
}

// realWords cuts s as the index does, roughly: runs of letters and digits.
func realWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}

// typo makes one realistic slip: an adjacent swap, a dropped letter or a
// wrong one, never at the first letter.
func typo(rng *rand.Rand, w string) string {
	r := []rune(w)
	i := 1 + rng.IntN(len(r)-2)
	switch rng.IntN(3) {
	case 0:
		r[i], r[i+1] = r[i+1], r[i]
	case 1:
		r = append(r[:i], r[i+1:]...)
	default:
		c := 'a' + rune(rng.IntN(25))
		if c >= r[i] {
			c++
		}
		r[i] = c
	}
	return string(r)
}
