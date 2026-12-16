package api_test

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"path"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
)

// fillSpecPath replaces every {param} of a spec path with a well-formed value.
func fillSpecPath(p string) string {
	for {
		i := strings.IndexByte(p, '{')
		if i < 0 {
			return p
		}
		j := strings.IndexByte(p[i:], '}') + i
		v := missingID
		switch p[i : j+1] {
		case "{size}":
			v = "small"
		case "{root}":
			v = "films"
		}
		p = p[:i] + v + p[j+1:]
	}
}

// specPaths returns the filled path of every operation and whether the
// operation is public, keyed by "METHOD path".
func specPaths(t *testing.T) (all map[string]api.Class, paths []string) {
	t.Helper()
	all = specRoutes(t)
	seen := map[string]bool{}
	for pat := range all {
		_, p, _ := strings.Cut(pat, " ")
		p = fillSpecPath(p)
		if !seen[p] {
			seen[p] = true
			paths = append(paths, p)
		}
	}
	sort.Strings(paths)
	return all, paths
}

// publicFor reports whether method on path is a public operation (HEAD is
// served by a public GET).
func publicFor(spec map[string]api.Class, method, path string) bool {
	for pat, c := range spec {
		if c != api.ClassPublic {
			continue
		}
		m, p, _ := strings.Cut(pat, " ")
		if fillSpecPath(p) == path && (m == method || (method == "HEAD" && m == "GET")) {
			return true
		}
	}
	return false
}

func (pc *problemChecker) wantUnauth(label string, r rawResult) {
	pc.t.Helper()
	if r.closed {
		pc.t.Errorf("%s: connection closed without a response", label)
		return
	}
	if r.status != 401 {
		pc.t.Errorf("%s: anonymous got %d, want 401: %.160q", label, r.status, r.body)
		return
	}
	if code := pc.check(label, r.status, r.header, r.body); code != "unauthenticated" {
		pc.t.Errorf("%s: code %q, want unauthenticated", label, code)
	}
}

