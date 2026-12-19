package api_test

import (
	"net/http"
	"strings"
	"testing"
)

// TestEdgeRoutesRefuseBeforeNotImplemented: the edge operations of
// core.yaml, built or still answering 501, reach their handler only for a
// caller who passes the access check. Whatever the body (valid, malformed, empty, of another
// type), the headers and the token's state, an anonymous caller gets 401
// and a signed-in non-admin gets 403 on an admin route, never 400, 404 or 501.
func TestEdgeRoutesRefuseBeforeNotImplemented(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	bob, alice, admin := e.personas()
	edge := "/core/v1/admin/edges/" + missingID
	validPolicy := `{"revision":0,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`
	type route struct {
		method, path string
		admin        bool
		bodies       []string
	}
	routes := []route{
		{"GET", "/core/v1/admin/edges", true, nil},
		{"POST", "/core/v1/admin/edges", true, []string{`{"name":"e","object_url":"https://objects.example"}`, `{"name":`, `[]`, `{"zzz":1}`, ``}},
		{"GET", edge, true, nil},
		{"PATCH", edge, true, []string{`{"name":"e"}`, `{"zzz":1}`, `nope`}},
		{"DELETE", edge, true, nil},
		{"POST", edge + "/enrolment-code", true, nil},
		{"GET", edge + "/policy", true, nil},
		{"PUT", edge + "/policy", true, []string{validPolicy, `{"revision":"x"}`, `{"revision":0,"junk":1}`, `nope`, ``}},
		{"POST", edge + "/purge", true, nil},
		{"POST", edge + "/search/video/rebuild", true, nil},
		{"POST", edge + "/search/web/rebuild", true, nil},
		{"POST", edge + "/search/nonsense/rebuild", true, nil},
		{"DELETE", edge + "/search/video", true, nil},
		{"DELETE", edge + "/search/nonsense", true, nil},
		{"GET", "/core/v1/admin/edges/not-a-uuid", true, nil},
		{"GET", "/core/v1/admin/edges/not-a-uuid/policy", true, nil},
		{"POST", "/core/v1/search-passes", false, []string{`{"service":"video"}`, `{"service":"web"}`, `{"service":"x"}`, `{`, `{"zzz":1}`, ``}},
	}
	for _, rt := range routes {
		bodies := rt.bodies
		if len(bodies) == 0 {
			bodies = []string{""}
		}
		for _, body := range bodies {
			hdr := map[string]string{}
			if rt.method == "PUT" {
				hdr["If-Match"] = `"0"`
			}
			do := func(tok string) result {
				var b any
				if body != "" {
					b = body
				}
				return e.doHeaders(rt.method, rt.path, tok, b, hdr)
			}
			label := rt.method + " " + rt.path + " body=" + body
			anon := do("")
			if anon.status != http.StatusUnauthorized {
				t.Errorf("%s anonymous: %d %s", label, anon.status, anon.body)
			}
			if got := do("not-a-token"); got.status != http.StatusUnauthorized {
				t.Errorf("%s garbage token: %d %s", label, got.status, got.body)
			}
			if got := do(strings.Repeat("A", 43)); got.status != http.StatusUnauthorized {
				t.Errorf("%s well-formed unknown token: %d %s", label, got.status, got.body)
			}
			if rt.admin {
				for name, tok := range map[string]string{"bob": bob.AccessToken, "alice": alice.AccessToken} {
					if got := do(tok); got.status != http.StatusForbidden {
						t.Errorf("%s as %s: %d %s", label, name, got.status, got.body)
					}
				}
				// the refresh token is not an access token
				if got := do(admin.RefreshToken); got.status != http.StatusUnauthorized {
					t.Errorf("%s with a refresh token: %d", label, got.status)
				}
				// Built routes answer as built (404 for the missing edge,
				// 400 for a bad body, 201 for a create); unbuilt ones 501.
				got := do(admin.AccessToken)
				if got.status == http.StatusUnauthorized || got.status == http.StatusForbidden ||
					(got.status >= 500 && got.status != http.StatusNotImplemented) {
					t.Errorf("%s as admin: %d %s", label, got.status, got.body)
				}
				// The search rebuild and drop are built: a missing edge is
				// 404, a service the path does not name 400.
				if strings.Contains(rt.path, "/search/") {
					want := http.StatusNotFound
					if !strings.Contains(rt.path, "/search/video") {
						want = http.StatusBadRequest
					}
					if got.status != want {
						t.Errorf("%s as admin: %d, want %d: %s", label, got.status, want, got.body)
					}
				}
			} else {
				// createSearchPass is built: without the edge link a
				// service this server runs is searched at the core; web
				// (no search index) and anything else is a bad request.
				want := http.StatusBadRequest
				if body == `{"service":"video"}` {
					want = http.StatusOK
				}
				for name, tok := range map[string]string{"bob": bob.AccessToken, "alice": alice.AccessToken, "admin": admin.AccessToken} {
					if got := do(tok); got.status != want {
						t.Errorf("%s as %s: %d, want %d: %s", label, name, got.status, want, got.body)
					}
				}
			}
		}
	}
	// the admin routes are not served on the edge's origin paths, and the
	// object and search routes are not served on the core's.
	for _, p := range []string{"/o/v1/x", "/s/v1/video/search", "/core/v1/o/v1/x", "/core/v1/s/v1/video/search"} {
		for _, m := range []string{"GET", "POST"} {
			if got := e.do(m, p, "", nil); got.status == http.StatusNotImplemented || got.status >= 500 {
				t.Errorf("%s %s: %d", m, p, got.status)
			}
		}
	}
}

// TestSignedOutTokenRefusedOnEdgeRoutes: a token whose sign-in ended no
// longer opens an admin edge route.
func TestSignedOutTokenRefusedOnEdgeRoutes(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, _, admin := e.personas()
	if r := e.do("GET", "/core/v1/admin/edges", admin.AccessToken, nil); r.status != http.StatusOK {
		t.Fatalf("admin before sign-out: %d %s", r.status, r.body)
	}
	if r := e.do("POST", "/core/v1/auth/sign-out", admin.AccessToken, nil); r.status != http.StatusNoContent {
		t.Fatalf("sign-out: %d", r.status)
	}
	for _, p := range []string{"/core/v1/admin/edges", "/core/v1/admin/edges/" + missingID + "/policy"} {
		if r := e.do("GET", p, admin.AccessToken, nil); r.status != http.StatusUnauthorized {
			t.Errorf("GET %s after sign-out: %d %s", p, r.status, r.body)
		}
	}
}
