package edgetest

import (
	"testing"
	"time"
)

// TestPolicyReachesTheEdge: an admin's policy PUT reaches the running
// edge process over the link, and the edge's next report, sent as soon as
// it applied it, shows the revision in the admin API.
func TestPolicyReachesTheEdge(t *testing.T) {
	h := New(t)
	h.Enrol()
	rev := h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"video": map[string]any{"mode": "serve"}}
	})
	put := time.Now()
	var e struct {
		AppliedRevision *int64 `json:"applied_revision"`
		Status          *struct {
			ReportedAt int64 `json:"reported_at"`
		} `json:"status"`
	}
	for {
		h.Direct().Call("GET", "/core/v1/admin/edges/"+h.EdgeID, h.Admin.Token, nil).Want(t, 200, &e)
		if e.AppliedRevision != nil && *e.AppliedRevision == rev && e.Status != nil {
			break
		}
		if time.Since(put) > 10*time.Second {
			t.Fatalf("the edge did not report revision %d: %+v", rev, e)
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Logf("reported after %v", time.Since(put))
}
