package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audioserver"
	video "github.com/it-is-i-lobster-tail/mediavault/video/server"
)

// TestSearchScale fills a database with five times the library the
// sizing in core/docs/storage-layout.md is for, starts the one server on
// it, and logs what search costs there: each index's build time,
// documents and bytes, the Go heap the server holds once every index is
// built (and its peak during the builds), and the latency of real search
// requests through the HTTP handlers, signed in, per product.
//
// It is a measurement, not a check: it fails only when a search fails. It
// runs only when MEDIAVAULT_SCALE is set (the fraction of the full size:
// 1 is about 375k tracks, 30k albums, 10k books, 200k video items, 2k
// podcast shows and 100k episodes), never under -short, on SQLite, or on
// Postgres when MEDIAVAULT_TEST_POSTGRES_URL is set.
//
//	MEDIAVAULT_SCALE=1 go test -run TestSearchScale -timeout 2h -v ./core/cmd/mediavault/
func TestSearchScale(t *testing.T) {
	v := os.Getenv("MEDIAVAULT_SCALE")
	if testing.Short() || v == "" {
		t.Skip("MEDIAVAULT_SCALE not set: the search scale test is a measurement, run on request")
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f <= 0 || f > 4 {
		t.Fatalf("MEDIAVAULT_SCALE=%q: a fraction of the full size, above 0 and at most 4", v)
	}
	sz := scaleSizes(f)
	ctx := context.Background()

	env := map[string]string{
		"MEDIAVAULT_DATA_DIR":            t.TempDir(),
		"MEDIAVAULT_KEY_FILE":            testKeyFile(t),
		"MEDIAVAULT_STORE":               "fs",
		"MEDIAVAULT_STORE_DIR":           t.TempDir(),
		"MEDIAVAULT_MEDIA_ROOTS":         "films=" + t.TempDir(),
		"MEDIAVAULT_MEDIA_URL":           "http://127.0.0.1:1",
		"MEDIAVAULT_LISTEN":              "127.0.0.1:0",
		"MEDIAVAULT_VIDEO_WATCH":         "off",
		"MEDIAVAULT_VIDEO_SCAN_INTERVAL": "0",
	}
	dbName := "sqlite"
	if db.TestPostgresURL() != "" {
		dsn, drop, err := db.NewTestPostgresSchema(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(drop)
		file := filepath.Join(t.TempDir(), "postgres-url")
		if err := os.WriteFile(file, []byte(dsn), 0600); err != nil {
			t.Fatal(err)
		}
		env["MEDIAVAULT_DATABASE"], env["MEDIAVAULT_POSTGRES_URL_FILE"] = "postgres", file
		dbName = "postgres"
	}
	vcfg, err := video.LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	ts := signIn(t, vcfg)
	acfg := audioConfig(t)
	acfg.Libraries = map[string]string{"music": "", "books": "", "pods": ""}
	pod := t.TempDir()
	acfg.Podcasts = &audioserver.PodcastConfig{Staging: filepath.Join(pod, "staging"), Store: filepath.Join(pod, "store"), MaxBytes: 1 << 30,
		Sources: []audioserver.PodcastSource{{ID: "scale", Library: "pods", Title: "Scale"}}}
	for _, d := range []string{acfg.Podcasts.Staging, acfg.Podcasts.Store} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}

	d, err := video.OpenDB(ctx, vcfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	words := fillScale(t, ctx, d, ts.UserID, sz)
	t.Logf("filled the %s database in %v: %+v", dbName, time.Since(start).Round(time.Second), sz)
	d.Close()

	// The server's own heap, before it starts: what the test made is
	// garbage by now.
	runtime.GC()
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	baseHeap := ms.HeapAlloc

	built := make(chan slog.Record, 8)
	log := slog.New(&buildLog{out: built})
	prev := slog.Default()
	slog.SetDefault(log) // the audio feeders log through the default logger
	t.Cleanup(func() { slog.SetDefault(prev) })

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	sctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	start = time.Now()
	go func() { done <- serve(sctx, ln, vcfg, acfg, nil, log) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(60 * time.Second):
			t.Error("serve did not stop")
		}
	})

	// Every index builds in the background; the heap is sampled meanwhile
	// for its peak.
	type buildInfo struct {
		docs, bytes int64
		dur         time.Duration
	}
	builds := map[string]buildInfo{}
	var peak uint64
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(time.Hour)
	for len(builds) < 4 {
		select {
		case r := <-built:
			var name string
			var b buildInfo
			r.Attrs(func(a slog.Attr) bool {
				switch a.Key {
				case "index":
					name = a.Value.String()
				case "documents":
					b.docs = a.Value.Int64()
				case "bytes":
					b.bytes = a.Value.Int64()
				case "duration":
					b.dur = a.Value.Duration()
				}
				return true
			})
			builds[name] = b
		case <-tick.C:
			runtime.ReadMemStats(&ms)
			peak = max(peak, ms.HeapAlloc)
		case <-deadline:
			t.Fatalf("the indexes were not built within an hour: %v", builds)
		}
	}
	allBuilt := time.Since(start)
	runtime.GC()
	runtime.GC()
	runtime.ReadMemStats(&ms)
	held := ms.HeapAlloc

	// Searches, one at a time, as a signed-in user who sees everything,
	// paced under the per-client limits (video's search route allows 10 a
	// second, the audio API 600 a minute per device); a pause between
	// requests changes no request's own time.
	client := &http.Client{Timeout: time.Minute}
	pace := time.NewTicker(110 * time.Millisecond)
	defer pace.Stop()
	search := func(path string) time.Duration {
		<-pace.C
		req, _ := http.NewRequest("GET", base+path, nil)
		req.Header.Set("Authorization", "Bearer "+ts.AccessToken)
		t0 := time.Now()
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(res.Body)
		res.Body.Close()
		el := time.Since(t0)
		if res.StatusCode != 200 {
			t.Fatalf("%s: %d %s", path, res.StatusCode, body)
		}
		return el
	}
	products := []struct{ name, index, path string }{
		{"video", "video", "/api/v1/search?limit=20&q="},
		{"music", "music", "/v1/search?scope=music&limit=20&q="},
		{"audiobooks", "audiobooks", "/v1/search?scope=audiobooks&limit=20&q="},
		{"podcasts", "podcasts", "/v1/search?scope=podcasts&limit=20&q="},
	}
	r := rand.New(rand.NewSource(7))
	const runs = 200
	t.Logf("search scale, %s, MEDIAVAULT_SCALE=%s; %s/%s, %d CPUs (GOMAXPROCS %d), %s; measured here, not targets",
		dbName, v, runtime.GOOS, runtime.GOARCH, runtime.NumCPU(), runtime.GOMAXPROCS(0), runtime.Version())
	t.Logf("all four indexes built %v after start (in parallel); Go heap: %.0f MB before start, %.0f MB held after the builds (+%.0f MB), peak %.0f MB during them; Go runtime total %.0f MB; process RSS %s",
		allBuilt.Round(time.Millisecond), mb(baseHeap), mb(held), mb(held)-mb(baseHeap), mb(peak), mb(ms.Sys-ms.HeapReleased), rss())
	t.Logf("%-10s %9s %9s %9s | %-10s %8s %8s %8s %8s", "index", "docs", "MB", "build", "query", "p50", "p95", "p99", "mean")
	for _, p := range products {
		b := builds[p.index]
		qs := words[p.name]
		for _, kind := range []string{"prefix", "3 words", "typo"} {
			var lat []time.Duration
			for range runs {
				lat = append(lat, search(p.path+url.QueryEscape(qs.query(r, kind))))
			}
			p50, p95, p99, mean := percentiles(lat)
			size := "-" // a build log line without its bytes
			if b.bytes > 0 {
				size = fmt.Sprintf("%.1f", mb(uint64(b.bytes)))
			}
			first := fmt.Sprintf("%-10s %9d %9s %9v", p.name, b.docs, size, b.dur.Round(time.Millisecond))
			if kind != "prefix" {
				first = fmt.Sprintf("%-10s %9s %9s %9s", "", "", "", "")
			}
			t.Logf("%s | %-10s %8v %8v %8v %8v", first, kind, p50, p95, p99, mean)
		}
	}
}

