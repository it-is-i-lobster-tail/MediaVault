package ctl

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	testPSID  = "7f8e0000-0000-4000-8000-000000000001"
	testToken = "AAAAAGZ0bWVzaWduYXR1cmUtc2lnbmF0dXJlLXNpZ25hdHVyZS1zaWduYQ"
)

func testFetcher(t *testing.T, resource string) (*mediaFetcher, string) {
	t.Helper()
	c := &cmdCtx{env: Env{HTTPClient: &http.Client{}}}
	m, u, err := newMediaFetcher(c, "http://127.0.0.1:8080/", ptr(playPrefix+testPSID+"/"+testToken+"/"+resource))
	if err != nil {
		t.Fatal(err)
	}
	return m, u
}

func TestNewMediaFetcherRefuses(t *testing.T) {
	c := &cmdCtx{env: Env{HTTPClient: &http.Client{}}}
	sig := testPSID + "/" + testToken + "/"
	for _, u := range []string{
		"",
		"http://evil.example" + playPrefix + sig + "file", // a full URL with a host
		"//evil.example" + playPrefix + sig + "file",
		"/api/v1/items/x",
		playPrefix + sig,                                 // no resource
		playPrefix + testPSID + "/" + testToken,          // no resource at all
		playPrefix + "not-a-uuid/" + testToken + "/file", // id is not a UUID
		playPrefix + testPSID + "/short/file",            // token too short
		playPrefix + testPSID + "/" + testToken + "x=/file",
		playPrefix + sig + "file?x=1",
		playPrefix + sig + "file#x",
		playPrefix + sig + "../../other/file",
		playPrefix + sig + "a%2e%2e/file",
		playPrefix + sig + `a\b`,
		playPrefix + sig + "hls//master.m3u8",
	} {
		if _, _, err := newMediaFetcher(c, "http://127.0.0.1:8080", &u); err == nil {
			t.Errorf("accepted session url %q", u)
		} else if strings.Contains(err.Error(), testToken) {
			t.Errorf("error shows the signature: %v", err)
		}
	}
	if _, _, err := newMediaFetcher(c, "not a url", ptr(playPrefix+sig+"file")); err == nil {
		t.Error("accepted a relative server URL")
	}
	if _, _, err := newMediaFetcher(c, "http://127.0.0.1:8080", nil); err == nil {
		t.Error("accepted an ended session (no url)")
	}
}

// TestMediaFetcherUnderPrefix: a server mounted below a path prefix gets
// the play session's url appended to its whole base URL.
func TestMediaFetcherUnderPrefix(t *testing.T) {
	c := &cmdCtx{env: Env{HTTPClient: &http.Client{}}}
	sig := testPSID + "/" + testToken + "/"
	for _, base := range []string{"https://media.example/mediavault", "https://media.example/mediavault/"} {
		m, u, err := newMediaFetcher(c, base, ptr(playPrefix+sig+"hls/master.m3u8"))
		if err != nil {
			t.Fatal(err)
		}
		want := "https://media.example/mediavault" + playPrefix + sig
		if u != want+"hls/master.m3u8" || m.prefix != want {
			t.Fatalf("base %q: url %q prefix %q", base, u, m.prefix)
		}
		if got, err := m.resolve(u, "v/media.m3u8"); err != nil || got != want+"hls/v/media.m3u8" {
			t.Fatalf("resolve under the prefix: %q %v", got, err)
		}
		if got, err := m.signedPath(playPrefix + sig + "subs/e2.vtt"); err != nil || got != want+"subs/e2.vtt" {
			t.Fatalf("signedPath under the prefix: %q %v", got, err)
		}
	}
}

func TestResolveOnlyRelativeUnderPrefix(t *testing.T) {
	m, master := testFetcher(t, "hls/master.m3u8")
	base := "http://127.0.0.1:8080" + playPrefix + testPSID + "/" + testToken + "/"
	if master != base+"hls/master.m3u8" || m.prefix != base {
		t.Fatalf("master %q prefix %q", master, m.prefix)
	}
	sub := base + "hls/se2/media.m3u8"
	good := map[[2]string]string{
		{master, "v/media.m3u8"}:                  base + "hls/v/media.m3u8",
		{master, "a1/media.m3u8"}:                 base + "hls/a1/media.m3u8",
		{base + "hls/v/media.m3u8", "0.m4s"}:      base + "hls/v/0.m4s",
		{base + "hls/v/media.m3u8", "./init.mp4"}: base + "hls/v/init.mp4",
		{sub, "../../subs/e2.vtt"}:                base + "subs/e2.vtt",
	}
	for in, want := range good {
		got, err := m.resolve(in[0], in[1])
		if err != nil || got != want {
			t.Errorf("resolve(%q, %q) = %q, %v; want %q", in[0], in[1], got, err, want)
		}
	}
	bad := []string{
		"",
		"http://evil.example/x.m4s",
		"https://127.0.0.1:8080" + playPrefix + testPSID + "/" + testToken + "/hls/v/0.m4s", // absolute, even to the right place
		"//evil.example/x",
		"/api/v1/play/" + testPSID + "/" + testToken + "/hls/v/0.m4s", // absolute path
		"/etc/passwd",
		"../../../x", // climbs out of the signature
		"../../../" + testPSID + "/other-token-0123456789/file",
		"../../../../items/x",
		"v/media.m3u8?token=x",
		"v/media.m3u8#frag",
		"%2e%2e/%2e%2e/%2e%2e/x",
		`..\..\x`,
		"javascript:alert(1)",
		"file:///etc/passwd",
		"data:text/plain,x",
		"v/\x00.m4s",
		"v/ media.m3u8",
		strings.Repeat("a/", 600) + "x",
		"../..", // the prefix itself
	}
	for _, ref := range bad {
		if got, err := m.resolve(master, ref); err == nil {
			t.Errorf("resolve(master, %q) = %q, want refusal", ref, got)
		}
	}
}

