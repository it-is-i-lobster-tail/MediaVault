package edgetest

import (
	"encoding/json"
	"testing"
)

// TestServiceOffThroughTheEdge: on the real binaries, a service the admin
// switched off at the edge is refused through the edge machine and works
// directly; switched on, it passes; admin routes never pass; /server
// through the edge lists only what the policy offers.
func TestServiceOffThroughTheEdge(t *testing.T) {
	h := New(t)
	h.Enrol()
	tok := h.Admin.Token
	refused := func(path string) {
		t.Helper()
		r := h.ThroughEdge().Call("GET", path, tok, nil)
		var p struct {
			Code string `json:"code"`
		}
		if r.Status != 404 || json.Unmarshal(r.Body, &p) != nil || p.Code != "service_unavailable_here" {
			t.Fatalf("%s through the edge: %d %s", path, r.Status, r.Body)
		}
	}
	services := func(c *Client) []string {
		t.Helper()
		var info struct {
			Services []string `json:"services"`
		}
		c.Call("GET", "/core/v1/server", "", nil).Want(t, 200, &info)
		return info.Services
	}

	// A new edge has every service off: nothing passes, not even sign-in.
	refused("/core/v1/me")
	refused("/api/v1/libraries")
	h.Direct().Call("GET", "/api/v1/libraries", tok, nil).Want(t, 200, nil)

	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"video": map[string]any{"mode": "pass"}}
	})
	h.ThroughEdge().Call("GET", "/api/v1/libraries", tok, nil).Want(t, 200, nil)
	if s := services(h.ThroughEdge()); len(s) != 1 || s[0] != "video" {
		t.Fatalf("through the edge, video on: %v", s)
	}
	refused("/core/v1/admin/edges")
	refused("/api/v1/admin/users")
	h.Direct().Call("GET", "/core/v1/admin/edges", tok, nil).Want(t, 200, nil)

	h.SetPolicy(func(p map[string]any) {
		p["services"] = map[string]any{"web": map[string]any{"mode": "pass"}}
	})
	refused("/api/v1/libraries")
	h.ThroughEdge().Call("GET", "/core/v1/me", tok, nil).Want(t, 200, nil)
	h.Direct().Call("GET", "/api/v1/libraries", tok, nil).Want(t, 200, nil)
	if s := services(h.ThroughEdge()); len(s) != 0 {
		t.Fatalf("through the edge, video off: %v", s)
	}
	if s := services(h.Direct()); len(s) != 1 || s[0] != "video" {
		t.Fatalf("direct: %v", s)
	}
}