// scaleSize is how many of each thing the scale test writes.
type scaleSize struct {
	Movies, Series, Seasons, Episodes, Channels, Videos, People int
	Tracks, Albums, Artists, Genres                             int
	Books                                                       int
	Shows, PodEpisodes                                          int
}

// scaleSizes is the full size times f: five times the library of
// core/docs/storage-layout.md, by its item counts.
func scaleSizes(f float64) scaleSize {
	n := func(full int) int { return max(int(float64(full)*f), 1) }
	return scaleSize{
		Movies: n(30000), Series: n(4000), Seasons: n(16000), Episodes: n(130000), Channels: n(1000), Videos: n(19000), People: n(80000),
		Tracks: n(375000), Albums: n(30000), Artists: n(12000), Genres: n(400),
		Books: n(10000),
		Shows: n(2000), PodEpisodes: n(100000),
	}
}

// vocab makes word-like text with a Zipf-like spread (s = 1.05), so a few
// words are in a large share of the documents, as "the" and "love" are.
type vocab struct {
	words []string
	z     *rand.Zipf
	r     *rand.Rand
}

func newVocab(seed int64, n int) *vocab {
	r := rand.New(rand.NewSource(seed))
	cons, vows := "bcdfghjklmnprstvwz", "aeiou"
	seen := map[string]bool{}
	v := &vocab{r: r}
	for len(v.words) < n {
		var b strings.Builder
		for range 1 + r.Intn(4) {
			b.WriteByte(cons[r.Intn(len(cons))])
			b.WriteByte(vows[r.Intn(len(vows))])
			if r.Intn(3) == 0 {
				b.WriteByte(cons[r.Intn(len(cons))])
			}
		}
		if w := b.String(); len(w) >= 2 && !seen[w] {
			seen[w] = true
			v.words = append(v.words, w)
		}
	}
	v.z = rand.NewZipf(r, 1.05, 1, uint64(n-1))
	return v
}