// TestDenyByDefaultAnonymous: no anonymous request to anything but the
// public operations is ever answered with anything but 401, whatever the
// method, path spelling or headers, and the 401 reveals nothing about
// whether the route exists.
func TestDenyByDefaultAnonymous(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	spec, paths := specPaths(t)
	methods := []string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE", "FOO", "PROPFIND", "get"}

	baseline := rawRequest(t, e, rawLine(e, "GET", "/api/v1/no/such/route/at/all"), "GET")
	pc.wantUnauth("baseline", baseline)

	t.Run("every path and verb", func(t *testing.T) {
		n := 0
		for _, p := range paths {
			for _, m := range methods {
				if publicFor(spec, m, p) {
					continue
				}
				r := rawRequest(t, e, rawLine(e, m, p), m)
				n++
				if m == "HEAD" {
					if r.status != 401 {
						t.Errorf("HEAD %s: %d", p, r.status)
					}
					continue
				}
				pc.wantUnauth(m+" "+p, r)
				// Same bytes as for a route that does not exist.
				if m != "TRACE" && string(stripID(r.body)) != string(stripID(baseline.body)) {
					t.Errorf("%s %s: the 401 body differs from the one for an unknown path (an oracle): %q vs %q", m, p, r.body, baseline.body)
				}
				if r.header.Get("WWW-Authenticate") == "" {
					t.Errorf("%s %s: 401 without WWW-Authenticate", m, p)
				}
			}
		}
		t.Logf("%d anonymous path/verb combinations answered 401", n)
	})

	variants := func(p string) []string {
		segs := strings.Split(strings.TrimPrefix(p, "/"), "/")
		last := segs[len(segs)-1]
		v := []string{
			p + "/", p + "//", "/" + p, strings.Replace(p, "/api/v1", "/api//v1", 1), strings.Replace(p, "/api/v1", "//api/v1", 1),
			strings.Replace(p, "/api/v1", "/API/V1", 1), strings.Replace(p, "/api/v1", "/Api/v1", 1), strings.Replace(p, "/api/v1", "/api/V1", 1),
			strings.Replace(p, "/api/v1/", "/api/v1/./", 1), strings.Replace(p, "/api/v1/", "/api/v1/x/../", 1), p + "/.", p + "/..", p + "/../" + last,
			strings.Replace(p, "/api/v1/", "/api/v1/../v1/", 1), strings.Replace(p, "/api/v1", "/api/v1/..;/v1", 1),
			strings.Replace(p, "/api/v1/", "/api/v1/%2e%2e/v1/", 1), strings.Replace(p, "/api/v1/", "/api/v1/%2E%2E%2Fv1/", 1),
			strings.Replace(p, "/api/v1/", "/api/v1/..%2f", 1), strings.Replace(p, "/api/v1/", "/api/v1/%252e%252e/", 1),
			strings.Replace(p, "/api/v1", "/api%2Fv1", 1), strings.Replace(p, "/api/v1", "/api/v1%2F", 1), strings.Replace(p, "/api/v1", "%2Fapi%2Fv1", 1),
			p + "%2f", p + "%00", p + "%0a", p + "%20", p + "%2e", strings.Replace(p, "/api/", "/%61pi/", 1), strings.Replace(p, "/v1/", "/%76%31/", 1),
			p + ";x=1", p + ";", strings.Replace(p, "/api/v1", "/api/v1;/", 1), p + ".json", p + ".", p + "~", p + "#frag",
			p + "?_method=DELETE", p + "?access_token=abc", p + "?x=" + strings.Repeat("a", 4000),
			strings.Replace(p, "/api/v1", "/api/v1/\xc0\xaf", 1), strings.Replace(p, "/api/v1/", "/api/v1/%C0%AE%C0%AE/", 1), strings.Replace(p, "/api/v1/", "/api/v1/%C0%AF", 1),
			strings.Replace(p, "/api/v1", "/api/v1\xef\xbc\x8f", 1), strings.Replace(p, "/api/v1/", "/api/v1/\u202e", 1),
			"/api/v1" + strings.TrimPrefix(p, "/api/v1") + strings.Repeat("/a", 3000),
			"/api/v1/admin/users/../../me", "/api/v1/../admin/users", "/core/v1/me/../admin/users", "/api/v1/admin/./users", "/api/v1//admin/users",
			"/api/v1/admin%2Fusers", "/api/v1/admin/users%2F", "/api/v1/ADMIN/users", "/api/v1/admin/Users",
			"*", "/", "", "/api", "/api/", "/api/v1", "/api/v1/", "/openapi.yaml", "/api/v1/openapi.yaml", "/metrics", "/debug/pprof/", "/.git/config", "/favicon.ico",
		}
		return v
	}
	t.Run("near-miss paths", func(t *testing.T) {
		seen := map[string]bool{}
		n := 0
		for _, p := range paths {
			for _, v := range variants(p) {
				if v == "" || seen[v] {
					continue
				}
				seen[v] = true
				for _, m := range []string{"GET", "POST", "DELETE"} {
					// A spelling that the server decodes or cleans to a public
					// route is that route.
					if effectivelyPublic(spec, m, v) {
						continue
					}
					r := rawRequest(t, e, rawLine(e, m, v), m)
					n++
					if r.closed || r.status/100 == 3 || (r.status == 400 && strings.HasPrefix(r.header.Get("Content-Type"), "text/plain")) {
						// net/http refused or cleaned the path the target before any handler ran;
						// it must do so identically for an unknown route.
						continue
					}
					pc.wantUnauth(m+" "+truncate(v, 80), r)
				}
			}
		}
		t.Logf("%d near-miss requests", n)
	})

	t.Run("headers that try to change the route, method or caller", func(t *testing.T) {
		hdrs := [][]string{
			{"X-HTTP-Method-Override", "GET"}, {"X-HTTP-Method-Override", "DELETE"}, {"X-Method-Override", "PUT"}, {"X-HTTP-Method", "PATCH"},
			{"X-Original-URL", "/api/v1/healthz"}, {"X-Rewrite-URL", "/api/v1/healthz"}, {"X-Forwarded-For", "127.0.0.1"}, {"X-Forwarded-For", "::1"},
			{"X-Real-IP", "127.0.0.1"}, {"Forwarded", "for=127.0.0.1;host=localhost"}, {"X-Forwarded-Host", "localhost"}, {"X-Forwarded-Proto", "https"},
			{"X-Forwarded-Prefix", "/api/v1/healthz"}, {"X-Custom-IP-Authorization", "127.0.0.1"}, {"X-Remote-User", "admin"}, {"X-User", "admin"}, {"Remote-User", "admin"},
			{"X-Admin", "true"}, {"Origin", "http://127.0.0.1"}, {"Referer", "http://127.0.0.1/api/v1/healthz"}, {"Upgrade", "websocket"},
			{"Cookie", "session=1; access_token=abc; admin=true"}, {"Authorization", ""}, {"Authorization", "Bearer"}, {"Authorization", "Bearer "},
			{"Authorization", "Bearer null"}, {"Authorization", "Bearer undefined"}, {"Authorization", "Bearer " + strings.Repeat("a", 10000)},
			{"Authorization", "Bearer " + strings.Repeat("a", 43)}, {"Authorization", "Negotiate abc"}, {"Authorization", "Digest username=x"},
			{"Range", "bytes=0-10"}, {"Expect", "100-continue"}, {"Content-Length", "0"}, {"Transfer-Encoding", "identity"},
		}
		for _, h := range hdrs {
			for _, target := range []string{"/core/v1/me", "/api/v1/admin/users", "/api/v1/items"} {
				r := rawRequest(t, e, rawLine(e, "GET", target, h...), "GET")
				if r.closed || r.status == 501 || (r.status == 400 && strings.HasPrefix(r.header.Get("Content-Type"), "text/plain")) {
					continue
				}
				pc.wantUnauth(fmt.Sprintf("GET %s with %s: %.20s", target, h[0], h[1]), r)
			}
		}
		for _, host := range []string{"evil.example", "localhost", "127.0.0.1:1", "[::1]", "evil.example:80@127.0.0.1", "a b", strings.Repeat("h", 3000), "127.0.0.1\x00evil"} {
			r := rawRequest(t, e, rawLine(e, "GET", "/core/v1/me", "Host", host), "GET")
			if r.closed || (r.status == 400 && strings.HasPrefix(r.header.Get("Content-Type"), "text/plain")) {
				continue
			}
			pc.wantUnauth("Host: "+truncate(host, 30), r)
		}
		// Duplicate Host headers are refused by net/http itself.
		dup := "GET /api/v1/me HTTP/1.1\r\nHost: a\r\nHost: b\r\nConnection: close\r\n\r\n"
		if r := rawRequest(t, e, dup, "GET"); !r.closed && r.status != 400 && r.status != 401 {
			t.Errorf("duplicate Host: %d", r.status)
		}
	})

	t.Run("request targets", func(t *testing.T) {
		host := strings.TrimPrefix(e.ts.URL, "http://")
		for _, target := range []string{
			"http://" + host + "/core/v1/me", "http://" + host + "//core/v1/me", "http://evil.example/core/v1/me", "http://" + host + "/api/v1/admin/users",
			"http://user:pass@" + host + "/core/v1/me", "HTTP://" + host + "/core/v1/me", "http://" + host + "/../core/v1/me", "http://" + host,
			"https://" + host + "/core/v1/me", "ftp://" + host + "/core/v1/me", "//" + host + "/core/v1/me", "http:/core/v1/me", "@" + host + "/core/v1/me",
		} {
			r := rawRequest(t, e, rawLine(e, "GET", target), "GET")
			if r.closed || (r.status == 400 && strings.HasPrefix(r.header.Get("Content-Type"), "text/plain")) {
				continue
			}
			pc.wantUnauth("GET "+target, r)
		}
		if r := rawRequest(t, e, "OPTIONS * HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n", "OPTIONS"); r.status != 200 && r.status != 401 && r.status != 400 {
			t.Errorf("OPTIONS *: %d", r.status)
		}
		for _, line := range []string{"CONNECT /api/v1/me HTTP/1.1", "CONNECT " + host + " HTTP/1.1", "CONNECT evil.example:443 HTTP/1.1", "GET /api/v1/me HTTP/1.0", "GET /api/v1/me HTTP/0.9", "GET /api/v1/me HTTP/2.0", "GET /core/v1/me", "GET\t/api/v1/me\tHTTP/1.1"} {
			r := rawRequest(t, e, line+"\r\nHost: "+host+"\r\nConnection: close\r\n\r\n", "GET")
			if r.closed {
				continue
			}
			if r.status != 401 && r.status != 505 && !(r.status == 400 && strings.HasPrefix(r.header.Get("Content-Type"), "text/plain")) && r.status != 405 {
				t.Errorf("%q: status %d %.100q", line, r.status, r.body)
			}
			if r.status == 405 || r.status == 404 {
				t.Errorf("%q answered %d: reveals routing to an anonymous caller", line, r.status)
			}
		}
	})
}

