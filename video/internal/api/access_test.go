package api_test

import (
	"bufio"
	"bytes"
	"context"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
)

// specRoutes reads api/video.yaml with a deliberately simple line parser,
// independent of the generated code, and returns "METHOD /api/v1/path" ->
// class for every operation.
func specRoutes(t *testing.T) map[string]api.Class {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "api", "video.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]api.Class{}
	var inPaths bool
	var path, op string
	var inSecurity bool
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "paths:":
			inPaths = true
			continue
		case inPaths && line != "" && !strings.HasPrefix(line, " "):
			inPaths = false
		}
		if !inPaths {
			continue
		}
		trim := strings.TrimSpace(line)
		indent := len(line) - len(strings.TrimLeft(line, " "))
		switch {
		case indent == 2 && strings.HasSuffix(trim, ":"):
			path, op, inSecurity = strings.TrimSuffix(trim, ":"), "", false
		case indent == 4 && strings.HasSuffix(trim, ":"):
			m := strings.TrimSuffix(trim, ":")
			switch m {
			case "get", "post", "put", "patch", "delete":
				op = strings.ToUpper(m) + " " + api.BaseURL + path
				out[op] = api.ClassUser // the global default
			default:
				op = ""
			}
			inSecurity = false
		case op != "" && indent == 6:
			inSecurity = false
			if trim == "security: []" {
				out[op] = api.ClassPublic
			} else if trim == "security:" {
				inSecurity = true
			}
		case op != "" && inSecurity && indent == 8:
			switch trim {
			case "- adminAuth: []":
				out[op] = api.ClassAdmin
			case "- bearerAuth: []":
				out[op] = api.ClassUser
			default:
				t.Fatalf("%s: unexpected security entry %q", op, trim)
			}
		}
	}
	if len(out) < 40 {
		t.Fatalf("parsed only %d operations from the spec", len(out))
	}
	return out
}

// TestRouteTableMatchesSpec fails if any generated route is unclassified or
// its class differs from what the spec says.
func TestRouteTableMatchesSpec(t *testing.T) {
	table, err := api.BuildRouteTable()
	if err != nil {
		t.Fatal(err)
	}
	spec := specRoutes(t)
	for pat, c := range table {
		if c == api.ClassUnknown {
			t.Errorf("%s has no auth class", pat)
		}
		if sc, ok := spec[pat]; !ok {
			t.Errorf("%s is served but not in the spec", pat)
		} else if sc != c {
			t.Errorf("%s: class %v, spec says %v", pat, c, sc)
		}
	}
	for pat := range spec {
		if _, ok := table[pat]; !ok {
			t.Errorf("%s is in the spec but not served", pat)
		}
	}
}

const missingID = "00000000-0000-4000-8000-000000000000"

