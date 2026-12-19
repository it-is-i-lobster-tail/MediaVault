package edgecore

import (
	"context"
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgedb"
)

// storedPolicy is the edge's stored policy and revision.
func storedPolicy(t *testing.T, e *linkEnv, id string) (edge.Policy, int64) {
	t.Helper()
	row, err := e.svc.q.GetEdge(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	p, err := edge.DecodePolicy([]byte(row.Policy))
	if err != nil {
		t.Fatal(err)
	}
	if p.Revision != row.PolicyRevision {
		t.Fatalf("policy revision %d, row %d", p.Revision, row.PolicyRevision)
	}
	return p, row.PolicyRevision
}

// TestEdgeSearchRebuildAndDrop: rebuild raises index_seq and drop sets
// search to core, each a new revision with an audit record that a stale
// If-Match on the next PUT then sees; neither applies to a service whose
// search is not at the edge, and a revoked or unknown edge is refused.
func TestEdgeSearchRebuildAndDrop(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ed, _ := e.createEdge()
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe, Search: edge.SearchEdge, Index: edge.IndexPlaced}
	p.Services.Music = &edge.ServicePolicy{Mode: edge.ModePass}
	if _, err := putPolicy(e, ed.ID, quoted(`"0"`), p); err != nil {
		t.Fatal(err)
	}
	rebuild := func(sv coregen.EdgeService) error {
		_, err := e.svc.RebuildEdgeSearch(ctx, coregen.RebuildEdgeSearchRequestObject{EdgeID: ed.ID, Service: sv})
		return err
	}
	drop := func(sv coregen.EdgeService) error {
		r, err := e.svc.DropEdgeSearch(ctx, coregen.DropEdgeSearchRequestObject{EdgeID: ed.ID, Service: sv})
		if err == nil {
			if _, ok := r.(coregen.DropEdgeSearch204Response); !ok {
				t.Fatalf("drop answered %T", r)
			}
		}
		return err
	}

	for want := int64(1); want <= 2; want++ {
		if err := rebuild(coregen.EdgeServiceVideo); err != nil {
			t.Fatal(err)
		}
		got, rev := storedPolicy(t, e, ed.ID)
		if got.Services.Video.IndexSeq != want || rev != want+1 || got.SearchAt(edge.Video) != edge.SearchEdge {
			t.Fatalf("after rebuild %d: index_seq %d, revision %d", want, got.Services.Video.IndexSeq, rev)
		}
	}
	// No index elsewhere: music passes with search at the core, and an
	// off service has none.
	wantProblem(t, rebuild(coregen.EdgeServiceMusic), 409, "conflict")
	wantProblem(t, rebuild(coregen.EdgeServicePodcasts), 409, "conflict")
	wantProblem(t, rebuild("web"), 400, "invalid_request")
	wantProblem(t, drop("web"), 400, "invalid_request")
	if _, rev := storedPolicy(t, e, ed.ID); rev != 3 {
		t.Fatalf("a refused rebuild changed the revision to %d", rev)
	}
	// A PUT naming the revision before the rebuilds is stale.
	_, err := putPolicy(e, ed.ID, quoted(`"1"`), p)
	wantProblem(t, err, 412, "revision_mismatch")

	if err := drop(coregen.EdgeServiceVideo); err != nil {
		t.Fatal(err)
	}
	got, rev := storedPolicy(t, e, ed.ID)
	v := got.Services.Video
	if rev != 4 || v.Search != edge.SearchCore || v.Index != "" || v.Mode != edge.ModeServe || got.SearchAt(edge.Video) != edge.SearchCore {
		t.Fatalf("after drop: %+v revision %d", v, rev)
	}
	// Nothing to drop: no new revision, no audit, still 204.
	for _, sv := range []coregen.EdgeService{coregen.EdgeServiceVideo, coregen.EdgeServiceMusic, coregen.EdgeServicePodcasts} {
		if err := drop(sv); err != nil {
			t.Fatal(err)
		}
	}
	if _, rev := storedPolicy(t, e, ed.ID); rev != 4 {
		t.Fatalf("a drop with nothing to drop changed the revision to %d", rev)
	}
	wantProblem(t, rebuild(coregen.EdgeServiceVideo), 409, "conflict")

	audit := e.audit.all()
	count := func(action string) int {
		n := 0
		for _, a := range audit {
			if a == action+" "+ed.ID {
				n++
			}
		}
		return n
	}
	if count(AuditSearchRebuild) != 2 || count(AuditSearchDrop) != 1 {
		t.Fatalf("audit: %v", audit)
	}

	// An unknown edge is 404, a revoked one 409, both for either route.
	_, err = e.svc.RebuildEdgeSearch(ctx, coregen.RebuildEdgeSearchRequestObject{EdgeID: edgeB, Service: coregen.EdgeServiceVideo})
	wantProblem(t, err, 404, "not_found")
	_, err = e.svc.DropEdgeSearch(ctx, coregen.DropEdgeSearchRequestObject{EdgeID: edgeB, Service: coregen.EdgeServiceVideo})
	wantProblem(t, err, 404, "not_found")
	p.Services.Video.Search = edge.SearchEdge
	p.Revision = 4
	if _, err := putPolicy(e, ed.ID, quoted(`"4"`), p); err != nil {
		t.Fatal(err)
	}
	if n := rows(t, e.d, func(q *edgedb.Queries) (int64, error) { return q.RevokeEdge(ctx, ed.ID) }); n != 1 {
		t.Fatal("not revoked")
	}
	wantProblem(t, rebuild(coregen.EdgeServiceVideo), 409, "conflict")
	wantProblem(t, drop(coregen.EdgeServiceVideo), 409, "conflict")
	if slices.Contains(e.audit.all()[len(audit):], AuditSearchDrop+" "+ed.ID) {
		t.Fatal("a refused drop was audited")
	}
}
