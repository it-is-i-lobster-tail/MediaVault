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
	// Libraries come through core/access, the only writer of the table,
	// acting as an admin.
	admin := db.NewID()
	err = db.Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO users (id, display_name, is_admin, created_at, updated_at) VALUES (?, 'admin', 1, 1, 1)`, admin)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	a := access.New(d, noKeys{}, nil)
	create := func(name, kind string) string {
		lib, err := a.CreateLibrary(ctx, access.Actor{UserID: admin, IsAdmin: true}, access.LibraryInput{Name: name, Kind: kind})
		if err != nil {
			t.Fatal(err)
		}
		return lib.ID
	}
	films, songs := create("Films", "movies"), create("Songs", "music")
	lp := libraryPlacements{a}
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

// noKeys is a library key hook that makes no keys.
type noKeys struct{}

func (noKeys) Ensure(context.Context, *sql.Tx, string) error { return nil }
func (noKeys) PutObject(context.Context, string) error       { return nil }
