package library_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"log/slog"
	"reflect"
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// TestSearchRestartRebuildsSameResults: an index built from scratch (as at
// start-up) answers every query exactly as the one kept current by
// changes did.
func TestSearchRestartRebuildsSameResults(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	// Changes after the first build: a rename, a credit change and a prune.
	xMust(t, w.S.Write(ctx, func(wr *library.Writer) error {
		if _, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: w.A.Lib.ID, Kind: "channel", ScanKey: "renamed-later", Title: "Late Channel Aardvark"}); err != nil {
			return err
		}
		_, err := wr.SetItemPeople(ctx, w.A.Movie, []library.CreditInput{{Name: "Newcomer Nadia", Role: "actor"}})
		return err
	}))
	queries := []string{"common", "aardvark", "bonobo", "shared sam", "nadia", "late", "episode", "comon", "seri", "e"}
	snapshot := func() map[string]library.SearchResult {
		t.Helper()
		librarytest.CatchUpSearch(t, w.S)
		out := map[string]library.SearchResult{}
		for _, p := range w.principals() {
			for _, lid := range []string{"", w.A.Lib.ID, w.B.Lib.ID} {
				for _, q := range queries {
					res, err := w.S.Search(ctx, p.Acc, q, lid, 50)
					xMust(t, err)
					out[fmt.Sprintf("%s|%s|%s", p.Name, lid, q)] = res
				}
			}
		}
		return out
	}
	before := snapshot()
	if res := before["SystemAccess||nadia"]; len(res.People) != 1 || len(res.Items) != 1 {
		t.Fatalf("the credit change did not reach search: %s", xDump(res))
	}

	xMust(t, w.S.SearchIndex().Close())
	if _, err := w.S.Search(ctx, access.System, "common", "", 10); !errors.Is(err, library.ErrSearchPreparing) {
		t.Errorf("search with no index running = %v, want ErrSearchPreparing", err)
	}
	librarytest.StartSearch(t, w.S)
	after := snapshot()
	for k, v := range before {
		if !reflect.DeepEqual(v, after[k]) {
			t.Errorf("%s: after the rebuild %s, before %s", k, xDump(after[k]), xDump(v))
		}
	}
	checkSearchIndex(t, w.D)
}

// TestSearchPreparingUntilBuilt: a store whose index has not finished its
// first build answers ErrSearchPreparing, never an empty result.
func TestSearchPreparingUntilBuilt(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	xMust(t, s.SearchIndex().Close())
	if _, err := s.Search(ctx, access.System, "x", "", 10); !errors.Is(err, library.ErrSearchPreparing) {
		t.Fatalf("closed index: %v", err)
	}
	x, err := s.StartSearch(feed.Options{Logger: slog.New(slog.DiscardHandler)})
	xMust(t, err)
	t.Cleanup(func() { _ = x.Close() })
	if _, err := s.StartSearch(feed.Options{}); err == nil {
		t.Error("a second index started on the same store")
	}
	// Either still building (preparing) or built (an answer); never an error
	// of another kind.
	if _, err := s.Search(ctx, access.System, "x", "", 10); err != nil && !errors.Is(err, library.ErrSearchPreparing) {
		t.Errorf("search while building: %v", err)
	}
	xMust(t, x.CatchUp(ctx))
	if _, err := s.Search(ctx, access.System, "x", "", 10); err != nil {
		t.Errorf("search once built: %v", err)
	}
}

// TestSearchTypoAndPrefix pins what the engine matches through Search.
func TestSearchTypoAndPrefix(t *testing.T) {
	w, lib := searchLib(t)
	sys := access.System
	godfather := addMovie(t, w, lib, "gf", "The Godfather", "A family saga.", "Marlon Brando")
	heat := addMovie(t, w, lib, "heat", "Heat", "", "Robert De Niro")
	ron := addMovie(t, w, lib, "ronin", "Ronin", "", "Robert De Niro")
	for _, c := range []struct {
		q    string
		want []string
	}{
		{"godfather", []string{godfather}},
		{"godfahter", []string{godfather}}, // swap
		{"godfathr", []string{godfather}},  // deletion
		{"goodfather", []string{godfather}},
		{"godf", []string{godfather}}, // prefix, last word
		{"godf the", nil},             // a word before the last must be whole
		{"the godf", []string{godfather}},
		{"godf saga", nil},              // only the last word is a prefix
		{"brandp", []string{godfather}}, // a typo in a credited name
		{"heat", []string{heat}},
		{"haet", nil}, // four letters: no typo
		{"robert", []string{heat, ron}},
		{"niro ronin", []string{ron}},
		{"faimly", []string{godfather}}, // the overview counts too
	} {
		res := search(t, w.S, sys, c.q)
		if !xSetEq(xIDs(res.Items), c.want) {
			t.Errorf("Search(%q) = %v, want %v", c.q, xIDs(res.Items), c.want)
		}
	}
	// A title match outranks a match in the credits only.
	brando := addMovie(t, w, lib, "brando", "Brando", "")
	res := search(t, w.S, sys, "brando")
	if got := xIDs(res.Items); len(got) != 2 || got[0] != brando || got[1] != godfather {
		t.Errorf("ranking of brando = %v, want title first", got)
	}
	// Equal scores: the item added last first.
	a := addMovie(t, w, lib, "twin1", "Twin", "")
	b := addMovie(t, w, lib, "twin2", "Twin", "")
	if got := xIDs(search(t, w.S, sys, "twin").Items); !slices.Equal(got, []string{b, a}) {
		t.Errorf("tie order = %v, want newest first %v", got, []string{b, a})
	}
}

