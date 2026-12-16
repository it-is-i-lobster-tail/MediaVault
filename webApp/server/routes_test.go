package console

import (
	"net/url"
	"os"
	"regexp"
	"strings"
	"testing"
)

const hexA = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"

func TestMatchAllowList(t *testing.T) {
	for _, tc := range []struct {
		method, path, query string
		want                matchResult
		upPath, upQuery     string
	}{
		{"GET", "/admin/status", "", matched, "/v1/admin/status", ""},
		{"GET", "/admin/security", "", matched, "/v1/admin/security", ""},
		{"GET", "/admin/system", "", matched, "/v1/admin/system", ""},
		{"GET", "/admin/security", "limit=5", badQuery, "", ""},
		{"POST", "/admin/system", "", badMethod, "", ""},
		{"GET", "/me", "", matched, "/v1/me", ""},
		{"GET", "/admin/accounts/alice", "", matched, "/v1/admin/accounts/alice", ""},
		{"PATCH", "/admin/accounts/alice", "", matched, "/v1/admin/accounts/alice", ""},
		{"PUT", "/admin/accounts/alice/grants", "", matched, "/v1/admin/accounts/alice/grants", ""},
		{"DELETE", "/admin/devices/" + hexA, "", matched, "/v1/admin/devices/" + hexA, ""},
		{"GET", "/admin/devices", "account_id=alice", matched, "/v1/admin/devices", "account_id=alice"},
		{"GET", "/admin/audit", "q=revoke&limit=20&cursor=abc_-", matched, "/v1/admin/audit", "cursor=abc_-&limit=20&q=revoke"},
		{"GET", "/admin/audit", "q=a%20b", matched, "/v1/admin/audit", "q=a+b"},
		{"POST", "/admin/libraries/music-main/scan", "", matched, "/v1/admin/libraries/music-main/scan", ""},
		{"POST", "/admin/podcasts/sources", "", matched, "/v1/admin/podcasts/sources", ""},

		// Unknown operations and the manual binding route are not proxied.
		{"POST", "/admin/devices", "", badMethod, "", ""},
		{"GET", "/admin/nope", "", notFound, "", ""},
		{"GET", "/books", "", notFound, "", ""},
		{"GET", "/admin", "", notFound, "", ""},
		{"GET", "/", "", notFound, "", ""},
		{"GET", "", "", notFound, "", ""},
		// Method confusion.
		{"DELETE", "/admin/accounts/alice", "", badMethod, "", ""},
		{"POST", "/admin/status", "", badMethod, "", ""},
		{"get", "/admin/status", "", badMethod, "", ""},
		{"HEAD", "/admin/status", "", badMethod, "", ""},
		{"OPTIONS", "/admin/status", "", badMethod, "", ""},
		// Traversal, encoding and normalization tricks.
		{"GET", "/admin/../me", "", notFound, "", ""},
		{"GET", "/admin/./status", "", notFound, "", ""},
		{"GET", "/admin/status/", "", notFound, "", ""},
		{"GET", "//admin/status", "", notFound, "", ""},
		{"GET", "/admin//status", "", notFound, "", ""},
		{"GET", "/admin%2fstatus", "", notFound, "", ""},
		{"GET", "/admin%2Fstatus", "", notFound, "", ""},
		{"GET", "/admin/accounts/alice%2f..%2f..%2fbooks", "", notFound, "", ""},
		{"GET", "/admin/accounts/%61lice", "", notFound, "", ""},
		{"GET", "/admin/accounts/..", "", notFound, "", ""},
		{"GET", "/admin\\status", "", notFound, "", ""},
		{"GET", "/Admin/status", "", notFound, "", ""},
		{"GET", "/admin/status;x=1", "", notFound, "", ""},
		{"GET", "/admin/status\x00", "", notFound, "", ""},
		{"GET", "/admin/accounts/ALICE", "", notFound, "", ""},
		{"GET", "/admin/accounts/-alice", "", notFound, "", ""},
		{"DELETE", "/admin/devices/" + strings.ToUpper(hexA), "", notFound, "", ""},
		{"DELETE", "/admin/devices/" + hexA[:31], "", notFound, "", ""},
		{"DELETE", "/admin/devices/alice", "", notFound, "", ""},
		{"GET", "/admin/accounts/" + strings.Repeat("a", 64), "", notFound, "", ""},
		// Query strictness.
		{"GET", "/admin/status", "x=1", badQuery, "", ""},
		{"GET", "/admin/audit", "q=a&q=b", badQuery, "", ""},
		{"GET", "/admin/audit", "limit=0", badQuery, "", ""},
		{"GET", "/admin/audit", "limit=101", badQuery, "", ""},
		{"GET", "/admin/audit", "limit=01", badQuery, "", ""},
		{"GET", "/admin/audit", "cursor=a%2Fb", badQuery, "", ""},
		{"GET", "/admin/audit", "q=%00", badQuery, "", ""},
		{"GET", "/admin/audit", "q=%zz", badQuery, "", ""},
		{"GET", "/admin/audit", "q=a;limit=1", badQuery, "", ""},
		{"GET", "/admin/audit", "q=" + strings.Repeat("x", 201), badQuery, "", ""},
		{"GET", "/admin/devices", "account_id=../x", badQuery, "", ""},
		{"GET", "/admin/transcodes", "state=bogus", badQuery, "", ""},
		{"GET", "/admin/downloads", "device=" + hexA + "&state=ready&account=a", matched, "/v1/admin/downloads", "account=a&device=" + hexA + "&state=ready"},
	} {
		_, up, q, res := match(tc.method, tc.path, tc.query)
		if res != tc.want || up != tc.upPath || q != tc.upQuery {
			t.Errorf("%s %s?%s: got %v %q %q, want %v %q %q", tc.method, tc.path, tc.query, res, up, q, tc.want, tc.upPath, tc.upQuery)
		}
	}
}

