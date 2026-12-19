package library

// Query-plan and timing report for the hot read paths with a larger
// database. Informational: it logs, it never fails on a slow plan.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// planSQL builds the statement ListItems runs for f (the real builder, so
// the plans and timings are those of the production query).
func planSQL(lib string, f ItemFilter, p Page, withCursor bool) (string, []any) {
	a := access.Set{UserID: "u1", View: access.Scope{Libraries: []string{lib}}}
	q, err := buildItemsQuery(a, f, p)
	if err != nil {
		panic(err)
	}
	if withCursor {
		key := json.RawMessage(`"m"`)
		if q.sortName == SortByAdded {
			key = json.RawMessage(`500000`)
		}
		p.Cursor = encodeCursor(itemCursor{Sort: q.sortName, Desc: f.Desc, Key: key, ID: "x", Shape: q.shape})
		if q, err = buildItemsQuery(a, f, p); err != nil {
			panic(err)
		}
	}
	return q.sql, q.args
}

var sqlcArg = regexp.MustCompile(`sqlc\.arg\((\w+)\)`)

// namedQuery extracts a sqlc query by name from queries/*.sql, with its
// sqlc.arg(x) placeholders rewritten to @x.
func namedQuery(t *testing.T, file, name string) string {
	t.Helper()
	b, err := os.ReadFile("queries/" + file)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	i := strings.Index(s, "-- name: "+name+" ")
	if i < 0 {
		t.Fatalf("query %s not found", name)
	}
	s = s[i:]
	if j := strings.Index(s[3:], "-- name:"); j >= 0 {
		s = s[:j+3]
	}
	return sqlcArg.ReplaceAllString(s, "@$1")
}