// TestSearchPersonRule: a person is found only through a visible item
// that credits them (in the library filter, when given), and a person
// whose last credit goes leaves the index once collected.
func TestSearchPersonRule(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	w := &world{D: d, S: s}
	librarytest.CreateUser(t, d, "u", "u", false)
	one, err := librarytest.CreateLibrary(ctx, s, "One", library.KindMovies, []library.Folder{{Root: "o", Path: "."}})
	xMust(t, err)
	two, err := librarytest.CreateLibrary(ctx, s, "Two", library.KindMovies, []library.Folder{{Root: "t", Path: "."}})
	xMust(t, err)
	librarytest.Grant(t, d, "u", one.ID)
	u := librarytest.For(d, "u")
	addMovie(t, w, one, "m1", "First Film", "", "Petra Visible")
	m2 := addMovie(t, w, two, "m2", "Second Film", "", "Quentin Hidden", "Petra Visible")

	people := func(a access.Set, q, lib string) []string {
		t.Helper()
		librarytest.CatchUpSearch(t, s)
		res, err := s.Search(ctx, a, q, lib, 20)
		xMust(t, err)
		var names []string
		for _, p := range res.People {
			names = append(names, p.Name)
		}
		return names
	}
	if got := people(u, "petra", ""); !slices.Equal(got, []string{"Petra Visible"}) {
		t.Errorf("visible person = %v", got)
	}
	if got := people(u, "quentin", ""); len(got) != 0 {
		t.Errorf("LEAK: a person credited only in a hidden library: %v", got)
	}
	if got := people(u, "petra", two.ID); len(got) != 0 {
		t.Errorf("LEAK: the filter on a hidden library shows %v", got)
	}
	if got := people(access.System, "quentin", one.ID); len(got) != 0 {
		t.Errorf("a person credited only in Two found in One: %v", got)
	}
	if got := people(access.System, "quentin", two.ID); !slices.Equal(got, []string{"Quentin Hidden"}) {
		t.Errorf("a person in Two filtered to Two = %v", got)
	}
	// Granted access shows the person at once: the rule is read from the
	// database, the person's document never changes.
	librarytest.Grant(t, d, "u", two.ID)
	u = librarytest.For(d, "u")
	if got := people(u, "quentin", ""); !slices.Equal(got, []string{"Quentin Hidden"}) {
		t.Errorf("after the grant = %v", got)
	}
	// The last credit goes and the prune collects the person.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		if _, err := wr.SetItemPeople(ctx, m2, nil); err != nil {
			return err
		}
		_, err := wr.PruneItems(ctx, two.ID)
		return err
	}))
	if got := people(access.System, "quentin", ""); len(got) != 0 {
		t.Errorf("an uncredited person = %v", got)
	}
	checkSearchIndex(t, d) // and its document has gone
}

// TestSearchHiddenItemsDoNotStarveVisibleOnes: the index's scope rule
// keeps hidden items out before the limit applies.
func TestSearchHiddenItemsDoNotStarveVisibleOnes(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	w := &world{D: d, S: s}
	librarytest.CreateUser(t, d, "u", "u", false)
	hidden, _ := librarytest.CreateLibrary(ctx, s, "Hidden", library.KindMovies, []library.Folder{{Root: "h", Path: "."}})
	vis, _ := librarytest.CreateLibrary(ctx, s, "Vis", library.KindMovies, []library.Folder{{Root: "v", Path: "."}})
	librarytest.Grant(t, d, "u", vis.ID)
	for i := range 30 {
		addMovie(t, w, hidden, fmt.Sprint("h", i), "Zebra Hidden", "")
	}
	visible := addMovie(t, w, vis, "v", "Zebra", "")
	librarytest.CatchUpSearch(t, s)
	res, err := s.Search(ctx, librarytest.For(d, "u"), "zebra", "", 1)
	xMust(t, err)
	if !slices.Equal(xIDs(res.Items), []string{visible}) {
		t.Errorf("zebra for u = %v, want only %s", xIDs(res.Items), visible)
	}
}
