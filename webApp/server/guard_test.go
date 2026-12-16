package console

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

var goodID = strings.Repeat("A", 40) + "a_-"

func TestSessionCookieParsing(t *testing.T) {
	n := CookieName
	for _, tc := range []struct {
		name    string
		headers []string
		want    string
		ok      bool
	}{
		{"single", []string{n + "=" + goodID}, goodID, true},
		{"among others", []string{"a=b; " + n + "=" + goodID + "; c=d"}, goodID, true},
		{"second header", []string{"a=b", n + "=" + goodID}, goodID, true},
		{"trailing space", []string{n + "=" + goodID + " "}, goodID, true},
		{"absent", []string{"a=b"}, "", false},
		{"no header", nil, "", false},
		{"duplicate same line", []string{n + "=" + goodID + "; " + n + "=" + goodID}, "", false},
		{"duplicate across headers", []string{n + "=" + goodID, n + "=" + goodID}, "", false},
		{"tossed second value", []string{n + "=" + goodID + "; " + n + "=" + strings.Repeat("B", 43)}, "", false},
		{"quoted", []string{n + `="` + goodID + `"`}, "", false},
		{"short", []string{n + "=" + goodID[:42]}, "", false},
		{"long", []string{n + "=" + goodID + "A"}, "", false},
		{"bad char", []string{n + "=" + goodID[:42] + "+"}, "", false},
		{"space before equals", []string{n + " =" + goodID}, "", false},
		{"prefix name", []string{"x" + n + "=" + goodID}, "", false},
		{"lowercase name", []string{strings.ToLower(n) + "=" + goodID}, "", false},
		{"unprefixed name", []string{"neptone-console=" + goodID}, "", false},
		{"empty value", []string{n + "="}, "", false},
		{"oversized header", []string{strings.Repeat("x", 9000) + "; " + n + "=" + goodID}, "", false},
	} {
		h := http.Header{}
		for _, v := range tc.headers {
			h.Add("Cookie", v)
		}
		got, ok := SessionCookie(h)
		if ok != tc.ok || got != tc.want {
			t.Errorf("%s: got %q %v", tc.name, got, ok)
		}
	}
}

func FuzzSessionCookie(f *testing.F) {
	f.Add(CookieName + "=" + goodID)
	f.Add("a=b; " + CookieName + "=" + goodID + "; " + CookieName + "=x")
	f.Add(CookieName + "=\"" + goodID + "\"")
	f.Add(";;;=;" + CookieName)
	f.Fuzz(func(t *testing.T, line string) {
		h := http.Header{"Cookie": {line}}
		v, ok := SessionCookie(h)
		if !ok {
			if v != "" {
				t.Fatal("value without ok")
			}
			return
		}
		if !validSessionID(v) {
			t.Fatalf("invalid id accepted: %q", v)
		}
		named := 0
		for part := range strings.SplitSeq(line, ";") {
			if name, _, ok := strings.Cut(strings.TrimLeft(part, " \t"), "="); ok && strings.TrimRight(name, " \t") == CookieName {
				named++
			}
		}
		if named != 1 {
			t.Fatalf("accepted with %d cookies of that name: %q", named, line)
		}
		if !strings.Contains(line, CookieName+"="+v) {
			t.Fatalf("value %q not adjacent to the name in %q", v, line)
		}
	})
}

func TestParseOrigins(t *testing.T) {
	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"https://localhost:18445", true},
		{"https://console.example.net", true},
		{"https://a:1, https://b:2", true},
		{"http://localhost:18445", false},
		{"https://localhost:18445/path", false},
		{"https://user@localhost", false},
		{"https://LOCALHOST", false},
		{"localhost:18445", false},
		{"", false},
		{"https://a:1,", false},
	} {
		if _, ok := ParseOrigins(tc.in); ok != tc.ok {
			t.Errorf("%q: %v", tc.in, ok)
		}
	}
	o, _ := ParseOrigins("https://localhost:18445")
	if !o.Host("localhost:18445") || !o.Host("LOCALHOST:18445") || o.Host("localhost") || o.Host("evil.example:18445") || o.Host("localhost:18445.evil") {
		t.Error("Host matching")
	}
}

