package edgetest

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestEnforceSpellingsAndForgedMarks: on the real binaries and front doors,
// no spelling or method of an admin, setup or link path gets through the
// edge machine even with every service on and an admin's token; the same
// request direct is unchanged; a via mark a client sends is either stripped
// (main bind) or replaced (edge machine) and changes nothing; a refusal
// reads the same for an id that exists and one that does not.
func TestEnforceSpellingsAndForgedMarks(t *testing.T) {
	h := New(t)
	h.Enrol()
	tok := h.Admin.Token
	h.SetPolicy(func(p map[string]any) {
		on := map[string]any{"mode": "serve"}
		p["services"] = map[string]any{
			"video": map[string]any{"mode": "serve", "search": "edge"}, "music": on, "audiobooks": on, "podcasts": on,
			"web": map[string]any{"mode": "pass"},
		}
	})
	edgeC, direct := h.ThroughEdge(), h.Direct()
	id := h.EdgeID

	adminPaths := []string{
		"/core/v1/admin/edges", "//core/v1/admin/edges", "/core/v1/admin//edges", "/core/v1/./admin/edges",
		"/core/v1/x/../admin/edges", "/CORE/V1/ADMIN/EDGES", "/Core/v1/Admin/edges", "/core/v1/admin/edges/",
		"/core/v1/admin%2Fedges", "/core/v1/%61dmin/edges", "/core/v1/admin/edges/" + id,
		"/core/v1/admin/edges/" + id + "/policy", "/api/v1/%2e%2e/%2e%2e/core/v1/admin/edges",
		"/api/v1/admin/users", "/api/v1/admin/status", "/api/v1/Admin/users", "/v1/admin/status", "/v1/./admin/status",
		"/admin", "/admin/", "/core/v1/setup/claim", "/edge/v1/policy", "/EDGE/v1/policy", "/edge/v1/enrol",
	}
	methods := []string{"GET", "HEAD", "OPTIONS", "POST", "PUT", "PATCH", "DELETE", "TRACE", "FOO"}
	for _, p := range adminPaths {
		for _, m := range methods {
			r := edgeC.Call(m, p, tok, nil)
			if r.Status/100 == 2 || r.Status == 301 || r.Status == 307 || r.Status == 308 {
				t.Errorf("%s %s through the edge: %d %s", m, p, r.Status, r.Body)
			}
		}
	}
	// Spelled plainly the refusal is the uniform one.
	r := edgeC.Call("GET", "/core/v1/admin/edges", tok, nil)
	if r.Status != 404 || !strings.Contains(string(r.Body), `"service_unavailable_here"`) {
		t.Errorf("admin through the edge: %d %s", r.Status, r.Body)
	}
	direct.Call("GET", "/core/v1/admin/edges", tok, nil).Want(t, 200, nil)

	// Search at the edge is not served by the core, whatever the spelling.
	for _, p := range []string{"/api/v1/search?q=a", "//api/v1/search?q=a", "/api/v1/x/../search?q=a", "/api/v1/%73earch?q=a",
		"/api/v1/search/?q=a", "/api/v1/search?q=a&sc%6Fpe=video", "/s/v1/video/search?q=a"} {
		if r := edgeC.Call("GET", p, tok, nil); r.Status/100 == 2 {
			t.Errorf("search at the edge, %s: %d %s", p, r.Status, r.Body)
		}
	}

	// A mark the client sends changes nothing: direct, it is stripped by
	// the main bind (the request is a direct one and works); through the
	// edge, it is replaced (extra marks, other values).
	direct.Call("GET", "/core/v1/admin/edges", tok, nil, "X-MediaVault-Via", "edge").Want(t, 200, nil)
	direct.Call("GET", "/core/v1/admin/edges", tok, nil, "X-MediaVault-Via", "edge", "X-MediaVault-Via", "edge").Want(t, 200, nil)
	for _, hv := range [][]string{{"X-MediaVault-Via", "x"}, {"X-MediaVault-Via", "edge", "X-MediaVault-Via", "edge"}, {"x-mediavault-via", ""},
		{"X-MediaVault-Via", "direct"}} {
		if r := edgeC.Call("GET", "/core/v1/admin/edges", tok, nil, hv...); r.Status != 404 {
			t.Errorf("admin through the edge with the client's own mark %v: %d %s", hv, r.Status, r.Body)
		}
	}

	// Nothing tells existing content from missing: the same refusal, but
	// for the request id.
	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"web": map[string]any{"mode": "pass"}}
	})
	body := func(r Resp) string {
		var m map[string]any
		_ = json.Unmarshal(r.Body, &m)
		delete(m, "request_id")
		b, _ := json.Marshal(m)
		return string(b)
	}
	for _, pair := range [][2]string{
		{"/core/v1/admin/edges/" + id, "/core/v1/admin/edges/00000000-0000-4000-8000-000000000000"},
		{"/api/v1/libraries", "/api/v1/libraries/00000000-0000-4000-8000-000000000000"},
		{"/api/v1/items/00000000-0000-4000-8000-000000000001", "/api/v1/items/00000000-0000-4000-8000-000000000002"},
	} {
		a, b := edgeC.Call("GET", pair[0], tok, nil), edgeC.Call("GET", pair[1], tok, nil)
		if a.Status != b.Status || body(a) != body(b) {
			t.Errorf("%s vs %s: %d %s / %d %s", pair[0], pair[1], a.Status, a.Body, b.Status, b.Body)
		}
	}
}
