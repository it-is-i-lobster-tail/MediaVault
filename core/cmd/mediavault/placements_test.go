package main

import (
	"context"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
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
	mk := func(name, kind string) string {
		l, err := accesstest.CreateLibrary(ctx, d, name, kind, nil)
		if err != nil {
			t.Fatal(err)
		}
		return l.ID
	}
	films, songs := mk("Films", "movies"), mk("Songs", "music")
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