func (v *vocab) text(min, max int) string {
	n := min + v.r.Intn(max-min+1)
	ws := make([]string, n)
	for i := range ws {
		ws[i] = v.words[v.z.Uint64()]
	}
	return strings.Join(ws, " ")
}

// sample keeps some of a product's document texts for queries.
type sample struct{ texts []string }

func (s *sample) keep(r *rand.Rand, text string) {
	if len(s.texts) < 5000 && r.Intn(20) == 0 {
		s.texts = append(s.texts, text)
	} else if len(s.texts) >= 5000 && r.Intn(400) == 0 {
		s.texts[r.Intn(len(s.texts))] = text
	}
}

// query makes a query of kind from a kept text: the first three letters
// of one of its words, three of its words, or one word of five letters or
// more with two letters swapped.
func (s *sample) query(r *rand.Rand, kind string) string {
	for {
		ws := strings.Fields(s.texts[r.Intn(len(s.texts))])
		switch kind {
		case "prefix":
			w := ws[r.Intn(len(ws))]
			return w[:min(3, len(w))]
		case "3 words":
			if len(ws) < 3 {
				continue
			}
			i := r.Intn(len(ws) - 2)
			return strings.Join(ws[i:i+3], " ")
		case "typo":
			w := []byte(ws[r.Intn(len(ws))])
			if len(w) < 5 {
				continue
			}
			i := 1 + r.Intn(len(w)-2)
			if w[i] == w[i+1] {
				continue
			}
			w[i], w[i+1] = w[i+1], w[i]
			return string(w)
		}
	}
}