func TestReportQueryPlans(t *testing.T) {
	if db.TestPostgresURL() != "" {
		t.Skip("reads SQLite's EXPLAIN QUERY PLAN; the tests are running on Postgres")
	}
	ctx := context.Background()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	nMovies, nSeries := 8000, 400
	if planRace {
		nMovies, nSeries = 600, 40
	}
	rnd := rand.New(rand.NewPCG(5, 5))
	mkLib := func(name string) string {
		l, err := accesstest.CreateLibrary(ctx, d, name, KindShows, nil)
		if err != nil {
			t.Fatal(err)
		}
		return l.ID
	}
	libA, libB := mkLib("libA"), mkLib("libB")
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(_ any, err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"u1", "u2"} {
		must(tx.Exec(`INSERT INTO users (id, display_name, created_at, updated_at) VALUES (?, ?, 0, 0)`, id, id))
	}

	for g := 0; g < 20; g++ {
		must(tx.Exec(`INSERT INTO genres (id, name, name_key) VALUES (?, ?, ?)`, fmt.Sprint("g", g), fmt.Sprint("genre", g), fmt.Sprint("genre", g)))
	}
	n := 0
	item := func(lib, kind, parent, series string, season, idx int) string {
		n++
		id := fmt.Sprintf("i%07d", n)
		title := fmt.Sprintf("Title %d", rnd.IntN(100000))
		must(tx.Exec(`INSERT INTO items (id, library_id, kind, parent_id, series_id, scan_key, title, sort_title, year, community_rating, season_number, index_number, external_ids, added_at, updated_at)
			VALUES (?, ?, ?, NULLIF(?, ''), NULLIF(?, ''), ?, ?, ?, ?, ?, ?, ?, '{}', ?, ?)`,
			id, lib, kind, parent, series, id, title, strings.ToLower(title), 1950+rnd.IntN(70), float64(rnd.IntN(100))/10, season, idx, rnd.IntN(1_000_000), rnd.IntN(1_000_000)))
		if rnd.IntN(3) == 0 {
			must(tx.Exec(`INSERT OR IGNORE INTO item_genres VALUES (?, ?)`, id, fmt.Sprint("g", rnd.IntN(20))))
		}
		return id
	}
	var firstSeries, firstSeason string
	for _, lib := range []string{libA, libB} {
		for i := 0; i < nMovies; i++ {
			id := item(lib, "movie", "", "", 0, 0)
			if rnd.IntN(3) == 0 {
				must(tx.Exec(`INSERT INTO user_data (user_id, item_id, played, play_count, favourite, position_ms, last_played_at, updated_at) VALUES ('u1', ?, ?, 1, ?, ?, ?, ?)`,
					id, rnd.IntN(2), rnd.IntN(10)/9, rnd.IntN(2)*1000, rnd.IntN(1_000_000), rnd.IntN(1_000_000)))
			}
		}
		for i := 0; i < nSeries; i++ {
			s := item(lib, "series", "", "", 0, 0)
			se := item(lib, "season", s, s, 0, 1)
			if firstSeries == "" && lib == libA {
				firstSeries, firstSeason = s, se
			}
			for e := 1; e <= 6; e++ {
				id := item(lib, "episode", se, s, 1, e)
				if rnd.IntN(2) == 0 {
					must(tx.Exec(`INSERT INTO user_data (user_id, item_id, played, play_count, position_ms, last_played_at, updated_at) VALUES ('u1', ?, ?, 1, ?, ?, ?)`,
						id, rnd.IntN(2), rnd.IntN(2)*1000, rnd.IntN(1_000_000), rnd.IntN(1_000_000)))
				}
			}
		}
	}
	must(tx.Exec(`UPDATE items SET child_count = (SELECT COUNT(*) FROM items l WHERE l.parent_id = items.id OR l.series_id = items.id) WHERE kind IN ('series', 'season')`))
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	must(d.Exec(`ANALYZE`))
	t.Logf("%d items, %d user_data rows (race build: %v)", n, countOf(t, d, `SELECT COUNT(*) FROM user_data`), planRace)

	type shape struct {
		name string
		q    string
		args []any
	}
	var shapes []shape
	add := func(name string, f ItemFilter, p Page, cursor bool) {
		q, args := planSQL(libA, f, p, cursor)
		shapes = append(shapes, shape{name, q, args})
	}
	yes := true
	y := 1990
	add("browse library by title (default)", ItemFilter{LibraryID: libA}, Page{}, false)
	add("browse all libraries by title", ItemFilter{}, Page{}, false)
	add("browse by title, deep page (cursor)", ItemFilter{}, Page{}, true)
	add("browse movies by year desc", ItemFilter{Kinds: []string{"movie"}, Sort: SortByYear, Desc: true}, Page{}, false)
	add("browse movies by rating", ItemFilter{Kinds: []string{"movie"}, Sort: SortByRating}, Page{}, false)
	add("browse movies by added desc", ItemFilter{Kinds: []string{"movie"}, Sort: SortByAdded, Desc: true}, Page{}, false)
	add("genre filter", ItemFilter{GenreID: "g3", Kinds: []string{"movie"}}, Page{}, false)
	add("year filter", ItemFilter{Year: &y, Kinds: []string{"movie"}}, Page{}, false)
	add("unplayed filter (movies)", ItemFilter{Played: new(bool), Kinds: []string{"movie"}}, Page{}, false)
	add("played filter (series)", ItemFilter{Played: &yes, Kinds: []string{"series"}}, Page{}, false)
	add("favourites filter", ItemFilter{Favourite: &yes, Kinds: []string{"movie"}}, Page{}, false)
	add("children of a season (episodes)", ItemFilter{ParentID: firstSeason, Sort: sortByIndex}, Page{}, false)
	add("children of a series", ItemFilter{ParentID: firstSeries, Sort: sortByIndex}, Page{}, false)
	for _, name := range []string{"ContinueWatchingIDs", "FavouriteIDs", "NextUpIDs"} {
		shapes = append(shapes, shape{"home: " + name, namedQuery(t, "userdata.sql", name), []any{sqlNamed("user_id", "u1"), sqlNamed("system", 0), sqlNamed("libs", idsJSON([]string{libA})), sqlNamed("titles", "[]"), sqlNamed("lim", 20)}})
	}
	shapes = append(shapes,
		shape{"home: LatestIDs", namedQuery(t, "userdata.sql", "LatestIDs"), []any{sqlNamed("library_id", libA), sqlNamed("lim", 16)}},
		shape{"genres list", namedQuery(t, "people.sql", "ListGenres"), []any{sqlNamed("library_id", ""), sqlNamed("system", 0), sqlNamed("libs", idsJSON([]string{libA})), sqlNamed("titles", "[]")}},
		shape{"people list", namedQuery(t, "people.sql", "ListPeople"), []any{sqlNamed("library_id", ""), sqlNamed("system", 0), sqlNamed("libs", idsJSON([]string{libA})), sqlNamed("titles", "[]"), sqlNamed("q", ""), sqlNamed("after_id", ""), sqlNamed("after_sort", ""), sqlNamed("lim", 51)}},
		shape{"episode neighbours", namedQuery(t, "items.sql", "GetEpisodeNeighbours"), []any{sqlNamed("series_id", firstSeries), sqlNamed("id", "i0000003")}},
	)
	for _, sh := range shapes {
		rows, err := d.QueryContext(ctx, "EXPLAIN QUERY PLAN "+sh.q, sh.args...)
		if err != nil {
			t.Errorf("%s: explain: %v", sh.name, err)
			continue
		}
		var lines []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			lines = append(lines, detail)
		}
		rows.Close()
		var scans []string
		for _, l := range lines {
			if strings.HasPrefix(l, "SCAN ") && !strings.Contains(l, "USING") && !strings.Contains(l, "json_each") && !strings.Contains(l, "CO-ROUTINE") {
				scans = append(scans, l)
			}
		}
		// Time the real thing.
		best := time.Hour
		for i := 0; i < 3; i++ {
			st := time.Now()
			r, err := d.QueryContext(ctx, sh.q, sh.args...)
			if err != nil {
				t.Errorf("%s: %v", sh.name, err)
				break
			}
			cols, _ := r.Columns()
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			rowsN := 0
			for r.Next() {
				_ = r.Scan(ptrs...)
				rowsN++
			}
			r.Close()
			if el := time.Since(st); el < best {
				best = el
			}
		}
		flag := ""
		if len(scans) > 0 {
			flag = "  <-- full scan: " + strings.Join(scans, " | ")
		}
		t.Logf("%-42s %9v%s", sh.name, best.Round(10*time.Microsecond), flag)
		if testing.Verbose() {
			for _, l := range lines {
				t.Logf("      %s", l)
			}
		}
	}
}

func countOf(t *testing.T, d *sql.DB, q string) int64 {
	var n int64
	if err := d.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func sqlNamed(name string, v any) any { return sql.Named(name, v) }