// TestAccessMatrix walks every route as anonymous, a user without library
// access, a user with access, and an admin.
func TestAccessMatrix(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	bob, alice, admin := e.personas()
	routes := e.srv.Routes()
	patterns := routes.Patterns()
	if len(patterns) != len(routes) || len(patterns) < 40 {
		t.Fatalf("route table has %d patterns", len(patterns))
	}
	// Sign-out ends the session, so it goes last.
	sort.SliceStable(patterns, func(i, j int) bool {
		return !strings.HasSuffix(patterns[i], "/auth/sign-out") && strings.HasSuffix(patterns[j], "/auth/sign-out")
	})

	// User routes get real ids so that a user with access reaches the
	// handler; admin routes get ids that do not exist so nothing is deleted.
	userIDs := map[string]string{
		"{item_id}": e.f.MatrixID, "{library_id}": e.f.Films.ID, "{person_id}": e.f.KeanuID,
		"{artwork_id}": e.f.MatrixPosterID, "{size}": "small", "{device_id}": missingID,
		"{play_session_id}": missingID, "{token}": strings.Repeat("A", 54), "{resource...}": "file",
		"{passkey_id}": missingID, "{download_id}": missingID, "{share_id}": missingID,
		"{publication_id}": missingID, "{ticket}": strings.Repeat("A", 40), "{object_id}": missingID, "{index}": "video",
	}
	adminIDs := map[string]string{
		"{user_id}": missingID, "{library_id}": missingID, "{device_id}": missingID,
		"{scan_id}": missingID, "{root}": "films", "{index}": "video",
		"{edge_id}": missingID, "{service}": "video",
	}
	fill := func(pat string, ids map[string]string) (string, string) {
		method, p, _ := strings.Cut(pat, " ")
		for {
			i := strings.IndexByte(p, '{')
			if i < 0 {
				break
			}
			j := strings.IndexByte(p[i:], '}') + i
			v, ok := ids[p[i:j+1]]
			if !ok {
				t.Fatalf("%s: no test value for %s", pat, p[i:j+1])
			}
			p = p[:i] + v + p[j+1:]
		}
		if method == "GET" && strings.HasSuffix(p, "/search") {
			p += "?q=matrix"
		}
		return method, p
	}
	body := func(method string) any {
		if method == "POST" || method == "PUT" || method == "PATCH" {
			return map[string]any{}
		}
		return nil
	}
	// Operations whose required body members are enforced before the
	// handler runs need them present, or the check under test (visibility)
	// is never reached.
	bodyFor := func(pat, method string) any {
		switch pat {
		case "PUT /api/v1/items/{item_id}/progress":
			return map[string]any{"position_ms": 0}
		case "POST /edge/v1/enrol":
			// Well formed, so the refusal is the wrong code's 401.
			return map[string]any{"code": strings.Repeat("A", 43), "version": "1"}
		}
		return body(method)
	}

	// The core API's library routes get libraries of their own, owned by
	// alice, so their admin and owner answers spend nothing the other
	// routes read: one to read and rename, one to delete.
	coreLib := func(name string) string {
		l, err := access.New(e.f.DB, testKeys{}, nil).CreateLibrary(context.Background(),
			access.Actor{UserID: admin.User.ID, IsAdmin: true}, access.LibraryInput{Name: name, Kind: "movies", OwnerID: alice.User.ID})
		if err != nil {
			t.Fatal(err)
		}
		return l.ID
	}
	coreLibID, coreLibDeleteID := coreLib("Core read"), coreLib("Core delete")
	for _, pat := range patterns {
		class := routes[pat]
		ids := userIDs
		if class == api.ClassAdmin {
			ids = adminIDs
		}
		if strings.Contains(pat, " /core/v1/libraries/{library_id}") {
			ids = maps.Clone(userIDs)
			ids["{library_id}"] = coreLibID
			if strings.HasPrefix(pat, "DELETE ") {
				ids["{library_id}"] = coreLibDeleteID
			}
		}
		if strings.Contains(pat, "/children") || strings.Contains(pat, "/episodes") {
			ids = map[string]string{"{item_id}": e.f.SeriesID}
		}
		method, path := fill(pat, ids)
		t.Run(pat, func(t *testing.T) {
			e.t = t
			anon := e.do(method, path, "", bodyFor(pat, method))
			if pat == "GET /api/v1/events" {
				// The stream never ends on its own: check it opens and
				// greets each signed-in caller, then close it.
				e.problem(anon, http.StatusUnauthorized, "unauthenticated")
				for _, tok := range []string{bob.AccessToken, alice.AccessToken, admin.AccessToken} {
					st := e.openEvents(tok)
					if st.resp.StatusCode != http.StatusOK || st.resp.Header.Get("Content-Type") != "text/event-stream" {
						t.Fatalf("event stream: %d %s", st.resp.StatusCode, st.resp.Header.Get("Content-Type"))
					}
					if _, ok := st.next(t, "hello"); !ok {
						t.Fatal("no hello event")
					}
					st.close()
				}
				return
			}
			bobR := e.do(method, path, bob.AccessToken, bodyFor(pat, method))
			aliceR := e.do(method, path, alice.AccessToken, bodyFor(pat, method))
			adminR := e.do(method, path, admin.AccessToken, bodyFor(pat, method))
			switch class {
			case api.ClassPublic:
				for _, r := range []result{anon, bobR, aliceR, adminR} {
					if strings.HasSuffix(pat, "/auth/refresh") {
						// An empty refresh token is an unknown one.
						e.problem(r, http.StatusUnauthorized, "unauthenticated")
						continue
					}
					if pat == "POST /edge/v1/enrol" {
						// A wrong code is refused whatever bearer comes along.
						e.problem(r, http.StatusUnauthorized, "invalid_enrolment_code")
						continue
					}
					if r.status == http.StatusUnauthorized || r.status == http.StatusForbidden {
						t.Errorf("public route answered %d: %s", r.status, r.body)
					}
				}
			case api.ClassUser:
				e.problem(anon, http.StatusUnauthorized, "unauthenticated")
				if anon.header.Get("WWW-Authenticate") == "" {
					t.Error("401 without WWW-Authenticate")
				}
				for _, r := range []result{bobR, aliceR, adminR} {
					if r.status == http.StatusUnauthorized || r.status == http.StatusForbidden || (r.status >= 500 && !notBuilt(r)) {
						t.Errorf("user route answered %d: %s", r.status, r.body)
					}
				}
				// Library content is invisible without access: 404, not 403.
				if (strings.Contains(pat, "{item_id}") || strings.Contains(pat, "{library_id}") ||
					strings.Contains(pat, "{person_id}") || strings.Contains(pat, "{artwork_id}")) && !notBuilt(bobR) {
					e.problem(bobR, http.StatusNotFound, "not_found")
					if strings.HasPrefix(pat, "GET") && !strings.Contains(pat, "{artwork_id}") && aliceR.status != http.StatusOK {
						t.Errorf("alice: %d %s", aliceR.status, aliceR.body)
					}
				}
			case api.ClassAdmin:
				e.problem(anon, http.StatusUnauthorized, "unauthenticated")
				e.problem(bobR, http.StatusForbidden, "forbidden")
				e.problem(aliceR, http.StatusForbidden, "forbidden")
				if adminR.status == http.StatusUnauthorized || adminR.status == http.StatusForbidden || (adminR.status >= 500 && !notBuilt(adminR)) {
					t.Errorf("admin answered %d: %s", adminR.status, adminR.body)
				}
			case api.ClassSigned:
				// No bearer is read: every caller gets the same uniform
				// 404 for a URL that does not verify, token or not.
				want := signedNotFoundBody(t, anon)
				for _, r := range []result{bobR, aliceR, adminR} {
					if string(signedNotFoundBody(t, r)) != string(want) {
						t.Errorf("signed 404 differs with a bearer token: %s vs %s", r.body, want)
					}
				}
				if anon.header.Get("WWW-Authenticate") != "" {
					t.Error("a signed route asked for a bearer token")
				}
			case httpapi.ClassEdge:
				// Only the edge credential opens a link route: no
				// sign-in token does, an admin's included.
				for _, r := range []result{anon, bobR, aliceR, adminR} {
					e.problem(r, http.StatusUnauthorized, "unauthenticated")
				}
			default:
				t.Fatalf("unclassified route")
			}
		})
	}
	e.t = t
	alice = e.signIn("sub-alice", "Alice", "")

	// Unknown paths: 401 before anything for anonymous callers, 404 after.
	e.problem(e.do("GET", "/api/v1/nope", "", nil), http.StatusUnauthorized, "unauthenticated")
	e.problem(e.do("GET", "/elsewhere", "", nil), http.StatusUnauthorized, "unauthenticated")
	e.problem(e.do("GET", "/api/v1/nope", alice.AccessToken, nil), http.StatusNotFound, "not_found")
	e.problem(e.do("DELETE", "/api/v1/libraries", alice.AccessToken, nil), http.StatusNotFound, "not_found")
}

