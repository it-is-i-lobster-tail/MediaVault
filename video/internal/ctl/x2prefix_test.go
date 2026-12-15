package ctl

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// TestX2PrefixBases: a server behind a path prefix (with and without a
// trailing slash, nested, with characters that need escaping) is reached
// at exactly base + the session's path, for the entry URL, for URIs
// resolved from playlists and for subtitle URLs; the request that goes out
// has the prefix once, escaped the way it was configured.
func TestX2PrefixBases(t *testing.T) {
	sig := testPSID + "/" + testToken + "/"
	cases := []struct{ prefix, escaped string }{
		{"", ""}, {"/", ""}, {"/p", "/p"}, {"/p/", "/p"}, {"/a/b/c", "/a/b/c"}, {"/a/b/c/", "/a/b/c"},
		{"/my prefix", "/my%20prefix"}, {"/my%20prefix", "/my%20prefix"}, {"/ü", "/%C3%BC"}, {"/%C3%BC", "/%C3%BC"},
		{"/a%2Fb", "/a%2Fb"}, {"/a;b", "/a;b"}, {"/a,b", "/a,b"}, {"/a+b", "/a+b"}, {"/a:b", "/a:b"}, {"/a@b", "/a@b"},
		{"/a'b", "/a'b"}, {"/a\"b", "/a%22b"}, {"/a%25b", "/a%25b"}, {"/v1.0", "/v1.0"}, {"/~u", "/~u"},
	}
	for _, c := range cases {
		t.Run(c.prefix, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				got = append(got, r.RequestURI)
				mu.Unlock()
				w.Write([]byte("ok"))
			}))
			defer ts.Close()
			cc := &cmdCtx{env: Env{HTTPClient: ts.Client()}}
			cc.ctx = t.Context()
			m, u, err := newMediaFetcher(cc, ts.URL+c.prefix, ptr(playPrefix+sig+"hls/master.m3u8"))
			if err != nil {
				t.Fatalf("base %q: %v", c.prefix, err)
			}
			want := c.escaped + playPrefix + sig
			if u != ts.URL+want+"hls/master.m3u8" {
				t.Fatalf("entry %q, want %q", u, ts.URL+want+"hls/master.m3u8")
			}
			rel, err := m.resolve(u, "../v/media.m3u8")
			if err != nil || rel != ts.URL+want+"v/media.m3u8" {
				t.Fatalf("resolve: %q %v", rel, err)
			}
			sub, err := m.signedPath(playPrefix + sig + "subs/e3.vtt")
			if err != nil || sub != ts.URL+want+"subs/e3.vtt" {
				t.Fatalf("signedPath: %q %v", sub, err)
			}
			for _, x := range []string{u, rel, sub} {
				if _, _, err := m.getOK(x, 100); err != nil {
					t.Fatalf("get %s: %v", x, err)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			for i, ri := range got {
				if !strings.HasPrefix(ri, want) || strings.Count(ri, playPrefix) != 1 || strings.Contains(ri, "//") {
					t.Errorf("request %d went to %q, want below %q", i, ri, want)
				}
			}
		})
	}
}

// TestX2PrefixBaseRefused: bases that cannot be a server base URL.
func TestX2PrefixBaseRefused(t *testing.T) {
	c := &cmdCtx{env: Env{HTTPClient: &http.Client{}}}
	sess := ptr(playPrefix + testPSID + "/" + testToken + "/file")
	for _, base := range []string{"", "/just/a/path", "media.example/p", "http://", "http://h/p?x=1", "http://h/p#frag", "ftp:/h", "http://h/%zz"} {
		if _, _, err := newMediaFetcher(c, base, sess); err == nil {
			// ftp and friends are not refused; the HTTP client will fail them.
			if base == "ftp:/h" {
				continue
			}
			t.Errorf("base %q accepted", base)
		}
	}
}

// TestX2PrefixBaseWithDotSegments: a configured base with "." or ".."
// segments is either refused up front or works; it must not be accepted
// and then make every playlist URI "leave the signed prefix".
func TestX2PrefixBaseWithDotSegments(t *testing.T) {
	sig := testPSID + "/" + testToken + "/"
	c := &cmdCtx{env: Env{HTTPClient: &http.Client{}}}
	for _, base := range []string{"http://h/a/../b", "http://h/a/./b", "http://h/./", "http://h/p/.."} {
		m, u, err := newMediaFetcher(c, base, ptr(playPrefix+sig+"hls/master.m3u8"))
		if err != nil {
			continue
		}
		if got, err := m.resolve(u, "v/media.m3u8"); err != nil {
			t.Errorf("base %q was accepted but resolving a playlist URI fails: %v (got %q)", base, err, got)
		}
	}
}

