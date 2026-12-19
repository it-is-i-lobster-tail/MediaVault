package edgecore

import (
	"bytes"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/blobs"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// TestInventoryObjectNeverOutsideTheInventory: the route serves an object
// to the edge whose inventory lists it, and every
// refusal is the same bytes, whatever the reason (unknown, malformed,
// retired, a native library, a library of
// another service, a Range or conditional header on top, an id in other
// letter case). A Range on a refused id does not turn the 404 into a 416.
func TestInventoryObjectNeverOutsideTheInventory(t *testing.T) {
	e := newObjEnv(t)
	lib := e.library("movies", "vault")
	native := e.library("movies", "native")
	music := e.library("music", "vault")
	mine, _ := e.stored(lib, blobs.Original, blobs.Committed, 100)
	retired, _ := e.stored(lib, blobs.Original, blobs.Retired, 100)
	nat, _ := e.stored(native, blobs.Original, blobs.Committed, 100)
	song, _ := e.stored(music, blobs.Original, blobs.Committed, 100)

	pol := edge.Default()
	pol.Services.Video = serve("")
	pol.Placements = []edge.Placement{place(edge.Video, lib, edge.TierHot, edge.ObjectsOriginals)}
	e.setPolicy(func(p *edge.Policy) { *p = pol })

	body404 := func(id string, hdr ...string) string {
		t.Helper()
		return e.problem(e.get(id, hdr...), 404, "not_found")
	}
	uniform := body404(db.NewID())
	if a := e.get(mine); a.status != 200 || len(a.body) != 100 {
		t.Fatalf("the placed object: %d", a.status)
	}
	for _, id := range []string{retired, nat, song} {
		if got := body404(id); got != uniform {
			t.Fatalf("edge B, %s: %s", id, got)
		}
		if got := body404(id, "Range", "bytes=500-"); got != uniform {
			t.Fatalf("a Range on a refused id: %s", got)
		}
		if got := body404(id, "If-None-Match", `"x"`, "If-Range", "x"); got != uniform {
			t.Fatalf("a conditional on a refused id: %s", got)
		}
	}
	if got := body404(strings.ToUpper(mine)); got != uniform {
		t.Fatalf("the id in upper case: %s", got)
	}
	for _, id := range []string{"%2e%2e", mine + "/x", mine + "%00", "%2e%2e%2f" + mine, strings.Repeat("a", 5000)} {
		a := e.get(id)
		if a.status == 200 || bytes.Contains(a.body, []byte(mine)) {
			t.Fatalf("id %q: %d", id, a.status)
		}
	}
	// The body of the 404 names no library, kind or path.
	for _, s := range []string{lib, "Secret Library Name", "movies", "music"} {
		if strings.Contains(uniform, s) {
			t.Fatalf("the 404 names %q: %s", s, uniform)
		}
	}
	// A withdrawn placement is a 404 at once, with the object in the
	// store still.
	e.setPolicy(func(p *edge.Policy) { p.Placements = []edge.Placement{} })
	if got := body404(mine); got != uniform {
		t.Fatalf("withdrawn: %s", got)
	}
}