// fillScale writes the scale test's rows and grants user everything; it
// returns query samples by product.
func fillScale(t *testing.T, ctx context.Context, d *sql.DB, user string, sz scaleSize) map[string]*sample {
	t.Helper()
	v := newVocab(1, 60000)
	names := newVocab(2, 20000)
	r := v.r
	out := map[string]*sample{"video": {}, "music": {}, "audiobooks": {}, "podcasts": {}}
	id := func(prefix string, i int) string { return fmt.Sprintf("%s%026d", prefix, i) }
	hexID := func(prefix byte, i int) string { return fmt.Sprintf("%c%031x", prefix, i) }
	now := time.Now().UnixMilli()
	ins := func(table string, cols string, n int, row func(i int) []any) {
		t.Helper()
		if err := bulkInsert(ctx, d, table, cols, n, row); err != nil {
			t.Fatalf("fill %s: %v", table, err)
		}
	}

	// Access to everything.
	if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
		for _, q := range []string{
			`UPDATE users SET all_libraries = 1 WHERE id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, q, user); err != nil {
				return err
			}
		}
		for _, l := range []string{"music", "books", "pods"} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO audio_libraries(id) VALUES(?) ON CONFLICT DO NOTHING`, l); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO grants(account_id, library_id) VALUES(?, ?)`, user, l); err != nil {
				return err
			}
		}
		for _, l := range [][2]string{{"lm", "movies"}, {"ls", "shows"}, {"ly", "youtube"}} {
			if _, err := tx.ExecContext(ctx, `INSERT INTO libraries(id, name, kind, created_at, updated_at) VALUES(?, ?, ?, ?, ?)`, l[0], l[1], l[1], now, now); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Video: movies, series > seasons > episodes, channels > videos, and
	// the people credited on them.
	vs := out["video"]
	pre := map[string]string{"movie": "m", "series": "r", "season": "s", "episode": "e", "channel": "c", "video": "v"}
	item := func(lib, kind string, i int, parent, series any) []any {
		title := v.text(1, 5)
		vs.keep(r, title)
		var orig any
		if r.Intn(5) == 0 {
			orig = v.text(1, 4)
		}
		overview := v.text(15, 45)
		return []any{id(pre[kind], i), lib, kind, parent, series, kind + strconv.Itoa(i), title, strings.ToLower(title), orig, overview, now - int64(r.Intn(1e9)), now}
	}
	cols := "id,library_id,kind,parent_id,series_id,scan_key,title,sort_title,original_title,overview,added_at,updated_at"
	ins("items", cols, sz.Movies, func(i int) []any { return item("lm", "movie", i, nil, nil) })
	ins("items", cols, sz.Series, func(i int) []any { return item("ls", "series", i, nil, nil) })
	ins("items", cols, sz.Seasons, func(i int) []any {
		s := id("r", i%sz.Series)
		row := item("ls", "season", i, s, s)
		row[9] = nil
		return row
	})
	ins("items", cols, sz.Episodes, func(i int) []any {
		season := i % sz.Seasons
		return item("ls", "episode", i, id("s", season), id("r", season%sz.Series))
	})
	ins("items", cols, sz.Channels, func(i int) []any { return item("ly", "channel", i, nil, nil) })
	ins("items", cols, sz.Videos, func(i int) []any { return item("ly", "video", i, id("c", i%sz.Channels), nil) })
	ins("people", "id,name,name_key,sort_name", sz.People, func(i int) []any {
		n := names.text(2, 3) + " " + strconv.Itoa(i)
		vs.keep(r, n)
		return []any{id("p", i), n, n, n}
	})
	type credit struct {
		kind string
		n    int
		per  int
	}
	for _, c := range []credit{{"movie", sz.Movies, 10}, {"series", sz.Series, 8}, {"episode", sz.Episodes, 2}} {
		ins("item_people", "item_id,person_id,role,position", c.n*c.per, func(i int) []any {
			it, k := i/c.per, i%c.per
			return []any{id(pre[c.kind], it), id("p", (it*7919+k*104729)%sz.People), "actor", k}
		})
	}

	// Music: artists, albums, tracks with their artists and genres, and
	// the per-library statistics the artist and genre documents come from.
	m := out["music"]
	ins("music_artists", "id,name,sort_name,mbid,added_ns,shuffle", sz.Artists, func(i int) []any {
		n := names.text(1, 3)
		m.keep(r, n)
		return []any{hexID('a', i), n, n, "", now, i}
	})
	ins("music_genres", "id,name", sz.Genres, func(i int) []any { return []any{hexID('g', i), v.text(1, 2)} })
	albumArtist := func(al int) int { return (al * 31) % sz.Artists }
	ins("music_albums", "id,library_id,title,sort_title,artist_id,compilation,year,original_year,mb_release,mb_release_group,artwork,disc_count,track_count,duration_ms,added_ns,available,shuffle,fp", sz.Albums, func(i int) []any {
		title := v.text(1, 4)
		m.keep(r, title)
		return []any{hexID('b', i), "music", title, title, hexID('a', albumArtist(i)), 0, 2000, 2000, "", "", "", 1, 12, 3600000, now, 1, i, ""}
	})
	ins("music_tracks", "id,library_id,album_id,title,sort_title,artist_sort,disc,number,year,compilation,mb_recording,mb_track,mb_release,mb_artists,artwork,version,path,size,mtime_ns,codec,container,bitrate_kbps,sample_rate,bit_depth,channels,lossless,duration_ms,added_ns,available,vanished_ns,unmatched,shuffle,fp", sz.Tracks, func(i int) []any {
		title := v.text(1, 4)
		m.keep(r, title)
		return []any{hexID('t', i), "music", hexID('b', i%sz.Albums), title, title, "", 1, i / sz.Albums, 2000, 0, "", "", "", "[]", "", "v", "t/" + strconv.Itoa(i), 1, 1, "flac", "flac", 900, 44100, 16, 2, 1, 240000, now, 1, 0, 0, i, ""}
	})
	// Every tenth track has a second, featured artist.
	ins("music_track_artists", "track_id,ordinal,artist_id", sz.Tracks+sz.Tracks/10, func(i int) []any {
		if i < sz.Tracks {
			return []any{hexID('t', i), 0, hexID('a', albumArtist(i%sz.Albums))}
		}
		tr := (i - sz.Tracks) * 10
		return []any{hexID('t', tr), 1, hexID('a', (tr*13+5)%sz.Artists)}
	})
	ins("music_track_genres", "track_id,genre_id", sz.Tracks, func(i int) []any {
		return []any{hexID('t', i), hexID('g', (i%sz.Albums)%sz.Genres)}
	})
	if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
		for _, q := range []string{
			`INSERT INTO music_artist_stats(library_id,artist_id,album_count,track_count,artwork,artwork_year,artwork_album)
 SELECT 'music', x.artist_id, 0, COUNT(*), '', 0, '' FROM (SELECT ta.artist_id FROM music_track_artists ta) x GROUP BY x.artist_id`,
			`INSERT INTO music_genre_stats(library_id,genre_id,album_count,track_count)
 SELECT 'music', tg.genre_id, 0, COUNT(*) FROM music_track_genres tg GROUP BY tg.genre_id`,
		} {
			if _, err := tx.ExecContext(ctx, q); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Audiobooks.
	b := out["audiobooks"]
	ins("books", "id,library_id,title,author,narrator,series,available", sz.Books, func(i int) []any {
		title, author := v.text(1, 6), names.text(2, 2)
		b.keep(r, title+" "+author)
		series := ""
		if r.Intn(3) == 0 {
			series = v.text(1, 3)
		}
		return []any{hexID('k', i), "books", title, author, names.text(2, 2), series, 1}
	})

	// Podcasts: shows and their episodes.
	p := out["podcasts"]
	ins("podcast_shows", "id,source,library,title,publisher", sz.Shows, func(i int) []any {
		title := v.text(1, 4)
		p.keep(r, title)
		return []any{hexID('w', i), "scale/" + strconv.Itoa(i), "pods", title, names.text(1, 3)}
	})
	ins("podcast_episodes", "id,show_id,source_key,title,notes,published,seen_generation,status", sz.PodEpisodes, func(i int) []any {
		title := v.text(2, 8)
		p.keep(r, title)
		return []any{hexID('e', i), hexID('w', i%sz.Shows), strconv.Itoa(i), title, "", time.UnixMilli(now - int64(i)*3600000).UTC().Format(time.RFC3339), 0, "available"}
	})
	return out
}

// bulkInsert writes n rows of cols into table, many rows per statement
// and many statements per transaction.
func bulkInsert(ctx context.Context, d *sql.DB, table, cols string, n int, row func(i int) []any) error {
	ncol := len(strings.Split(cols, ","))
	per := max(1, min(500, 30000/ncol))
	one := "(" + strings.TrimSuffix(strings.Repeat("?,", ncol), ",") + ")"
	stmt := func(rows int) string {
		return "INSERT INTO " + table + "(" + cols + ") VALUES " + strings.TrimSuffix(strings.Repeat(one+",", rows), ",")
	}
	const perTx = 20000
	for start := 0; start < n; start += perTx {
		end := min(start+perTx, n)
		if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
			full, err := tx.PrepareContext(ctx, stmt(per))
			if err != nil {
				return err
			}
			defer full.Close()
			args := make([]any, 0, per*ncol)
			for i := start; i < end; i += per {
				k := min(per, end-i)
				args = args[:0]
				for j := range k {
					args = append(args, row(i+j)...)
				}
				if k == per {
					_, err = full.ExecContext(ctx, args...)
				} else {
					_, err = tx.ExecContext(ctx, stmt(k), args...)
				}
				if err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

func percentiles(d []time.Duration) (p50, p95, p99, mean time.Duration) {
	slices.Sort(d)
	at := func(q float64) time.Duration {
		return d[min(len(d)-1, int(q*float64(len(d))))].Round(10 * time.Microsecond)
	}
	var sum time.Duration
	for _, x := range d {
		sum += x
	}
	return at(0.50), at(0.95), at(0.99), (sum / time.Duration(len(d))).Round(10 * time.Microsecond)
}

func mb(b uint64) float64 { return float64(b) / (1 << 20) }

// rss is the process's resident set from /proc (Linux), which counts what
// the Go heap does not: SQLite's own allocations among them.
func rss() string {
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		return "unknown"
	}
	for line := range strings.SplitSeq(string(b), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return "unknown"
}

// buildLog passes on the "search index built" records, with the logger's
// attributes (the index name) folded in; it drops the rest.
type buildLog struct {
	out   chan<- slog.Record
	attrs []slog.Attr
}

func (h *buildLog) Enabled(context.Context, slog.Level) bool { return true }

func (h *buildLog) Handle(_ context.Context, r slog.Record) error {
	if r.Message != "search index built" {
		return nil
	}
	r = r.Clone()
	r.AddAttrs(h.attrs...)
	h.out <- r
	return nil
}

func (h *buildLog) WithAttrs(as []slog.Attr) slog.Handler {
	return &buildLog{out: h.out, attrs: append(slices.Clip(h.attrs), as...)}
}

func (h *buildLog) WithGroup(string) slog.Handler { return h }