func TestSignedPath(t *testing.T) {
	m, _ := testFetcher(t, "file")
	pfx := playPrefix + testPSID + "/" + testToken + "/"
	if got, err := m.signedPath(pfx + "subs/x5.vtt"); err != nil || got != "http://127.0.0.1:8080"+pfx+"subs/x5.vtt" {
		t.Errorf("signedPath = %q, %v", got, err)
	}
	for _, p := range []string{
		"http://127.0.0.1:8080" + pfx + "subs/e1.vtt",
		playPrefix + testPSID + "/othertoken0123456789/subs/e1.vtt",
		playPrefix + "7f8e0000-0000-4000-8000-000000000002/" + testToken + "/subs/e1.vtt",
		pfx,
		pfx + "../x/subs/e1.vtt",
		pfx + "subs/e1.vtt?x",
		"subs/e1.vtt",
	} {
		if got, err := m.signedPath(p); err == nil {
			t.Errorf("signedPath(%q) = %q, want refusal", p, got)
		}
	}
}

func TestRedactPlayPath(t *testing.T) {
	p := playPrefix + testPSID + "/" + testToken + "/hls/v/3.m4s"
	got := redactPlayPath(p)
	if strings.Contains(got, testToken) || got != playPrefix+testPSID+"/[token]/hls/v/3.m4s" {
		t.Errorf("redactPlayPath = %q", got)
	}
	if redactPlayPath("/api/v1/items") != "/api/v1/items" {
		t.Error("redacted an ordinary path")
	}
}

func TestMediaGetRefusesOutsidePrefixAndAuthorization(t *testing.T) {
	m, u := testFetcher(t, "file")
	if _, _, err := m.get("GET", "http://127.0.0.1:8080/core/v1/me", nil, 10); err == nil {
		t.Error("fetched outside the prefix")
	}
	if _, _, err := m.get("GET", u, map[string]string{"authorization": "Bearer x"}, 10); err == nil {
		t.Error("sent an Authorization header to a signed URL")
	}
}

// TestDownloadFetchRetriesTimeouts: the download route may hold a request
// longer than the client's timeout; a download fetcher asks again, a
// bounded number of times, and a play session's fetcher does not.
func TestDownloadFetchRetriesTimeouts(t *testing.T) {
	var mu sync.Mutex
	hang := 0 // requests still to hold past the client's timeout
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		h := hang > 0
		if h {
			hang--
		}
		mu.Unlock()
		if h {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
			return
		}
		w.Write([]byte("ok"))
	}))
	defer srv.Close()
	c := &cmdCtx{ctx: context.Background(), env: Env{HTTPClient: &http.Client{Timeout: 100 * time.Millisecond}, Stderr: io.Discard}}
	fetcher := func(route string) (*mediaFetcher, string) {
		m, u, err := newMediaFetcher(c, srv.URL, ptr(route+testPSID+"/"+testToken+"/hls/master.m3u8"))
		if err != nil {
			t.Fatal(err)
		}
		return m, u
	}
	set := func(n int) {
		mu.Lock()
		hang, calls = n, 0
		mu.Unlock()
	}
	got := func() int {
		mu.Lock()
		defer mu.Unlock()
		return calls
	}
	m, u := fetcher(dlPrefix)
	set(2)
	if _, b, err := m.getOK(u, 100); err != nil || string(b) != "ok" {
		t.Fatalf("download fetch after two timeouts: %q %v", b, err)
	}
	if n := got(); n != 3 {
		t.Errorf("%d requests, want 3", n)
	}
	set(dlTimeoutRetries + 5)
	_, _, err := m.getOK(u, 100)
	if err == nil || !isTimeout(err) || strings.Contains(err.Error(), testToken) {
		t.Fatalf("always held: %v", err)
	}
	if n := got(); n != dlTimeoutRetries+1 {
		t.Errorf("%d requests, want %d", n, dlTimeoutRetries+1)
	}
	p, pu := fetcher(playPrefix)
	set(1)
	if _, _, err := p.getOK(pu, 100); err == nil {
		t.Error("a play session's fetcher retried a timeout")
	}
	if n := got(); n != 1 {
		t.Errorf("play fetcher made %d requests", n)
	}
}
