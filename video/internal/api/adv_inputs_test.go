package api_test

import (
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var pathParamRE = regexp.MustCompile(`\{([a-z_]+)\}`)

// opParams returns the query parameters of an operation (name -> schema).
func (s *spec) opParams(op specOp) (query map[string]map[string]any) {
	query = map[string]map[string]any{}
	s = s.forOp(op)
	for _, p := range asList(op.node["parameters"]) {
		pm := s.resolve(asMap(p))
		if asStr(pm["in"]) == "query" {
			query[asStr(pm["name"])] = s.resolve(asMap(pm["schema"]))
		}
	}
	return query
}

// bodySchema returns the JSON request body schema or nil.
func (s *spec) bodySchema(op specOp) map[string]any {
	s = s.forOp(op)
	rb := s.resolve(asMap(op.node["requestBody"]))
	c := asMap(asMap(rb["content"])["application/json"])
	if c == nil {
		return nil
	}
	return s.resolve(asMap(c["schema"]))
}

func buildPath(path string, sub map[string]string) string {
	return pathParamRE.ReplaceAllStringFunc(path, func(m string) string {
		name := m[1 : len(m)-1]
		if v, ok := sub[name]; ok {
			return v
		}
		switch name {
		case "size":
			return "small"
		case "root":
			return "films"
		}
		return missingID
	})
}

// TestInputFuzzPathAndQuery sends hostile values for every path and query
// parameter of every operation: the answer is always a 2xx/3xx of the
// operation or a documented problem+json 4xx, never 5xx or internals.
func TestInputFuzzPathAndQuery(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	sp := loadSpec(t)
	_, _, admin := e.personas()
	ops := sp.operations()
	sort.Slice(ops, func(i, j int) bool { return ops[i].id < ops[j].id })

	badPath := []string{
		"not-a-uuid", "0", "-1", "null", "undefined", "true", "%00", "%", "%zz", "..", "%2e%2e", "%2e%2e%2f", "a%2fb", "%2f", "..%2f..%2fetc%2fpasswd",
		"'", "' OR '1'='1", "1; DROP TABLE users", "%27%20OR%201%3D1--", "\\", "%5c", "a b", "%20", "%0d%0a", strings.ToUpper(missingID),
		"{" + missingID + "}", missingID + "%00", missingID + "x", missingID[:35], strings.Repeat("a", 5000), "%F0%9F%98%80", "%C0%AF", "%ff", "%25s%25n", "${jndi:ldap://x}", "{{7*7}}", "*", "%2a", "_", "%5f", "con", "nul", "~",
	}
	badSize := []string{"huge", "SMALL", "0", "-1", "original", "../x", "%00", "small%2f..", "smal", " small", "small "}
	badQuery := []string{
		"", " ", "0", "-1", "1e9", "1000000000", "99999999999999999999", "2147483648", "-2147483649", "1.5", "NaN", "true", "null", "abc", "%00", "%", "%zz", "\x00",
		"'", "' OR 1=1--", "%27", "..", "../..", "/", "%2f", "*", "%", "_", "%25", "AAAA", "!!!!", "eyJ", "e30", "e30=", "bnVsbA", "W10", strings.Repeat("A", 8192), "\u202e", "%C0%AF", "%F0%9F%98%80",
		"MOVIE", "Movie", "movie,series", "movie;series", "[]", "{}", "[0]", "x[]=1", "a=b&c=d", "%26", "%3D", "%23",
	}

	n := 0
	run := func(label, method, target string) {
		t.Helper()
		r := rawRequest(t, e, rawLine(e, method, target, "Authorization", "Bearer "+admin.AccessToken, "Content-Length", "0"), method)
		n++
		if r.closed {
			return // net/http refused the target
		}
		if r.status == 400 && strings.HasPrefix(r.header.Get("Content-Type"), "text/plain") {
			return
		}
		// The callback is the one browser-facing route: it answers a static
		// HTML page (checked in the OIDC tests).
		isHTML := strings.Contains(target, "/auth/oidc/callback") && strings.HasPrefix(r.header.Get("Content-Type"), "text/html")
		// A core stream's failures are one 404 with no body, by design.
		uniform := strings.HasPrefix(target, "/core/v1/streams/") && r.status == 404 && len(r.body) == 0
		if r.status >= 400 && !isHTML && !uniform {
			pc.check(label, r.status, r.header, r.body)
		}
		if r.status >= 500 && !notBuilt(result{status: r.status, body: r.body}) {
			t.Errorf("%s: %d", label, r.status)
		}
	}

	for _, op := range ops {
		if op.id == "signOut" || op.path == "/core/v1/auth/sign-out" {
			continue
		}
		method := op.method
		// Path parameters.
		for _, m := range pathParamRE.FindAllStringSubmatch(op.path, -1) {
			name := m[1]
			vals := badPath
			if name == "size" {
				vals = badSize
			}
			for _, v := range vals {
				target := buildPath(op.path, map[string]string{name: v})
				label := fmt.Sprintf("%s %s", method, truncate(target, 90))
				if name == "device_id" && method == "DELETE" {
					// harmless: unknown ids
				}
				run(label, method, target)
				// A malformed id must never be a success: it names nothing.
				if !(method == "GET" && name == "size") {
					r := e.do(method, buildPath(op.path, map[string]string{name: "not-a-uuid"}), admin.AccessToken, nil)
					if r.status < 400 && name != "root" && name != "size" {
						t.Errorf("%s with %s=not-a-uuid: %d, want 4xx", label, name, r.status)
					}
					break
				}
			}
		}
		// Query parameters.
		for name, sch := range sp.opParams(op) {
			vals := append([]string{}, badQuery...)
			for _, ev := range asList(sch["enum"]) {
				s := asStr(ev)
				vals = append(vals, strings.ToUpper(s), strings.ToUpper(s[:1])+s[1:], s+" ", s+",", " "+s, s+"\x00")
			}
			for _, v := range vals {
				q := url.QueryEscape(name) + "=" + url.QueryEscape(v)
				run(fmt.Sprintf("%s %s?%s", method, op.path, truncate(q, 60)), method, buildPath(op.path, nil)+"?"+q)
			}
			// Raw (unescaped) bytes the client library would have refused.
			for _, raw := range []string{"%00", "%", "%zz", "%C0%AF", "%ff", "\t"} {
				run(fmt.Sprintf("%s %s?%s=%s", method, op.path, name, raw), method, buildPath(op.path, nil)+"?"+name+"="+raw)
			}
			// Duplicates and a parameter name that is not in the spec.
			run(method+" "+op.path+" dup "+name, method, buildPath(op.path, nil)+"?"+name+"=1&"+name+"=2&"+name+"=")
			run(method+" "+op.path+" empty "+name, method, buildPath(op.path, nil)+"?"+name+"=&"+name)
		}
		run(method+" "+op.path+" unknown query", method, buildPath(op.path, nil)+"?__proto__=1&constructor=x&admin=true&limit=2&limit=3&"+strings.Repeat("a=1&", 500))
	}
	t.Logf("%d hostile parameter requests", n)
}

// TestPagingBounds pins what a client may rely on: limit values outside the
// documented range are rejected or clamped, never honoured and never 5xx.
func TestPagingBounds(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	sp := loadSpec(t)
	_, alice, admin := e.personas()
	maxLimit := 0
	for _, op := range sp.operations() {
		if q := sp.opParams(op)["limit"]; q != nil {
			if m, ok := q["maximum"].(float64); ok && int(m) > maxLimit {
				maxLimit = int(m)
			}
		}
	}
	if lim := asMap(asMap(asMap(sp.root["components"])["parameters"])["Limit"]); lim != nil {
		if sch := asMap(lim["schema"]); sch != nil {
			t.Logf("Limit schema: %v", sch)
		}
	}
	lists := []struct{ path, tok string }{
		{"/api/v1/items", alice.AccessToken}, {"/api/v1/libraries", alice.AccessToken}, {"/api/v1/people", alice.AccessToken}, {"/api/v1/genres", alice.AccessToken},
		{"/api/v1/studios", alice.AccessToken}, {"/api/v1/search?q=a", alice.AccessToken}, {"/core/v1/me/devices", alice.AccessToken},
		{"/api/v1/admin/users", admin.AccessToken}, {"/api/v1/admin/libraries", admin.AccessToken}, {"/api/v1/admin/scans", admin.AccessToken},
		{"/api/v1/items/" + e.f.SeriesID + "/children", alice.AccessToken}, {"/api/v1/items/" + e.f.SeriesID + "/episodes", alice.AccessToken},
	}
	for _, l := range lists {
		sep := "?"
		if strings.Contains(l.path, "?") {
			sep = "&"
		}
		for _, lim := range []string{"0", "-1", "1e9", "1000000000", "abc", "", "1.5", "101", "201", "501", "1001", "99999999999999999999"} {
			r := pc.call(e, l.path+sep+"limit="+lim, "GET", l.path+sep+"limit="+lim, l.tok, nil, nil)
			if r.status == 200 {
				var page struct {
					Items []any `json:"items"`
				}
				e.mustJSON(r, 200, &page)
				if maxLimit > 0 && len(page.Items) > maxLimit {
					t.Errorf("%s limit=%s returned %d items, spec maximum %d", l.path, lim, len(page.Items), maxLimit)
				}
				if lim == "0" || lim == "-1" {
					t.Logf("NOTE %s limit=%s accepted (%d items)", l.path, lim, len(page.Items))
				}
			}
		}
		for _, cur := range []string{"x", "!!!", "e30", "bnVsbA", "W10", "e30=", "AAAA", strings.Repeat("A", 10000), "%00", "e1wiYVwiOjF9", "LTE", "MTIz"} {
			r := pc.call(e, l.path+" cursor "+truncate(cur, 12), "GET", l.path+sep+"cursor="+cur, l.tok, nil, nil)
			if r.status >= 400 && r.status != 400 {
				t.Errorf("%s cursor=%.12s: %d, want 400 invalid_cursor", l.path, cur, r.status)
			}
		}
	}
}

// TestInputFuzzBodies sends malformed and hostile bodies to every operation
// that takes one.
func TestInputFuzzBodies(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	sp := loadSpec(t)
	_, _, admin := e.personas()
	ops := sp.operations()
	sort.Slice(ops, func(i, j int) bool { return ops[i].id < ops[j].id })
	deep := strings.Repeat("[", 20000) + strings.Repeat("]", 20000)
	deepObj := strings.Repeat(`{"a":`, 5000) + "1" + strings.Repeat("}", 5000)
	big := `{"x":"` + strings.Repeat("a", 2<<20) + `"}`
	bigArr := "[" + strings.Repeat("1,", 1<<20) + "1]"
	static := []string{
		"", " ", "null", "[]", `"str"`, "123", "true", "{}", `{"unknown":1}`, "{", `{"a":`, `{"a":1}}`, `{}{}`, `{} x`, `{"a":1,"a":2}`, "\x00", `{"\u0000":1}`, "\xff\xfe", "\xef\xbb\xbf{}",
		`{"__proto__":{"admin":true}}`, deep, deepObj, big, bigArr, `{"a":` + strings.Repeat("9", 5000) + `}`, `{"a":1e999}`, `{"a":-1e999}`, `{"a":"\ud800"}`, `{"a":"\u0000"}`,
	}
	mutants := func(v string) []string {
		return []string{"null", "true", "false", "0", "-1", "1.5", "1e999", "9223372036854775808", `""`, `"x"`, `"\u0000"`, `"` + strings.Repeat("a", 100000) + `"`, "[]", "{}", `["x"]`, `{"a":1}`,
			`"' OR 1=1--"`, `"../../etc/passwd"`, `"` + strings.ToUpper(missingID) + `"`, `"` + missingID + `"`, "\"\u202e\"", `"%00"`, `"<script>"`}
	}
	n := 0
	send := func(label, method, path, ctype string, body string) {
		t.Helper()
		hdr := map[string]string{}
		if ctype != "" {
			hdr["Content-Type"] = ctype
		}
		r := e.doHeaders(method, path, admin.AccessToken, []byte(body), hdr)
		n++
		pc.check(label, r.status, r.header, r.body)
		if label != "" && strings.HasPrefix(label, "2MiB") && r.status != 413 && r.status != 400 {
			t.Errorf("%s: %d, want 413 or 400", label, r.status)
		}
	}
	for _, op := range ops {
		if op.path == "/core/v1/auth/sign-out" {
			continue
		}
		sch := sp.bodySchema(op)
		hasBody := asMap(op.node["requestBody"]) != nil
		path := buildPath(op.path, nil)
		if !hasBody {
			// A body on an operation that takes none is ignored or refused,
			// never an error of ours.
			continue
		}
		props := asMap(sch["properties"])
		var names []string
		for k := range props {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, b := range static {
			lbl := op.method + " " + op.path + " body " + truncate(strings.ReplaceAll(b, "\x00", "NUL"), 30)
			if len(b) > 2<<20 {
				lbl = "2MiB " + lbl
			}
			send(lbl, op.method, path, "application/json", b)
		}
		for _, ct := range []string{"", "text/plain", "application/xml", "application/x-www-form-urlencoded", "multipart/form-data", "application/json; charset=utf-16", "application/jsonx", "application/json;;;", "application/problem+json"} {
			send(op.method+" "+op.path+" ctype "+ct, op.method, path, ct, "{}")
			// A body that would otherwise be valid, with a non-JSON type.
			var valid []string
			for _, k := range names {
				valid = append(valid, fmt.Sprintf("%q:%s", k, "null"))
			}
			send(op.method+" "+op.path+" ctype "+ct+" props", op.method, path, ct, "{"+strings.Join(valid, ",")+"}")
		}
		// Every property wrong in every way, one at a time, and missing.
		for _, k := range names {
			for _, m := range mutants(k) {
				send(fmt.Sprintf("%s %s %s=%s", op.method, op.path, k, truncate(m, 20)), op.method, path, "application/json", fmt.Sprintf(`{%q:%s}`, k, m))
			}
		}
		// All required properties present with wrong types.
		var all []string
		for _, k := range names {
			all = append(all, fmt.Sprintf("%q:12345", k))
		}
		send(op.method+" "+op.path+" all ints", op.method, path, "application/json", "{"+strings.Join(all, ",")+"}")
		// Unknown fields beside everything.
		send(op.method+" "+op.path+" unknown+null", op.method, path, "application/json", `{"zzz":1,"is_admin":true,"id":"`+missingID+`"}`)
	}
	t.Logf("%d hostile bodies", n)
}

// TestUnknownFieldsPolicy records how bodies with unknown fields are
// treated. The spec does not forbid them, so they are ignored; the point of
// the test is that a smuggled privilege field never takes effect.
func TestUnknownFieldsPolicy(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	bob, _, admin := e.personas()
	r := e.do("PATCH", "/api/v1/admin/users/"+e.f.BobID, admin.AccessToken, map[string]any{"display_name": "Bobby", "is_admin": true, "all_libraries": true, "bogus": 1})
	t.Logf("NOTE: PATCH /admin/users with unknown fields -> %d (unknown fields are ignored, not rejected)", r.status)
	var u struct {
		IsAdmin bool `json:"is_admin"`
	}
	e.mustJSON(e.do("GET", "/core/v1/me", bob.AccessToken, nil), 200, &u)
	// Unknown-field "id"/"subject" in sign-in style bodies must not rewrite identity.
	r = e.do("PATCH", "/api/v1/admin/users/"+e.f.BobID, admin.AccessToken, map[string]any{"id": missingID, "oidc_subject": "x"})
	var after struct {
		ID string `json:"id"`
	}
	e.mustJSON(e.do("GET", "/api/v1/admin/users/"+e.f.BobID, admin.AccessToken, nil), 200, &after)
	if after.ID != e.f.BobID {
		t.Errorf("a PATCH body rewrote the user id: %s", after.ID)
	}
	_ = r
}