// TestEdgeCredentialOnlyOnTheLink: an enrolled edge's credential opens no
// route of the core or video APIs, the admin routes included.
func TestEdgeCredentialOnlyOnTheLink(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	_, _, admin := e.personas()
	var created struct{ Code string }
	e.mustJSON(e.do("POST", "/core/v1/admin/edges", admin.AccessToken, map[string]string{"name": "Edge", "object_url": "https://objects.example"}), 201, &created)
	var enrolled struct{ Credential string }
	e.mustJSON(e.do("POST", "/edge/v1/enrol", "", map[string]string{"code": created.Code, "version": "1"}), 200, &enrolled)
	routes := e.srv.Routes()
	for _, pat := range routes.Patterns() {
		if c := routes[pat]; c != api.ClassUser && c != api.ClassAdmin {
			continue
		}
		method, path, _ := strings.Cut(pat, " ")
		path = strings.NewReplacer("{", "", "}", "").Replace(path)
		e.problem(e.do(method, path, enrolled.Credential, nil), http.StatusUnauthorized, "unauthenticated")
	}
	// The credential still works where it belongs.
	if r := e.do("POST", "/edge/v1/credential", enrolled.Credential, nil); r.status != http.StatusOK {
		t.Fatalf("rotation: %d %s", r.status, r.body)
	}
}

// notBuilt reports a 501 not_implemented: an operation specified ahead of
// its handler, reached only after the access check passed.
func notBuilt(r result) bool {
	return r.status == http.StatusNotImplemented && strings.Contains(string(r.body), `"code":"not_implemented"`)
}

// TestTokenOnlyInHeader checks a token in the query or a cookie is ignored
// and a non-Bearer scheme is refused.
func TestTokenOnlyInHeader(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	tok := e.signIn("sub-carol", "Carol", "")
	e.problem(e.do("GET", "/api/v1/me?access_token="+tok.AccessToken, "", nil), 401, "unauthenticated")
	e.problem(e.doHeaders("GET", "/core/v1/me", "", nil, map[string]string{"Cookie": "access_token=" + tok.AccessToken}), 401, "unauthenticated")
	e.problem(e.doHeaders("GET", "/core/v1/me", "", nil, map[string]string{"Authorization": "Token " + tok.AccessToken}), 401, "unauthenticated")
	e.problem(e.do("GET", "/core/v1/me", "x"+tok.AccessToken, nil), 401, "unauthenticated")
	e.mustJSON(e.do("GET", "/core/v1/me", tok.AccessToken, nil), 200, nil)
}
