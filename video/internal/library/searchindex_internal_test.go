package library

import (
	"context"
	"database/sql"
	"log/slog"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
)

// TestSearchScopesAreTheFirstLine: the index itself returns no item of a
// library the caller cannot see, before the database check (the second
// line) is asked; people carry no scope and are left to that check.
func TestSearchScopesAreTheFirstLine(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	s := New(d, nil)
	x, err := s.StartSearch(feed.Options{Logger: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = x.Close() })
	// librarytest imports this package, so its helper is out of reach
	// here; accesstest is the one under it.
	create := func(name, root string) Library {
		t.Helper()
		l, err := accesstest.CreateLibrary(ctx, d, name, KindMovies, func(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
			return nil, s.CreateLibraryIn(ctx, tx, id, []Folder{{Root: root, Path: "."}})
		})
		if err != nil {
			t.Fatal(err)
		}
		return Library{ID: l.ID, Name: l.Name}
	}
	seen, hidden := create("Seen", "a"), create("Hidden", "b")
	if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO users (id, display_name, all_libraries, created_at, updated_at) VALUES ('u', 'u', 0, 0, 0)`); err != nil {
			return err
		}
		_, err := tx.Exec(`INSERT INTO user_library_access (user_id, library_id) VALUES ('u', ?)`, seen.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Write(ctx, func(w *Writer) error {
		for _, lib := range []Library{seen, hidden} {
			id, _, err := w.UpsertItem(ctx, ItemInput{LibraryID: lib.ID, Kind: ItemMovie, ScanKey: "k", Title: "Kestrel " + lib.Name})
			if err != nil {
				return err
			}
			if _, err := w.SetItemPeople(ctx, id, []CreditInput{{Name: "Kestrel Person " + lib.Name, Role: "actor"}}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := x.CatchUp(ctx); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		a    Access
		lib  string
		want []string // scopes of the item hits
	}{
		{"user", Access{UserID: "u"}, "", []string{seen.ID}},
		{"user, filtered to the hidden library", Access{UserID: "u"}, hidden.ID, nil},
		{"user, filtered to their library", Access{UserID: "u"}, seen.ID, []string{seen.ID}},
		{"no grants", Access{UserID: "nobody"}, "", nil},
		{"all libraries", Access{AllLibraries: true}, "", []string{hidden.ID, seen.ID}},
		{"all libraries, filtered", Access{AllLibraries: true}, hidden.ID, []string{hidden.ID}},
	} {
		sc, err := s.searchScopes(ctx, c.a, c.lib)
		if err != nil {
			t.Fatal(err)
		}
		hits := x.ix.Search(search.Query{Text: "kestrel", Kinds: searchableKinds, Scopes: sc})
		got := map[string]bool{}
		for _, h := range hits {
			got[h.Scope] = true
		}
		if len(got) != len(c.want) {
			t.Errorf("%s: item hits in scopes %v, want %v", c.name, got, c.want)
		}
		for _, w := range c.want {
			if !got[w] {
				t.Errorf("%s: no item hit in %s (got %v)", c.name, w, got)
			}
		}
		people := x.ix.Search(search.Query{Text: "kestrel", Kinds: []string{KindPerson}, Scopes: sc})
		if len(people) != 2 {
			t.Errorf("%s: %d person hits from the index, want both (the database decides)", c.name, len(people))
		}
	}
}
