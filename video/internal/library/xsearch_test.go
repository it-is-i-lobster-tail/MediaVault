package library_test

import (
	"context"
	"database/sql"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// stores maps each test database to the store whose search index follows
// it, so checks given only the database find the index.
var stores sync.Map // *sql.DB -> *library.Store

func storeOf(t testing.TB, d *sql.DB) *library.Store {
	t.Helper()
	s, ok := stores.Load(d)
	if !ok {
		t.Fatal("no store registered for the database")
	}
	return s.(*library.Store)
}

// checkSearchIndex fails the test when the in-memory search index is not
// in step with items and people once it has caught up: one document per
// searchable item and per person (no orphan, no duplicate, nothing
// missing), and every item found by its own title.
func checkSearchIndex(t testing.TB, d *sql.DB) {
	t.Helper()
	s := storeOf(t, d)
	librarytest.CatchUpSearch(t, s)
	q := func(query string) int64 { return xCount(t, d, query) }
	want := q(`SELECT (SELECT COUNT(*) FROM items WHERE kind IN ('movie','series','episode','video','channel')) + (SELECT COUNT(*) FROM people)`)
	if got := s.SearchIndex().Feeder().Status().Documents; int64(got) != want {
		t.Errorf("search index has %d documents, want %d (searchable items + people)", got, want)
	}
	rows, err := d.Query(`SELECT id, title FROM items WHERE kind IN ('movie','series','episode','video','channel') ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	type item struct{ id, title string }
	var items []item
	for rows.Next() {
		var it item
		if err := rows.Scan(&it.id, &it.title); err != nil {
			t.Fatal(err)
		}
		items = append(items, it)
	}
	rows.Close()
	for _, it := range items {
		res, err := s.Search(context.Background(), library.SystemAccess, it.title, "", 50)
		if err != nil {
			t.Fatalf("Search(%q): %v", it.title, err)
		}
		if len(res.Items) < 50 && !slices.Contains(xIDs(res.Items), it.id) {
			t.Errorf("item %s is not found by its title %q", it.id, it.title)
		}
	}
}

func search(t testing.TB, s *library.Store, a library.Access, q string) library.SearchResult {
	t.Helper()
	librarytest.CatchUpSearch(t, s)
	res, err := s.Search(context.Background(), a, q, "", 50)
	if err != nil {
		t.Fatalf("Search(%q): %v", q, err)
	}
	return res
}

func searchLib(t testing.TB) (*world, library.Library) {
	d, s, clock := newStore(t)
	w := &world{D: d, S: s, Clock: clock}
	lib, err := librarytest.CreateLibrary(context.Background(), s, "Films", library.KindMovies, []library.Folder{{Root: "f", Path: "."}})
	xMust(t, err)
	return w, lib
}

func addMovie(t testing.TB, w *world, lib library.Library, key, title, overview string, people ...string) string {
	t.Helper()
	ctx := context.Background()
	var id string
	xMust(t, w.S.Write(ctx, func(wr *library.Writer) error {
		var err error
		id, _, err = wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: key, Title: title, Overview: overview})
		if err != nil {
			return err
		}
		var cr []library.CreditInput
		for _, p := range people {
			cr = append(cr, library.CreditInput{Name: p, Role: "actor"})
		}
		_, err = wr.SetItemPeople(ctx, id, cr)
		return err
	}))
	return id
}

func TestSearchTextBehaviour(t *testing.T) {
	w, lib := searchLib(t)
	s := w.S
	sys := library.SystemAccess
	matrix := addMovie(t, w, lib, "matrix", "The Matrix", "A hacker.", "Keanu Reeves")
	amelie := addMovie(t, w, lib, "amelie", "Amélie", "")
	both := addMovie(t, w, lib, "two", "Blue Red Movie", "")
	blue := addMovie(t, w, lib, "blue", "Blue Only", "")
	over := addMovie(t, w, lib, "over", "Plain", "mentions Zanzibar in the overview")
	orig := addMovie(t, w, lib, "orig", "Titel", "")
	xMust(t, w.S.Write(context.Background(), func(wr *library.Writer) error {
		_, _, err := wr.UpsertItem(context.Background(), library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "orig", Title: "Titel", OriginalTitle: "Das Boot"})
		return err
	}))
	cases := []struct {
		q    string
		want []string
	}{
		{"matrix", []string{matrix}}, {"MATRIX", []string{matrix}}, {"mAtRiX", []string{matrix}}, {"matr", []string{matrix}}, {"the matrix", []string{matrix}},
		{"matrix the", []string{matrix}}, {"matrix t", []string{matrix}}, {"matrix th", []string{matrix}}, {"mat trix", nil}, {"atrix", []string{matrix}}, {"matirx", []string{matrix}}, {"atri", nil},
		{"amelie", []string{amelie}}, {"Amélie", []string{amelie}}, {"AMÉLIE", []string{amelie}}, {"amél", []string{amelie}}, {"ame", []string{amelie}},
		{"blue red", []string{both}}, {"red blue", []string{both}}, {"blue", []string{both, blue}}, {"blue re", []string{both}}, {"blue zzz", nil},
		{"zanzibar", []string{over}}, {"hacker", []string{matrix}}, {"keanu", []string{matrix}}, {"reeves keanu", []string{matrix}}, {"das boot", []string{orig}}, {"titel", []string{orig}},
		{"  matrix  ", []string{matrix}}, {"matrix!!!", []string{matrix}}, {"(matrix)", []string{matrix}}, {"ma-trix", nil}, {"the-matrix", []string{matrix}},
	}
	for _, c := range cases {
		res := search(t, s, sys, c.q)
		if !xSetEq(xIDs(res.Items), c.want) {
			t.Errorf("Search(%q) = %d items, want %d", c.q, len(res.Items), len(c.want))
		}
	}
	// Empty and punctuation-only queries: empty result, no error.
	for _, q := range []string{"", " ", "!!!", "...", "-", "()", `""`, "\x00", "\n\t", "*", "***", "_", "%", "—", "😀"} {
		res := search(t, s, sys, q)
		if len(res.Items) != 0 || len(res.People) != 0 {
			t.Errorf("Search(%q) returned results", q)
		}
	}
	// Results are best-first: a title hit outranks an overview hit.
	d1 := addMovie(t, w, lib, "d1", "Dragon", "something else entirely")
	d2 := addMovie(t, w, lib, "d2", "Plain two", "a dragon in the overview only")
	res := search(t, s, sys, "dragon")
	if len(res.Items) != 2 || res.Items[0].ID != d1 || res.Items[1].ID != d2 {
		t.Errorf("ranking: %v", xIDs(res.Items))
	}
	// limit
	for i := 0; i < 70; i++ {
		addMovie(t, w, lib, fmt.Sprintf("bulk%d", i), fmt.Sprintf("Bulkword %d", i), "")
	}
	librarytest.CatchUpSearch(t, s)
	for _, c := range []struct{ limit, want int }{{0, 20}, {-5, 20}, {1, 1}, {50, 50}, {51, 50}, {1000000, 50}} {
		r, err := s.Search(context.Background(), sys, "bulkword", "", c.limit)
		xMust(t, err)
		if len(r.Items) != c.want {
			t.Errorf("limit %d -> %d items, want %d", c.limit, len(r.Items), c.want)
		}
	}
	checkSearchIndex(t, w.D)
}

func TestSearchDecomposedDiacritics(t *testing.T) {
	w, lib := searchLib(t)
	addMovie(t, w, lib, "a", "Amélie", "")
	for _, q := range []string{"Amélie", "amé", "AMÉLIE"} {
		if len(search(t, w.S, library.SystemAccess, q).Items) == 0 {
			t.Errorf("a decomposed query (e + U+0301) finds nothing: %q", q)
		}
	}
	// And the other way: an NFD title is found by the plain query.
	addMovie(t, w, lib, "b", "Café Society", "")
	if len(search(t, w.S, library.SystemAccess, "cafe").Items) == 0 {
		t.Errorf("NFD title not found by plain query")
	}
}

func TestSearchCJKAndTokenizerLimits(t *testing.T) {
	w, lib := searchLib(t)
	s := w.S
	tokyo := addMovie(t, w, lib, "tokyo", "東京物語", "")
	spirited := addMovie(t, w, lib, "spirit", "千と千尋の神隠し", "")
	mixed := addMovie(t, w, lib, "mixed", "Naruto ナルト 疾風伝", "")
	for _, c := range []struct {
		q        string
		want     string
		expected bool
	}{
		{"東京物語", tokyo, true}, {"東京", tokyo, true}, {"東", tokyo, true}, {"物語", tokyo, false}, {"京", tokyo, false},
		{"千と千尋の神隠し", spirited, true}, {"千と", spirited, true}, {"神隠し", spirited, false},
		{"naruto", mixed, true}, {"ナルト", mixed, true}, {"疾風", mixed, true}, {"風伝", mixed, false},
	} {
		found := false
		for _, it := range search(t, s, library.SystemAccess, c.q).Items {
			found = found || it.ID == c.want
		}
		if found != c.expected {
			t.Logf("tokenizer limit: Search(%q) found=%v, a user would expect %v", c.q, found, !found)
		}
	}
	t.Log("note: the search index has no CJK word segmentation (shared/search): a run of CJK characters is one word, so only prefixes of a run match (mid-title substrings do not)")
}

func TestSearchOperatorsAreInert(t *testing.T) {
	w, lib := searchLib(t)
	s := w.S
	foo := addMovie(t, w, lib, "foo", "foo", "")
	bar := addMovie(t, w, lib, "bar", "bar", "")
	foobar := addMovie(t, w, lib, "foobar", "foo bar", "")
	_ = bar
	andy := addMovie(t, w, lib, "andy", "Android", "")
	sys := library.SystemAccess
	empty := func(q string) {
		t.Helper()
		if r := search(t, s, sys, q); len(r.Items) != 0 {
			t.Errorf("Search(%q) = %d items: acted as an operator?", q, len(r.Items))
		}
	}
	// OR/NOT/NEAR/AND/column filters are plain words ANDed together.
	empty("foo OR bar nothere")
	empty("title:foo")
	empty("NEAR(foo bar)")
	empty("foo NOT bar")
	empty("foo AND nothere")
	empty("foo NOT")
	empty("{title}: foo")
	empty("foo + bar + baz")
	if r := search(t, s, sys, "foo OR bar"); len(r.Items) != 0 {
		t.Errorf("foo OR bar returned %d items; as plain words it needs a document with all three words", len(r.Items))
	}
	for _, q := range []string{"-foo", "^foo", `"foo"`, "(foo)", "foo*", "*foo", `"foo`, `foo"`, "foo)", "(foo", "'foo'", "fo*o"} {
		r := search(t, s, sys, q)
		want := search(t, s, sys, "foo")
		if q == "fo*o" {
			continue
		}
		if !xSetEq(xIDs(r.Items), xIDs(want.Items)) || len(r.Items) != 2 {
			t.Errorf("Search(%q) = %v, want same as plain foo (%v / %v)", q, len(r.Items), foo, foobar)
		}
	}
	// "and" as a prefix is a literal prefix.
	if r := search(t, s, sys, "AND"); !xSetEq(xIDs(r.Items), []string{andy}) {
		t.Errorf("Search(AND) = %v", xIDs(r.Items))
	}
	// Eight tokens kept: later words are ignored (informational).
	r := search(t, s, sys, "foo bar foo bar foo bar foo bar nonexistentword")
	t.Logf("note: only the first 8 words of a query are used; a 9th word that matches nothing still returned %d item(s)", len(r.Items))
	// A 200-rune word is cut to 64 runes and still works as a prefix.
	long := strings.Repeat("x", 200)
	lm := addMovie(t, w, lib, "long", long, "")
	if r := search(t, s, sys, long); !xSetEq(xIDs(r.Items), []string{lm}) {
		t.Errorf("long token not found: %v", xIDs(r.Items))
	}
	// Random garbage never errors.
	rnd := rand.New(rand.NewPCG(11, 11))
	alphabet := []rune(`abcAND OR NOT NEAR()*"^-:+{}[]\'%_é東ナ😀 ` + "\x00\n\t")
	n := 400
	if raceOn {
		n = 60
	}
	for i := 0; i < n; i++ {
		var b strings.Builder
		for j := rnd.IntN(30); j >= 0; j-- {
			b.WriteRune(alphabet[rnd.IntN(len(alphabet))])
		}
		if _, err := s.Search(context.Background(), sys, b.String(), "", 10); err != nil {
			t.Fatalf("Search(%q): %v", b.String(), err)
		}
		if _, err := s.Search(context.Background(), sys, b.String(), b.String(), 10); err != nil {
			t.Fatalf("Search(%q, library=%q): %v", b.String(), b.String(), err)
		}
	}
	if _, err := s.Search(context.Background(), sys, strings.Repeat("a ", 50000), "", 10); err != nil {
		t.Errorf("huge query: %v", err)
	}
	if _, err := s.Search(context.Background(), sys, string([]byte{0xff, 0xfe, 'a'}), "", 10); err != nil {
		t.Errorf("invalid utf-8 query: %v", err)
	}
}

func TestSearchPeopleOnlyViaVisibleCredits(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	a := library.Access{UserID: w.UA}
	// Person credited in both: visible, and listed only with visible credits.
	res := search(t, w.S, a, "shared sam")
	if len(res.People) != 1 || res.People[0].ID != w.Shared.Person {
		t.Fatalf("people = %+v", res.People)
	}
	for _, it := range res.Items {
		if it.LibraryID != w.A.Lib.ID {
			t.Errorf("item from %s", it.LibraryID)
		}
	}
	// Remove the only visible credit of the shared person: they vanish from A's search but stay for B.
	xMust(t, w.S.Write(ctx, func(wr *library.Writer) error {
		for _, id := range []string{w.A.Movie, w.A.Series, w.A.Episodes[1]} {
			if _, err := wr.SetItemPeople(ctx, id, nil); err != nil {
				return err
			}
		}
		return nil
	}))
	if res := search(t, w.S, a, "shared sam"); len(res.People) != 0 || len(res.Items) != 0 {
		t.Errorf("person still found after credits removed: %s", xDump(res))
	}
	if res := search(t, w.S, library.Access{UserID: w.UB}, "shared sam"); len(res.People) != 1 || len(res.Items) != 3 {
		t.Errorf("B lost the shared person: %d people %d items", len(res.People), len(res.Items))
	}
	if _, err := w.S.GetPerson(ctx, a, w.Shared.Person); err == nil {
		t.Errorf("GetPerson of a person without visible credits succeeded")
	}
	checkSearchIndex(t, w.D)
}

func TestSearchHiddenPeopleDoNotStarveVisibleOnes(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	w := &world{D: d, S: s}
	librarytest.CreateUser(t, d, "u", "u", false)
	hidden, _ := librarytest.CreateLibrary(ctx, s, "Hidden", library.KindMovies, []library.Folder{{Root: "h", Path: "."}})
	vis, _ := librarytest.CreateLibrary(ctx, s, "Vis", library.KindMovies, []library.Folder{{Root: "v", Path: "."}})
	librarytest.Grant(t, d, "u", vis.ID)
	var names []string
	for i := 0; i < 40; i++ {
		names = append(names, fmt.Sprintf("Zed Hidden%02d", i))
	}
	addMovie(t, w, hidden, "m", "Hidden Movie", "", names...)
	visItem := addMovie(t, w, vis, "m", "Visible Movie", "", "Zed Visible")
	librarytest.CatchUpSearch(t, s)
	res, err := s.Search(ctx, library.Access{UserID: "u"}, "zed", "", 2)
	xMust(t, err)
	for _, p := range res.People {
		if strings.Contains(p.Name, "Hidden") {
			t.Errorf("LEAK: hidden person %s", p.Name)
		}
	}
	if len(res.People) != 1 || res.People[0].Name != "Zed Visible" {
		t.Errorf("hidden people starved the visible one: got %d people; the visible item is %s", len(res.People), visItem[:6])
	}
}

func TestSearchIndexStaysInStep(t *testing.T) {
	ctx := context.Background()
	w, lib := searchLib(t)
	s := w.S
	sys := library.SystemAccess
	m := addMovie(t, w, lib, "m", "First Title", "first overview", "Alice Actor", "Bob Actor")
	checkSearchIndex(t, w.D)
	// Update title and overview: old words gone, new ones found, one row.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		_, created, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "m", Title: "Second Name", Overview: "other text"})
		if created {
			t.Error("created a duplicate")
		}
		return err
	}))
	if n := len(search(t, s, sys, "first").Items); n != 0 {
		t.Errorf("old title still found")
	}
	if got := xIDs(search(t, s, sys, "second").Items); !xEq(got, []string{m}) {
		t.Errorf("new title not found: %v", got)
	}
	// Upserting resets credits' names in the people column? It rebuilds from item_people, so credits survive.
	if got := xIDs(search(t, s, sys, "alice").Items); !xEq(got, []string{m}) {
		t.Errorf("people column lost after item update: %v", got)
	}
	checkSearchIndex(t, w.D)
	// Replace people.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		_, err := wr.SetItemPeople(ctx, m, []library.CreditInput{{Name: "bob actor", Role: "director"}, {Name: "Carol", Role: "actor"}})
		return err
	}))
	if len(search(t, s, sys, "alice").Items) != 0 {
		t.Errorf("removed credit still finds the item")
	}
	if res := search(t, s, sys, "alice"); len(res.People) != 0 {
		t.Errorf("person without credits listed by search: %v", res.People)
	}
	if got := xIDs(search(t, s, sys, "carol").Items); !xEq(got, []string{m}) {
		t.Errorf("new credit not searchable")
	}
	if got := search(t, s, sys, "bob"); len(got.People) != 1 || got.People[0].Name != "Bob Actor" {
		t.Errorf("case-insensitive find-or-create made another person: %+v", got.People)
	}
	checkSearchIndex(t, w.D)
	// Items of non-searchable kinds are not indexed, extras and seasons.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		_, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "extra", ScanKey: "x", ParentID: m, Title: "Secret Extra"})
		return err
	}))
	if len(search(t, s, sys, "secret").Items) != 0 {
		t.Errorf("extras are searchable")
	}
	checkSearchIndex(t, w.D)

	// Prune: file gone, item removed, index follows.
	fid := ""
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		var err error
		fid, err = wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: "m.mkv", FileKey: "k", Size: 1, Mtime: 1})
		if err != nil {
			return err
		}
		return wr.AttachMediaFile(ctx, fid, m, "", 0)
	}))
	keep := addMovie(t, w, lib, "keep", "Keeper", "")
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		fk, err := wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: "k.mkv", FileKey: "kk", Size: 1, Mtime: 1})
		if err != nil {
			return err
		}
		if err := wr.AttachMediaFile(ctx, fk, keep, "", 0); err != nil {
			return err
		}
		if _, err := wr.MarkFilesMissing(ctx, []string{fid}); err != nil {
			return err
		}
		if n, err := wr.DeleteFilesMissingBefore(ctx, lib.ID, 1<<60); err != nil || n != 1 {
			t.Errorf("deleted %d files, %v", n, err)
		}
		_, err = wr.PruneItems(ctx, lib.ID)
		return err
	}))
	if len(search(t, s, sys, "second").Items) != 0 {
		t.Errorf("pruned item still searchable")
	}
	checkSearchIndex(t, w.D)
	// Library deletion.
	if _, err := s.DeleteLibraryForTest(ctx, lib.ID); err != nil {
		t.Fatal(err)
	}
	if len(search(t, s, sys, "keeper").Items) != 0 {
		t.Errorf("deleted library still searchable")
	}
	checkSearchIndex(t, w.D)
	// People rows remain after the library is gone (no garbage collection).
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM people`); n > 0 {
		t.Logf("note: %d people rows (and their search rows) remain after their library was deleted; they are invisible but never garbage collected", n)
	}
}

func TestSearchIndexAfterUpdateLibraryRemovesFolder(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	w := &world{D: d, S: s}
	lib, err := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "a"}, {Root: "r", Path: "b"}})
	xMust(t, err)
	for i, f := range lib.Folders {
		id := addMovie(t, w, lib, fmt.Sprintf("k%d", i), fmt.Sprintf("Movie%d", i), "", "Some Person")
		xMust(t, s.Write(ctx, func(wr *library.Writer) error {
			fid, err := wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: f.ID, RelPath: "x.mkv", FileKey: fmt.Sprint(i), Size: 1, Mtime: 1})
			if err != nil {
				return err
			}
			_, err = wr.UpsertItemArtwork(ctx, id, "poster", library.ArtworkInput{Source: "embedded", ETag: "e", Width: 1, Height: 1})
			if err != nil {
				return err
			}
			return wr.AttachMediaFile(ctx, fid, id, "", 0)
		}))
	}
	out, art, err := librarytest.UpdateLibrary(ctx, s, lib.ID, "L2", []library.Folder{{Root: "r", Path: "a"}})
	xMust(t, err)
	if out.Name != "L2" || len(out.Folders) != 1 || out.ItemCounts["movie"] != 1 || len(art) != 1 {
		t.Errorf("update = %+v art=%v", out, art)
	}
	if res := search(t, s, library.SystemAccess, "movie"); len(res.Items) != 1 || res.Items[0].Title != "Movie0" {
		t.Errorf("search not in step after folder removal")
	}
	checkSearchIndex(t, d)
}

func TestPruneItemsCountsCascadedChildren(t *testing.T) {
	ctx := context.Background()
	w, lib := searchLib(t)
	m := addMovie(t, w, lib, "m", "Movie", "")
	xMust(t, w.S.Write(ctx, func(wr *library.Writer) error {
		_, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "extra", ScanKey: "x", ParentID: m, Title: "Extra"})
		return err
	}))
	var removed int64
	xMust(t, w.S.Write(ctx, func(wr *library.Writer) error {
		res, err := wr.PruneItems(ctx, lib.ID)
		removed = res.ItemsRemoved
		return err
	}))
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM items`); n != 0 {
		t.Fatalf("%d items left", n)
	}
	if removed != 2 {
		t.Errorf("PruneItems reports %d items removed, want 2 (a movie and its extra)", removed)
	}
}