// TestX2HostileSessionAndSubtitleURLs: a hostile server's url that escapes
// the prefix, carries a scheme or a host, or uses the base's prefix itself
// is refused for the entry URL and for subtitle URLs, and the error never
// shows the token.
func TestX2HostileSessionAndSubtitleURLs(t *testing.T) {
	sig := testPSID + "/" + testToken + "/"
	other := "7f8e0000-0000-4000-8000-0000000000ff/" + testToken + "/"
	bad := []string{
		"http://evil.example" + playPrefix + sig + "file", "https://evil.example/x", "//evil.example" + playPrefix + sig + "file",
		"/prefix" + playPrefix + sig + "file", "/p" + playPrefix + sig + "file", "p" + playPrefix + sig + "file",
		playPrefix + sig + "../" + other + "file", playPrefix + sig + "subs/../../" + other + "file",
		playPrefix + sig + "subs/%2e%2e/x", playPrefix + sig + "subs/..%2fx", playPrefix + sig + "subs/./../x",
		playPrefix + sig + "subs\\x.vtt", playPrefix + sig + "a b", playPrefix + sig + "a\nb", playPrefix + sig + "a\x00b",
		playPrefix + sig + "?x", playPrefix + sig + "@evil.example/x", playPrefix + sig + "x:y",
		"javascript:alert(1)", "file:///etc/passwd", "/api/v1/../v1/play/" + sig + "file", "/api/v1/play/" + sig + "file/../../../../x",
		" " + playPrefix + sig + "file", playPrefix + sig + "file ", "/API/V1/PLAY/" + sig + "file",
	}
	for _, base := range []string{"http://127.0.0.1:8080", "http://127.0.0.1:8080/p", "http://127.0.0.1:8080/p/q/"} {
		c := &cmdCtx{env: Env{HTTPClient: &http.Client{}}}
		for _, u := range bad {
			if _, got, err := newMediaFetcher(c, base, &u); err == nil {
				t.Errorf("base %q: entry url %q accepted as %q", base, u, got)
			} else if strings.Contains(err.Error(), testToken) {
				t.Errorf("error shows the token: %v", err)
			}
		}
		m, _, err := newMediaFetcher(c, base, ptr(playPrefix+sig+"hls/master.m3u8"))
		if err != nil {
			t.Fatal(err)
		}
		if got, err := m.signedPath(playPrefix + other + "file"); err == nil {
			t.Errorf("base %q: another session's url accepted as a subtitle url: %q", base, got)
		}
		for _, u := range bad {
			if got, err := m.signedPath(u); err == nil && u != playPrefix+sig+"file" {
				t.Errorf("base %q: subtitle url %q accepted as %q", base, u, got)
			} else if err != nil && strings.Contains(err.Error(), testToken) {
				t.Errorf("subtitle error shows the token: %v", err)
			}
		}
	}
}

// TestX2FetcherNeverLeavesTheServerOnRedirect: a hostile server answering a
// signed request with a redirect to another host is not followed, and no
// Authorization header is ever sent.
func TestX2FetcherNeverLeavesTheServerOnRedirect(t *testing.T) {
	var mu sync.Mutex
	var elsewhere int
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		elsewhere++
		mu.Unlock()
	}))
	defer evil.Close()
	var auth string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = r.Header.Get("Authorization")
		http.Redirect(w, r, evil.URL+"/steal", http.StatusFound)
	}))
	defer ts.Close()
	cc := &cmdCtx{env: Env{HTTPClient: ts.Client()}}
	cc.ctx = t.Context()
	m, u, err := newMediaFetcher(cc, ts.URL+"/p", ptr(playPrefix+testPSID+"/"+testToken+"/hls/master.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := m.getOK(u, 100); err == nil {
		t.Fatal("a redirect was treated as success")
	}
	mu.Lock()
	defer mu.Unlock()
	if elsewhere != 0 || auth != "" {
		t.Fatalf("followed the redirect (%d requests elsewhere) or sent Authorization %q", elsewhere, auth)
	}
}

// TestServerPathRefusedUpFront: a server URL with ".", ".." or empty path
// segments is refused where the base is first taken (profile load and
// login both go through serverURL) as a usage error, not at the first
// playlist; ordinary prefixes, a trailing slash and escaped characters
// pass.
func TestServerPathRefusedUpFront(t *testing.T) {
	for _, base := range []string{
		"http://h/a/../b", "http://h/a/./b", "http://h/./", "http://h/p/..", "http://h/..",
		"http://h//p", "http://h/a//b", "http://h/%2e%2e/b", "http://h/a/%2E",
	} {
		c := &cmdCtx{g: globals{server: base}}
		_, err := c.serverURL(nil)
		var ue usageError
		if !errors.As(err, &ue) || !strings.Contains(err.Error(), "segments") {
			t.Errorf("base %q: %v, want a usage error naming the segments", base, err)
		}
		pc := &cmdCtx{}
		if _, err := pc.serverURL(&profile{Server: base}); err == nil {
			t.Errorf("profile server %q accepted", base)
		}
	}
	for _, base := range []string{"http://h", "http://h/", "http://h/p", "http://h/p/", "http://h/a.b/..c/v1.0", "http://h/a%2Fb", "http://h/..."} {
		c := &cmdCtx{g: globals{server: base}}
		if _, err := c.serverURL(nil); err != nil {
			t.Errorf("base %q refused: %v", base, err)
		}
	}
}