// TestUnsafeGuardMatrix covers every combination of Fetch Metadata, Origin
// and CSRF token for a state-changing request.
func TestUnsafeGuardMatrix(t *testing.T) {
	o, _ := ParseOrigins("https://localhost:18445")
	const token = "tok-0123456789"
	sites := map[string]bool{"": true, "same-origin": true, "same-site": false, "cross-site": false, "none": false, "SAME-ORIGIN": false}
	origins := map[string]bool{"": false, "https://localhost:18445": true, "https://localhost:18446": false, "http://localhost:18445": false, "null": false, "https://localhost:18445/": false, "https://evil.example": false}
	tokens := map[string]bool{"": false, token: true, token + "x": false, "TOK-0123456789": false}
	for site, siteOK := range sites {
		for origin, originOK := range origins {
			for tok, tokOK := range tokens {
				r := httptest.NewRequest("POST", "https://localhost:18445/api/admin/accounts", nil)
				if site != "" {
					r.Header.Set("Sec-Fetch-Site", site)
				}
				if origin != "" {
					r.Header.Set("Origin", origin)
				}
				if tok != "" {
					r.Header.Set(CSRFHeader, tok)
				}
				got := o.checkUnsafe(r, token, true)
				want := ""
				switch {
				case !siteOK:
					want = refuseCrossSite
				case !originOK:
					want = refuseOrigin
				case !tokOK:
					want = refuseCSRF
				}
				if got != want {
					t.Errorf("site=%q origin=%q token=%q: got %q want %q", site, origin, tok, got, want)
				}
			}
		}
	}
}

func TestUnsafeGuardDuplicatesAndEmptySession(t *testing.T) {
	o, _ := ParseOrigins("https://localhost:18445")
	base := func() *http.Request {
		r := httptest.NewRequest("POST", "/api/x", nil)
		r.Header.Set("Origin", "https://localhost:18445")
		r.Header.Set(CSRFHeader, "t")
		return r
	}
	r := base()
	r.Header.Add("Origin", "https://localhost:18445")
	if o.checkUnsafe(r, "t", true) != refuseOrigin {
		t.Error("two Origin headers accepted")
	}
	r = base()
	r.Header.Add(CSRFHeader, "t")
	if o.checkUnsafe(r, "t", true) != refuseCSRF {
		t.Error("two token headers accepted")
	}
	r = base()
	r.Header.Add("Sec-Fetch-Site", "same-origin")
	r.Header.Add("Sec-Fetch-Site", "same-origin")
	if o.checkUnsafe(r, "t", true) != refuseCrossSite {
		t.Error("two Sec-Fetch-Site headers accepted")
	}
	// No session means no token can match, even an empty header.
	r = base()
	r.Header.Set(CSRFHeader, "")
	if o.checkUnsafe(r, "", true) != refuseCSRF {
		t.Error("empty token matched empty session token")
	}
	// Sign-in needs no token but still needs the Origin.
	r = httptest.NewRequest("POST", "/auth/signin", nil)
	if o.checkUnsafe(r, "", false) != refuseOrigin {
		t.Error("sign-in without Origin accepted")
	}
}

func TestSafeGuard(t *testing.T) {
	o, _ := ParseOrigins("https://localhost:18445")
	for _, tc := range []struct {
		site, origin, want string
	}{
		{"", "", ""},
		{"same-origin", "", ""},
		{"none", "", ""},
		{"same-origin", "https://localhost:18445", ""},
		{"cross-site", "", refuseCrossSite},
		{"same-site", "", refuseCrossSite},
		{"same-origin", "https://evil.example", refuseOrigin},
		{"", "null", refuseOrigin},
	} {
		r := httptest.NewRequest("GET", "/api/admin/status", nil)
		if tc.site != "" {
			r.Header.Set("Sec-Fetch-Site", tc.site)
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		if got := o.checkSafe(r); got != tc.want {
			t.Errorf("%+v: got %q", tc, got)
		}
	}
}