// effectivelyPublic reports whether target, once percent-decoded and cleaned
// the way a router does, names a public operation.
func effectivelyPublic(spec map[string]api.Class, method, target string) bool {
	base, _, _ := strings.Cut(target, "?")
	base, _, _ = strings.Cut(base, "#")
	if u, err := url.PathUnescape(base); err == nil {
		base = u
	}
	base = path.Clean(base)
	return publicFor(spec, method, base)
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "..."
	}
	return s
}

// stripID removes the per-request id so two problem bodies can be compared.
func stripID(b []byte) []byte {
	s := string(b)
	i := strings.Index(s, `"request_id":"`)
	if i < 0 {
		return b
	}
	j := strings.IndexByte(s[i+14:], '"')
	return []byte(s[:i+14] + s[i+14+j:])
}

// TestDenyByDefaultAuthenticated: signed-in non-admins get 403 on every
// admin operation and never reach admin data through near-miss spellings.
func TestDenyByDefaultAuthenticated(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	bob, alice, admin := e.personas()
	spec, paths := specPaths(t)

	t.Run("admin operations answer 403 to non-admins", func(t *testing.T) {
		for pat, c := range spec {
			if c != api.ClassAdmin {
				continue
			}
			m, p, _ := strings.Cut(pat, " ")
			p = fillSpecPath(p)
			for who, tok := range map[string]string{"bob": bob.AccessToken, "alice": alice.AccessToken} {
				var body any
				if m == "POST" || m == "PUT" || m == "PATCH" {
					body = map[string]any{}
				}
				r := e.do(m, p, tok, body)
				if r.status != 403 {
					t.Errorf("%s %s as %s: %d, want 403: %.120s", m, p, who, r.status, r.body)
				}
				if code := pc.check(pat+" as "+who, r.status, r.header, r.body); code != "forbidden" {
					t.Errorf("%s as %s: code %q", pat, who, code)
				}
				// The same body for every admin route, existing id or not.
				if strings.Contains(string(r.body), "not_found") {
					t.Errorf("%s as %s: an admin route answered not_found to a non-admin", pat, who)
				}
			}
		}
	})

	t.Run("near-miss spellings never reach admin data", func(t *testing.T) {
		n := 0
		for _, p := range paths {
			if !strings.Contains(p, "/admin/") {
				continue
			}
			for _, v := range []string{
				p + "/", "/api/v1//" + strings.TrimPrefix(p, "/api/v1/"), strings.Replace(p, "/api/v1", "/API/V1", 1), strings.Replace(p, "/admin/", "/%61dmin/", 1),
				strings.Replace(p, "/admin/", "/Admin/", 1), strings.Replace(p, "/admin/", "/admin%2F", 1), strings.Replace(p, "/admin/", "/./admin/", 1),
				strings.Replace(p, "/api/v1/admin/", "/core/v1/me/../admin/", 1), p + ";x=1", p + "%2f", p + ".json", p + "?x=1",
				strings.Replace(p, "/admin/", "/admin/..;/admin/", 1), strings.Replace(p, "/api/v1/", "/api/v1/%2e%2e/v1/", 1),
			} {
				for _, tok := range []string{bob.AccessToken, alice.AccessToken} {
					for _, m := range []string{"GET", "POST", "DELETE", "PUT", "PATCH"} {
						r := rawRequest(t, e, rawLine(e, m, v, "Authorization", "Bearer "+tok, "Content-Length", "0"), m)
						n++
						if r.closed || (r.status == 400 && strings.HasPrefix(r.header.Get("Content-Type"), "text/plain")) {
							continue
						}
						if r.status >= 200 && r.status < 300 {
							t.Errorf("%s %s as a non-admin: %d %.100s", m, truncate(v, 90), r.status, r.body)
						}
						pc.check(m+" "+truncate(v, 60), r.status, r.header, r.body)
					}
				}
			}
		}
		t.Logf("%d signed-in near-miss requests", n)
	})

	t.Run("method override headers are ignored", func(t *testing.T) {
		libID := e.f.Films.ID
		for _, h := range []string{"X-HTTP-Method-Override", "X-Method-Override", "X-HTTP-Method"} {
			r := e.doHeaders("GET", "/api/v1/admin/libraries/"+libID, admin.AccessToken, nil, map[string]string{h: "DELETE"})
			if r.status != 200 {
				t.Errorf("GET with %s: DELETE -> %d", h, r.status)
			}
		}
		// A POST to a route that only has PUT/DELETE must not become a PUT.
		r := e.doHeaders("POST", "/api/v1/items/"+e.f.AlienID+"/played", alice.AccessToken, nil, map[string]string{"X-HTTP-Method-Override": "PUT"})
		if r.status == 200 {
			t.Errorf("method override turned POST into PUT: %d", r.status)
		}
		var it struct {
			UserData struct{ Played bool } `json:"user_data"`
		}
		e.mustJSON(e.do("GET", "/api/v1/items/"+e.f.AlienID, alice.AccessToken, nil), 200, &it)
		if it.UserData.Played {
			t.Errorf("the item was marked played through a method override")
		}
		var libs struct{ Items []any }
		e.mustJSON(e.do("GET", "/api/v1/admin/libraries", admin.AccessToken, nil), 200, &libs)
		if len(libs.Items) != 3 {
			t.Errorf("admin sees %d libraries after override attempts, want 3", len(libs.Items))
		}
	})

	t.Run("credentials other than a Bearer header", func(t *testing.T) {
		tok := alice.AccessToken
		basic := func(s string) string { return "Basic " + base64.StdEncoding.EncodeToString([]byte(s)) }
		type tc struct {
			name string
			hdr  []string
			path string
			want int // 200 or 401; 0 = report only
		}
		cases := []tc{
			{"Bearer", []string{"Authorization", "Bearer " + tok}, "/core/v1/me", 200},
			{"lower-case scheme", []string{"Authorization", "bearer " + tok}, "/core/v1/me", 0},
			{"upper-case scheme", []string{"Authorization", "BEARER " + tok}, "/core/v1/me", 0},
			{"two spaces", []string{"Authorization", "Bearer  " + tok}, "/core/v1/me", 0},
			{"trailing space", []string{"Authorization", "Bearer " + tok + " "}, "/core/v1/me", 0},
			{"trailing tab", []string{"Authorization", "Bearer " + tok + "\t"}, "/core/v1/me", 0},
			{"tab after scheme", []string{"Authorization", "Bearer\t" + tok}, "/core/v1/me", 0},
			{"tab and space", []string{"Authorization", "Bearer \t" + tok}, "/core/v1/me", 0},
			{"token twice", []string{"Authorization", "Bearer " + tok + " " + tok}, "/core/v1/me", 0},
			{"token with suffix", []string{"Authorization", "Bearer " + tok + "x"}, "/core/v1/me", 401},
			{"token with comma", []string{"Authorization", "Bearer " + tok + ","}, "/core/v1/me", 401},
			{"quoted token", []string{"Authorization", `Bearer "` + tok + `"`}, "/core/v1/me", 401},
			{"Basic user:token", []string{"Authorization", basic("alice:" + tok)}, "/core/v1/me", 401},
			{"Basic :token", []string{"Authorization", basic(":" + tok)}, "/core/v1/me", 401},
			{"Basic token:", []string{"Authorization", basic(tok + ":")}, "/core/v1/me", 401},
			{"Token scheme", []string{"Authorization", "Token " + tok}, "/core/v1/me", 401},
			{"scheme only", []string{"Authorization", tok}, "/core/v1/me", 401},
			{"two Authorization headers", []string{"Authorization", "Bearer " + tok, "Authorization", "Bearer " + tok}, "/core/v1/me", 401},
			{"valid then junk", []string{"Authorization", "Bearer " + tok, "Authorization", "Bearer junk"}, "/core/v1/me", 401},
			{"junk then valid", []string{"Authorization", "Bearer junk", "Authorization", "Bearer " + tok}, "/core/v1/me", 401},
			{"X-Access-Token", []string{"X-Access-Token", tok}, "/core/v1/me", 401},
			{"X-Auth-Token", []string{"X-Auth-Token", tok}, "/core/v1/me", 401},
			{"Cookie access_token", []string{"Cookie", "access_token=" + tok}, "/core/v1/me", 401},
			{"Cookie Authorization", []string{"Cookie", "Authorization=Bearer " + tok}, "/core/v1/me", 401},
			{"query access_token", nil, "/api/v1/me?access_token=" + tok, 401},
			{"query token", nil, "/api/v1/me?token=" + tok, 401},
			{"query bearer", nil, "/api/v1/me?bearer=" + tok, 401},
			{"query Authorization", nil, "/api/v1/me?Authorization=Bearer+" + tok, 401},
			{"query token on artwork", nil, "/api/v1/artwork/" + e.f.MatrixPosterID + "/small?access_token=" + tok, 401},
			{"NUL in token", []string{"Authorization", "Bearer " + tok + "\x00"}, "/core/v1/me", 401},
			{"CR in token", []string{"Authorization", "Bearer " + tok + "\rX: y"}, "/core/v1/me", 401},
		}
		for _, c := range cases {
			r := rawRequest(t, e, rawLine(e, "GET", c.path, c.hdr...), "GET")
			status := r.status
			if r.closed {
				status = -1
			}
			switch {
			case c.want == 0:
				t.Logf("ACCEPTED? %-26s -> %d", c.name, status)
			case c.want == 200 && status != 200, c.want == 401 && status != 401 && status != 400 && status != -1:
				t.Errorf("%s: %d, want %d", c.name, status, c.want)
			case status == 200 && c.want == 401:
				t.Errorf("%s: accepted", c.name)
			}
			if status >= 400 && !r.closed && strings.HasPrefix(r.header.Get("Content-Type"), "application/problem+json") {
				pc.check(c.name, r.status, r.header, r.body)
			}
		}
	})
}

var _ = http.StatusOK
