package music

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore/audiocoretest"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// TestImportScale imports a generated library, re-imports a changed
// manifest and times the hot read paths. MEDIAVAULT_TEST_SCALE sets the track count
// (default 2000; `make test-scale` uses 50000). MEDIAVAULT_TEST_SCALE_PLANS=1 logs
// EXPLAIN QUERY PLAN of every list, sort, genre and sync query (search is
// the in-memory index; its documents' load is the "search docs" plans).
// Import times exclude the index catching up, which is logged apart.
//
// Always checked: import cost grows linearly. The per-track time of the
// first import and of the changed re-import at n tracks must stay within
// maxImportGrowth of the per-track time at n/8 (linear work gives about 1,
// quadratic work 8).
// Wall-clock noise on a loaded host is handled by re-measuring both sizes,
// up to three times, before failing: only growth that holds in every attempt
// fails the test.
//
// Opt-in (MEDIAVAULT_TEST_SCALE_BOUNDS=1, and any run that sets MEDIAVAULT_TEST_SCALE):
// absolute bounds, scaled linearly from the 50k targets: first import 60 s,
// re-import 30 s; list, sort and search pages keep a p95 under 150 ms with 8
// concurrent clients at any size. They are machine- and load-dependent, so
// the default suite only logs them.
func TestImportScale(t *testing.T) {
	n := 2000
	if v := os.Getenv("MEDIAVAULT_TEST_SCALE"); v != "" {
		var e error
		if n, e = strconv.Atoi(v); e != nil || n < 100 {
			t.Fatalf("MEDIAVAULT_TEST_SCALE=%q", v)
		}
	}
	if testing.Short() {
		n = 1000
	}
	enforce := os.Getenv("MEDIAVAULT_TEST_SCALE_BOUNDS") == "1" || os.Getenv("MEDIAVAULT_TEST_SCALE") != ""
	factor := float64(n) / 50000
	bound := func(d time.Duration) time.Duration {
		b := time.Duration(float64(d) * factor)
		if race {
			b *= 10
		}
		return max(b, 2*time.Second)
	}

	const maxImportGrowth = 3.0
	small := n / 8
	perTrack := func(d time.Duration, size int) float64 { return float64(d) / float64(size) }
	var l *lib
	var first, again time.Duration
	for attempt := 1; ; attempt++ {
		_, sFirst, sAgain := scaleImport(t, small)
		l, first, again = scaleImport(t, n)
		gFirst := perTrack(first, n) / perTrack(sFirst, small)
		gAgain := perTrack(again, n) / perTrack(sAgain, small)
		t.Logf("attempt %d: first import %d tracks %v, %d tracks %v (growth %.2f); re-import %v, %v (growth %.2f)",
			attempt, small, sFirst, n, first, gFirst, sAgain, again, gAgain)
		if gFirst <= maxImportGrowth && gAgain <= maxImportGrowth {
			break
		}
		if attempt == 3 {
			t.Errorf("import cost grows faster than linear: per-track time x%.2f (first) and x%.2f (re-import) from %d to %d tracks, limit x%.1f",
				gFirst, gAgain, small, n, maxImportGrowth)
			break
		}
	}
	t.Logf("%d tracks: first import %v (bound %v, enforced %v)", n, first, bound(60*time.Second), enforce)
	if first > bound(60*time.Second) && enforce {
		t.Errorf("first import took %v", first)
	}
	t.Logf("%d tracks: changed re-import %v (bound %v, enforced %v)", n, again, bound(30*time.Second), enforce)
	if again > bound(30*time.Second) && enforce {
		t.Errorf("re-import took %v", again)
	}

	// Read paths: p95 over repeated calls, 8 concurrent clients.
	timed := func(name, target string, want int) {
		t.Helper()
		var mu sync.Mutex
		var ds []time.Duration
		var wg sync.WaitGroup
		for range 8 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for range 5 {
					s := time.Now()
					w := audiocoretest.Serve(l.h, audiocoretest.Request(l.alice, "GET", target, "", nil))
					d := time.Since(s)
					if w.Code != want {
						t.Errorf("%s: %d %s", target, w.Code, w.Body)
					}
					mu.Lock()
					ds = append(ds, d)
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
		p95 := ds[len(ds)*95/100]
		t.Logf("%-28s p95 %v", name, p95)
		if p95 > 150*time.Millisecond && !race && enforce {
			t.Errorf("%s p95 %v", name, p95)
		}
	}
	timed("tracks first page", "/v1/music/tracks", 200)
	timed("tracks -added", "/v1/music/tracks?sort=-added", 200)
	timed("tracks artist", "/v1/music/tracks?sort=artist", 200)
	timed("tracks random", "/v1/music/tracks?sort=random&seed=7", 200)
	timed("albums first page", "/v1/albums", 200)
	timed("albums -year", "/v1/albums?sort=-year", 200)
	timed("artists first page", "/v1/artists", 200)
	timed("genres", "/v1/genres", 200)
	timed("search a", "/v1/search?scope=music&q=a", 200)
	timed("search track 01", "/v1/search?scope=music&q=track%20001", 200)
	timed("sync first page", "/v1/sync", 200)
	var tracks struct {
		Tracks []Track `json:"tracks"`
	}
	l.get(l.alice, "/v1/music/tracks?limit=100", 200, &tracks)
	s := time.Now()
	var h http.Handler
	for i := range 2000 {
		if i%500 == 0 {
			h = l.f.Handler() // a fresh per-device rate limiter (600/min)
		}
		id := tracks.Tracks[i%len(tracks.Tracks)].ID
		w := audiocoretest.Serve(h, audiocoretest.Request(l.alice, http.MethodPut, "/v1/me/favourites/music_track/"+id, "", nil))
		if w.Code != 204 {
			t.Fatalf("favourite %d", w.Code)
		}
	}
	t.Logf("%-28s %v each", "favourite PUT", time.Since(s)/2000)
	if os.Getenv("MEDIAVAULT_TEST_SCALE_PLANS") != "" {
		logPlans(t, l)
	}
}

// scaleImport builds a library of n generated tracks, times its first import,
// then retags 10%, moves 1% and removes 1% and times the re-import.
func scaleImport(t *testing.T, n int) (l *lib, first, again time.Duration) {
	t.Helper()
	l = newLib(t)
	l.grant("alice", "demo")
	genres := []string{"Rock", "Jazz", "Ambient", "Classical", "Folk", "Electronic", "Hip-Hop", "Blues"}
	for i := range n {
		artist, album := i/50, i/10
		l.add(fmt.Sprintf("Artist %04d/Album %05d/%02d Track %06d.mp3", artist, album, i%10+1, i), "payload-"+strconv.Itoa(i), catalog.MusicTrack{
			Title: fmt.Sprintf("Track %06d", i), Artists: []string{fmt.Sprintf("Artist %04d", artist)}, Album: fmt.Sprintf("Album %05d", album),
			Number: i%10 + 1, Year: 1960 + album%60, Genres: []string{genres[album%len(genres)]},
		})
	}
	first = timedImport(t, l, "first ")

	// 10% retagged, 1% moved, 1% removed.
	for i := 0; i < n; i += 10 {
		p := fmt.Sprintf("Artist %04d/Album %05d/%02d Track %06d.mp3", i/50, i/10, i%10+1, i)
		tr := l.files[p]
		tr.Title += " (remastered)"
		l.files[p] = tr
	}
	for i := 3; i < n; i += 100 {
		p := fmt.Sprintf("Artist %04d/Album %05d/%02d Track %06d.mp3", i/50, i/10, i%10+1, i)
		l.move(p, strings.Replace(p, ".mp3", " (moved).mp3", 1))
	}
	for i := 7; i < n; i += 100 {
		l.remove(fmt.Sprintf("Artist %04d/Album %05d/%02d Track %06d.mp3", i/50, i/10, i%10+1, i))
	}
	again = timedImport(t, l, "changed re-")
	return l, first, again
}

// timedImport times one import (which records one search change per
// changed document in its transaction, no index rows) and logs, apart,
// how long the in-memory index then takes to apply those changes.
func timedImport(t *testing.T, l *lib, what string) time.Duration {
	t.Helper()
	start := time.Now()
	if e := l.importManifest(); e != nil {
		t.Fatal(e)
	}
	d := time.Since(start)
	var changes int
	if e := l.f.App.Read().QueryRow("SELECT count(*) FROM search_changes WHERE index_name='music'").Scan(&changes); e != nil {
		t.Fatal(e)
	}
	start = time.Now()
	l.catchUp()
	t.Logf("%d tracks: %simport %v; search index caught up in %v (%d change rows so far)", len(l.files), what, d, time.Since(start), changes)
	return d
}

// logPlans prints the query plan of each catalog query shape.
func logPlans(t *testing.T, l *lib) {
	acct := "alice"
	sc, err := l.f.App.Access.For(t.Context(), acct, 0)
	if err != nil {
		t.Fatal(err)
	}
	p := audiocore.Principal{Scope: sc}
	tl := "SELECT t.id FROM music_tracks t WHERE " + p.VisibleSQL("t.library_id", "t.album_id") + " AND t.available=1"
	al := "SELECT al.id FROM music_albums al WHERE " + p.VisibleSQL("al.library_id", "al.id") + " AND al.available=1"
	q := map[string]string{
		"tracks title":               tl + " ORDER BY lower(t.sort_title) ASC,t.id ASC LIMIT 51",
		"tracks title, one library":  trackPageSQL(p, "", " AND t.available=1 ORDER BY lower(t.sort_title) ASC,t.id ASC LIMIT 51"),
		"tracks -added, one library": trackPageSQL(p, "", " AND t.available=1 ORDER BY t.added_ns DESC,t.id DESC LIMIT 51"),
		"albums -year, one library":  al + " ORDER BY al.year DESC,al.id DESC LIMIT 51",
		"tracks -added":              tl + " ORDER BY t.added_ns DESC,t.id DESC LIMIT 51",
		"tracks artist":              tl + " ORDER BY lower(t.artist_sort) ASC,t.id ASC LIMIT 51",
		"tracks year page2":          tl + " AND (t.year,t.id)>(1990,'x') ORDER BY t.year ASC,t.id ASC LIMIT 51",
		"tracks album sort":          "SELECT t.id FROM music_tracks t JOIN music_albums al ON al.id=t.album_id WHERE " + p.VisibleSQL("t.library_id", "t.album_id") + " AND t.available=1 ORDER BY lower(al.sort_title) ASC,t.id ASC LIMIT 51",
		"tracks of album":            tl + " AND t.album_id='x' ORDER BY lower(t.sort_title) ASC,t.id ASC LIMIT 51",
		"tracks genre":               tl + " AND EXISTS(SELECT 1 FROM music_track_genres tg WHERE tg.track_id=t.id AND tg.genre_id='x') ORDER BY lower(t.sort_title) ASC,t.id ASC LIMIT 51",
		"tracks random":              "SELECT id,k FROM (SELECT id,(shuffle*48271+7)%2147483647 AS k FROM (SELECT t.id,t.shuffle FROM music_tracks t WHERE t.library_id='demo' AND t.available=1)) ORDER BY k,id LIMIT 51",
		"tracks rows":                "SELECT " + trackCols + trackFrom(p) + " WHERE t.id IN ('a','b','c')",
		"albums title":               al + " ORDER BY lower(al.sort_title) ASC,al.id ASC LIMIT 51",
		"albums -year":               al + " ORDER BY al.year DESC,al.id DESC LIMIT 51",
		"albums -added":              al + " ORDER BY al.added_ns DESC,al.id DESC LIMIT 51",
		"albums artist":              "SELECT al.id FROM music_albums al JOIN music_artists aa ON aa.id=al.artist_id WHERE " + p.VisibleSQL("al.library_id", "al.id") + " AND al.available=1 ORDER BY lower(aa.sort_name) ASC,al.id ASC LIMIT 51",
		"albums rows":                "SELECT " + albumCols + albumFrom(p) + " WHERE al.id IN ('a','b')",
		"artists name":               "SELECT a.id FROM music_artists a WHERE " + visibleArtist(p) + " ORDER BY lower(a.sort_name) ASC,a.id ASC LIMIT 51",
		"artists rows":               "SELECT " + artistCols(p) + " FROM music_artists a WHERE " + visibleArtist(p) + " AND a.id IN ('a','b')",
		"genres":                     "SELECT * FROM (" + genreRows(p, false) + ") ge WHERE tracks>0 ORDER BY lower(ge.name) ASC,ge.id ASC LIMIT 201",
		"search docs tracks":         searchQueries["music_track"] + " AND t.id IN ('a','b')",
		"search docs artists":        searchQueries["artist"] + " AND s.artist_id IN ('a','b')",
		"search snapshot albums":     searchQueries["album"] + " AND al.library_id='demo'",
		"sync tracks":                "SELECT t.id FROM music_tracks t WHERE t.library_id='demo' AND t.available=1 AND t.id>'' ORDER BY t.id LIMIT 200",
		"sync artists":               "SELECT a.id FROM music_artists a WHERE a.id>'' AND (EXISTS(SELECT 1 FROM music_albums al WHERE al.artist_id=a.id AND al.library_id='demo' AND al.available=1) OR EXISTS(SELECT 1 FROM music_track_artists ta JOIN music_tracks t ON t.id=ta.track_id WHERE ta.artist_id=a.id AND t.library_id='demo' AND t.available=1)) ORDER BY a.id LIMIT 200",
		"sync genres":                "SELECT genre_id FROM music_genre_stats WHERE library_id='demo' AND genre_id>'' ORDER BY genre_id LIMIT 200",
		"sync delta":                 "SELECT seq,kind,item_id FROM music_changes WHERE seq>0 AND library_id IN ('demo') ORDER BY seq LIMIT 200",
		"favourites":                 "SELECT kind,item_id,created_ns FROM music_favourites WHERE account_id='alice' ORDER BY created_ns DESC,kind DESC,item_id DESC LIMIT 51",
		"unmatched":                  "SELECT t.id FROM music_tracks t WHERE t.library_id='demo' AND t.unmatched=1 AND t.available=1 ORDER BY t.path,t.id LIMIT 51",
		"home plays":                 "SELECT track_id,max(started_ns) s FROM music_plays WHERE account_id='alice' GROUP BY track_id ORDER BY s DESC LIMIT 40",
	}
	names := sortedKeys(q)
	for _, name := range names {
		query := q[name]
		var args []any
		switch name {
		case "tracks rows", "albums rows":
			args = append([]any{acct}, p.VisibleArgs()...)
		case "artists rows":
			args = p.VisibleArgs(acct)
		default:
			if strings.Contains(query, "?") {
				args = p.VisibleArgs()
			}
		}
		rows, e := l.f.App.Read().QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+query, args...)
		if e != nil {
			t.Errorf("%s: %v", name, e)
			continue
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			_ = rows.Scan(&id, &parent, &unused, &detail)
			plan = append(plan, detail)
		}
		rows.Close()
		if name == "tracks title, one library" && (!strings.Contains(strings.Join(plan, " "), "library_id=?") || strings.Contains(strings.Join(plan, " "), "TEMP B-TREE")) {
			t.Error("single-library page did not use the library sort index")
		}
		t.Logf("PLAN %s:\n    %s", name, strings.Join(plan, "\n    "))
	}
}
