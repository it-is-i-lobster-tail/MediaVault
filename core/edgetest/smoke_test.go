package edgetest

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestSmoke is the harness's own proof over what is built today: the
// admin creates the edge, the edge enrols from its code file over the
// post-quantum link, a restart reuses its state, and the core marks a
// request via-edge exactly when it came through the edge machine.
// Serving an object through the edge joins it with the object route
// (MV-270) and PublishFixtures.
func TestSmoke(t *testing.T) {
	h := New(t)
	fx := h.Fixtures(2)
	h.Enrol()

	edgePath := "/core/v1/admin/edges/" + h.EdgeID
	var e struct {
		State      string  `json:"state"`
		EnrolledAt *int64  `json:"enrolled_at"`
		Version    *string `json:"version"`
	}
	h.Direct().Call("GET", edgePath, h.Admin.Token, nil).Want(t, 200, &e)
	if e.State != "active" || e.EnrolledAt == nil || e.Version == nil {
		t.Fatalf("after enrolment: %+v", e)
	}
	state, err := os.ReadFile(filepath.Join(h.EdgeDir, "edge.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(state), h.EdgeID) {
		t.Fatalf("edge.json does not name edge %s", h.EdgeID)
	}

	// A new edge has every service off; the policy helper round-trips.
	rev := h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"video": map[string]any{"mode": "pass"}}
	})
	if rev != 1 {
		t.Errorf("revision after one change: %d", rev)
	}

	// The code is used up, so a restart that enrolled again would fail:
	// the edge comes back from edge.json under the same id.
	h.StopEdge()
	h.StartEdge()
	if log := h.EdgeLog(); !strings.Contains(log, "the edge is enrolled: the enrolment code is not used") || !strings.Contains(log, h.EdgeID) {
		t.Fatalf("restart did not reuse the state:\n%s", log)
	}
	h.Direct().Call("GET", edgePath, h.Admin.Token, nil).Want(t, 200, &e)
	if e.State != "active" {
		t.Fatalf("after restart: %+v", e)
	}

	// The core restarts too, and the edge's state still holds.
	h.StopCore()
	h.StartCore()

	// Through the edge machine the core's name goes to the edge bind,
	// which marks the request; direct, the main bind strips a forged mark.
	through := h.ThroughEdge().Call("GET", "/core/v1/me", h.Admin.Token, nil)
	through.Want(t, 200, nil)
	if l := h.RequestLog(through); l["via_edge"] != true {
		t.Errorf("through the edge: logged %v", l)
	}
	direct := h.Direct().Call("GET", "/core/v1/me", h.Admin.Token, nil, "X-MediaVault-Via", "edge")
	direct.Want(t, 200, nil)
	if l := h.RequestLog(direct); l["via_edge"] != false {
		t.Errorf("direct with a forged mark: logged %v", l)
	}

	// The objects name serves only the edge's own paths.
	if r := h.ThroughEdge().Call("GET", "https://"+objectsName+"/core/v1/me", h.Admin.Token, nil); r.Status != 404 {
		t.Errorf("core path on the objects name: %d", r.Status)
	}

	// Nothing of the fixtures reached the edge (nothing is served yet).
	for _, d := range []string{h.EdgeDir, h.HotDir, h.ColdDir} {
		_ = filepath.WalkDir(d, func(p string, de os.DirEntry, err error) error {
			if err != nil || de.IsDir() {
				return err
			}
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			for _, f := range fx {
				if bytes.Contains(b, f.Marker) || bytes.Contains(b, []byte(f.Title)) {
					t.Errorf("%s holds fixture %q", p, f.Title)
				}
			}
			return nil
		})
	}
}
