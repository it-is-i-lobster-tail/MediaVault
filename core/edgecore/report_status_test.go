package edgecore

import (
	"context"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
)

// TestReportIndexAndPlacementBytes: an index's state and built_at and a
// placement's byte counts reach the admin's status; an index without a
// known state, or a negative count, is refused and not stored.
func TestReportIndexAndPlacementBytes(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ed, code := e.createEdge()
	r := e.enrol(code)
	send := func(pl, ix map[string]any) answer {
		rep := validReport()
		rep["placements"] = []any{pl}
		rep["indexes"] = []any{ix}
		return e.do("POST", "/edge/v1/report", r.Credential, rep)
	}
	pl := map[string]any{"id": edgeB, "desired": 3, "held": 2, "failed": 1, "desired_bytes": 3000, "held_bytes": 2000}
	ix := map[string]any{"index": "video", "state": "ready", "built_at": 777, "documents": 3, "applied_seq": 5, "lag": 0, "queries": 1}
	if a := send(pl, ix); a.status != 200 {
		t.Fatalf("report: %d %s", a.status, a.body)
	}
	got, err := e.svc.GetEdge(ctx, coregen.GetEdgeRequestObject{EdgeID: ed.ID})
	if err != nil {
		t.Fatal(err)
	}
	st := coregen.Edge(got.(coregen.GetEdge200JSONResponse)).Status
	if st == nil || len(st.Placements) != 1 || st.Placements[0].DesiredBytes != 3000 || st.Placements[0].HeldBytes != 2000 ||
		len(st.Indexes) != 1 || st.Indexes[0].State != coregen.EdgeIndexStateReady || st.Indexes[0].BuiltAt == nil || *st.Indexes[0].BuiltAt != 777 {
		t.Fatalf("status: %+v", st)
	}

	ix["state"], ix["built_at"] = "building", nil
	if a := send(pl, ix); a.status != 200 {
		t.Fatalf("a building index with no built_at: %d %s", a.status, a.body)
	}
	for _, bad := range []func(){
		func() { ix["state"] = "nonsense" },
		func() { delete(ix, "state") },
		func() { ix["state"], ix["built_at"] = "ready", -1 },
		func() { ix["built_at"] = nil; pl["held_bytes"] = -1 },
	} {
		bad()
		e.problem(send(pl, ix), 400, "invalid_request")
	}
}
