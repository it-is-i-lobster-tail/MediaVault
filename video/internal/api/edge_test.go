package api_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
)

var viaEdge = map[string]string{"X-MediaVault-Via": "edge"}

var patternWildcard = regexp.MustCompile(`\{[^}]+\}`)

// TestEveryRouteThroughTheEdge walks the host's route table: each route
// through the edge is refused with every service off; with every service
// on, admin routes and the link are still refused, and every other route
// belongs to a service the edge policy names.
func TestEveryRouteThroughTheEdge(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	on := func(m string) *edge.ServicePolicy { return &edge.ServicePolicy{Mode: m} }
	all := &edge.Policy{Services: edge.ServicePolicies{
		Video: on(edge.ModeServe), Music: on(edge.ModeServe), Audiobooks: on(edge.ModeServe), Podcasts: on(edge.ModeServe), Web: on(edge.ModePass),
	}}
	none := edge.Default()
	n := 0
	for pat, class := range e.srv.Routes() {
		method, p, _ := strings.Cut(pat, " ")
		p = patternWildcard.ReplaceAllString(p, "x")
		c := edge.ServiceOf(method, p, nil)
		if edge.Allows(&none, method, p, nil) {
			t.Errorf("%s passes an edge with every service off", pat)
		}
		pass := edge.Allows(all, method, p, nil)
		switch class {
		case httpapi.ClassAdmin:
			if c != edge.ClassAdmin || pass {
				t.Errorf("admin route %s: %q, passes %v", pat, c, pass)
			}
		case httpapi.ClassEdge:
			if c != edge.ClassLink || pass {
				t.Errorf("link route %s: %q, passes %v", pat, c, pass)
			}
		default:
			// Setup claim makes an admin: never through the edge either.
			if c == edge.ClassAdmin || strings.HasPrefix(p, "/edge/v1/") {
				if pass {
					t.Errorf("link route %s passes", pat)
				}
				continue
			}
			if !pass {
				t.Errorf("%s (%q) is refused with every service on", pat, c)
			}
		}
		n++
	}
	t.Logf("%d routes", n)
}

// TestEdgePolicyAtTheHost: with the gate in front of the host, as the
// servers run it, video off at the edge refuses video and admin routes
// through it while they work directly; /server through the edge lists
// what the policy offers and where search lives; a deleted edge refuses
// everything through it.
func TestEdgePolicyAtTheHost(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, alice, admin := e.personas()
	via := func(method, path, tok string) result {
		t.Helper()
		return e.doHeaders(method, path, tok, nil, viaEdge)
	}
	// No edge yet: nothing passes.
	e.problem(via("GET", "/core/v1/me", alice.AccessToken), 404, "service_unavailable_here")

	var created coregen.EdgeCreated
	e.mustJSON(e.do("POST", "/core/v1/admin/edges", admin.AccessToken, map[string]any{"name": "edge", "object_url": "https://objects.example"}), 201, &created)
	e.mustJSON(e.do("POST", "/edge/v1/enrol", "", map[string]any{"code": created.Code, "version": "1"}), 200, nil)
	policy := "/core/v1/admin/edges/" + created.Edge.ID + "/policy"
	rev := 0
	put := func(services map[string]any) {
		t.Helper()
		r := e.doHeaders("PUT", policy, admin.AccessToken, map[string]any{
			"revision": rev, "services": services, "hot": map[string]any{"max_bytes": 0}, "cold": map[string]any{"max_bytes": 0},
			"placements": []any{}, "purge_seq": 0,
		}, map[string]string{"If-Match": `"` + strconv.Itoa(rev) + `"`})
		e.mustJSON(r, 200, nil)
		rev++
	}
	put(map[string]any{"music": map[string]any{"mode": "pass"}})

	e.mustJSON(via("GET", "/core/v1/me", alice.AccessToken), 200, nil)
	for _, p := range []string{"/api/v1/libraries", "/api/v1/items/" + e.f.MatrixID, "/api/v1/search?q=matrix"} {
		e.problem(via("GET", p, alice.AccessToken), 404, "service_unavailable_here")
		if r := e.do("GET", p, alice.AccessToken, nil); r.status != 200 {
			t.Errorf("%s direct: %d %s", p, r.status, r.body)
		}
	}
	var info coregen.ServerInfo
	e.mustJSON(via("GET", "/core/v1/server", ""), 200, &info)
	if len(info.Services) != 0 || info.Search.Video != nil {
		t.Fatalf("through the edge with video off: %+v", info)
	}
	e.mustJSON(e.do("GET", "/core/v1/server", "", nil), 200, &info)
	if len(info.Services) != 1 || info.Services[0] != coregen.ServiceNameVideo || info.Search.Video.At != coregen.EdgeSearchAtCore {
		t.Fatalf("direct: %+v", info)
	}

	put(map[string]any{"video": map[string]any{"mode": "serve", "search": "edge"}})
	e.mustJSON(via("GET", "/api/v1/libraries", alice.AccessToken), 200, nil)
	e.problem(via("GET", "/api/v1/search?q=matrix", alice.AccessToken), 404, "service_unavailable_here")
	e.mustJSON(via("GET", "/core/v1/server", ""), 200, &info)
	if len(info.Services) != 1 || info.Search.Video == nil || info.Search.Video.At != coregen.EdgeSearchAtEdge ||
		info.Search.Video.URL == nil || *info.Search.Video.URL != "https://objects.example" {
		t.Fatalf("through the edge with video search on the edge: %+v", info)
	}
	info = coregen.ServerInfo{}
	e.mustJSON(e.do("GET", "/core/v1/server", "", nil), 200, &info)
	if info.Search.Video.At != coregen.EdgeSearchAtCore || info.Search.Video.URL != nil {
		t.Fatalf("direct: %+v", info.Search.Video)
	}
	put(map[string]any{"video": map[string]any{"mode": "serve", "search": "off"}})
	info = coregen.ServerInfo{}
	e.mustJSON(via("GET", "/core/v1/server", ""), 200, &info)
	if info.Search.Video == nil || info.Search.Video.At != coregen.EdgeSearchAtOff || info.Search.Video.URL != nil {
		t.Fatalf("search off: %+v", info.Search.Video)
	}

	// Admin operations: never through the edge, for an admin, with video on.
	for pat, class := range e.srv.Routes() {
		if class != httpapi.ClassAdmin {
			continue
		}
		method, p, _ := strings.Cut(pat, " ")
		p = patternWildcard.ReplaceAllString(p, missingID)
		e.problem(via(method, p, admin.AccessToken), 404, "service_unavailable_here")
	}
	e.mustJSON(e.do("GET", "/core/v1/admin/edges", admin.AccessToken, nil), 200, nil)

	if r := e.do("DELETE", "/core/v1/admin/edges/"+created.Edge.ID, admin.AccessToken, nil); r.status != 204 {
		t.Fatalf("delete: %d %s", r.status, r.body)
	}
	e.problem(via("GET", "/api/v1/libraries", alice.AccessToken), 404, "service_unavailable_here")
	e.problem(via("GET", "/core/v1/server", ""), 404, "service_unavailable_here")
	e.mustJSON(e.do("GET", "/api/v1/libraries", alice.AccessToken, nil), 200, nil)
}
