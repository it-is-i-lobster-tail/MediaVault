package main

import (
	"context"
	"database/sql"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// TestLibraryPlacements: a placement names an existing library of its own
// service; collections and items are not placeable yet.
func TestLibraryPlacements(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	const films, songs = "00000000-0000-4000-8000-0000000000a1", "00000000-0000-4000-8000-0000000000a2"
	err = db.Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES (?, 'Films', 'movies', 1, 1), (?, 'Songs', 'music', 1, 1)`, films, songs)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	lp := libraryPlacements{access.New(d, nil, nil)}
	for _, c := range []struct {
		p  edge.Placement
		ok bool
	}{
		{edge.Placement{Service: edge.Video, Scope: edge.ScopeLibrary, RefID: films}, true},
		{edge.Placement{Service: edge.Music, Scope: edge.ScopeLibrary, RefID: songs}, true},
		{edge.Placement{Service: edge.Music, Scope: edge.ScopeLibrary, RefID: films}, false},
		{edge.Placement{Service: edge.Video, Scope: edge.ScopeLibrary, RefID: "00000000-0000-4000-8000-0000000000ff"}, false},
		{edge.Placement{Service: edge.Video, Scope: edge.ScopeItem, RefID: films}, false},
	} {
		msg, err := lp.CheckPlacement(ctx, c.p)
		if err != nil || (msg == "") != c.ok {
			t.Errorf("%+v: %q %v", c.p, msg, err)
		}
	}
}