// TestRoutesExistInContract keeps the allow-list honest: every proxied
// operation is an operation of api/neptone.yaml, admin-tagged or GET /me.
func TestRoutesExistInContract(t *testing.T) {
	b, e := os.ReadFile("../../audio/api/neptone.yaml")
	if e != nil {
		t.Fatal(e)
	}
	doc := string(b)
	for _, rt := range Routes {
		path := strings.NewReplacer("{label}", "{X}", "{hex}", "{X}").Replace(rt.Path)
		// Find the path item and the method under it.
		re := regexp.MustCompile(`(?m)^  ` + regexp.QuoteMeta(strings.ReplaceAll(path, "{X}", "§")) + `:\s*$`)
		alt := regexp.MustCompile(`\\{X\\}|§`)
		pat := alt.ReplaceAllString(re.String(), `\{[a-z_]+\}`)
		loc := regexp.MustCompile(pat).FindStringIndex(doc)
		if loc == nil {
			t.Errorf("%s %s: no path in the contract", rt.Method, rt.Path)
			continue
		}
		rest := doc[loc[1]:]
		if next := regexp.MustCompile(`(?m)^  /`).FindStringIndex(rest); next != nil {
			rest = rest[:next[0]]
		}
		if !regexp.MustCompile(`(?m)^    ` + strings.ToLower(rt.Method) + `:`).MatchString(rest) {
			t.Errorf("%s %s: method not in the contract", rt.Method, rt.Path)
		}
		if rt.Path != "/me" && !strings.Contains(rest, "tags: [admin]") {
			t.Errorf("%s %s: not an admin operation", rt.Method, rt.Path)
		}
	}
}

var upstreamShape = regexp.MustCompile(`^/v1/(me|admin(/[a-z0-9-]{1,64}){1,4})$`)

// FuzzMatch: whatever the input, a match yields an upstream path under
// /v1/admin (or /v1/me) built only of safe segments, a query that re-parses
// to itself, and the same result when matched again.
func FuzzMatch(f *testing.F) {
	for _, rt := range Routes {
		f.Add(rt.Method, strings.NewReplacer("{label}", "alice", "{hex}", hexA).Replace(rt.Path), "")
	}
	f.Add("GET", "/admin/audit", "q=x&limit=5&cursor=AbC")
	f.Add("GET", "/admin/%2e%2e/me", "")
	f.Add("GET", "/admin/accounts/a/../../me", "a=1&a=2")
	f.Fuzz(func(t *testing.T, method, path, query string) {
		rt, up, q, res := match(method, path, query)
		if res != matched {
			if up != "" || q != "" {
				t.Fatal("upstream target without a match")
			}
			return
		}
		if rt.Method != method {
			t.Fatalf("method %q matched route %s", method, rt.Method)
		}
		if !upstreamShape.MatchString(up) || strings.Contains(up, "..") {
			t.Fatalf("unsafe upstream path %q from %q", up, path)
		}
		if up != "/v1"+path {
			t.Fatalf("upstream %q is not /v1 + %q", up, path)
		}
		v, e := url.ParseQuery(q)
		if e != nil || v.Encode() != q {
			t.Fatalf("query %q does not round-trip", q)
		}
		for k, vals := range v {
			if _, ok := rt.Query[k]; !ok || len(vals) != 1 {
				t.Fatalf("query key %q not allowed", k)
			}
		}
		rt2, up2, q2, res2 := match(method, strings.TrimPrefix(up, "/v1"), q)
		if res2 != matched || rt2 != rt || up2 != up || q2 != q {
			t.Fatal("match is not idempotent")
		}
	})
}
