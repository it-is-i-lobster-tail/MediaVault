package console

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	selfAccount = "console"
	selfDevice  = "0123456789abcdef0123456789abcdef"
)

// meResponder answers GET /v1/me with the console's identity and {"ok":true}
// otherwise.
func meResponder(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if r.URL.Path == "/v1/me" {
		_, _ = io.WriteString(w, `{"account":{"id":"`+selfAccount+`"},"device":{"id":"`+selfDevice+`"}}`)
		return
	}
	_, _ = io.WriteString(w, `{"ok":true}`)
}

func TestRelayRefusesSelfLockout(t *testing.T) {
	e := newEnv(t)
	e.api.setRespond(meResponder)
	a := e.signIn()
	for _, tc := range []struct{ method, path, body string }{
		{"PATCH", "/api/admin/accounts/" + selfAccount, `{"disabled":true}`},
		{"PUT", "/api/admin/accounts/" + selfAccount + "/grants", `{"libraries":[]}`},
		{"DELETE", "/api/admin/devices/" + selfDevice, ""},
	} {
		before := e.api.count()
		resp, b := e.req(tc.method, tc.path, tc.body, a, nil)
		if resp.StatusCode != 409 || code(b) != "self_lockout" {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, resp.StatusCode, b)
		}
		for _, r := range e.api.since(before) {
			if r.Path != "/v1/me" {
				t.Errorf("%s %s reached the API as %s %s", tc.method, tc.path, r.Method, r.Path)
			}
		}
	}
	// Other accounts and devices are relayed.
	for _, tc := range []struct{ method, path, body string }{
		{"PATCH", "/api/admin/accounts/operator", `{"disabled":true}`},
		{"PUT", "/api/admin/accounts/kim/grants", `{"libraries":[]}`},
		{"DELETE", "/api/admin/devices/" + strings.Repeat("ab", 16), ""},
	} {
		if resp, b := e.req(tc.method, tc.path, tc.body, a, nil); resp.StatusCode != 200 {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, resp.StatusCode, b)
		}
	}
	// The identity is cached: one GET /v1/me for all of the above.
	n := 0
	for _, r := range e.api.since(0) {
		if r.Path == "/v1/me" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("GET /v1/me %d times", n)
	}
}

func TestRelaySelfGuardFailsClosed(t *testing.T) {
	e := newEnv(t)
	e.api.setRespond(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/me" {
			w.WriteHeader(503)
			return
		}
		meResponder(w, r)
	})
	a := e.signIn()
	if resp, b := e.req("PATCH", "/api/admin/accounts/kim", `{"disabled":true}`, a, nil); resp.StatusCode != 502 || code(b) != "upstream_unavailable" {
		t.Fatalf("unknown identity: %d %s", resp.StatusCode, b)
	}
	if e.api.last(t).Path != "/v1/me" {
		t.Fatal("mutation relayed without knowing the console's identity")
	}
	// Reads need no identity.
	if resp, _ := e.req("GET", "/api/admin/accounts", "", a, nil); resp.StatusCode != 200 {
		t.Fatal("read refused", resp.StatusCode)
	}
}

func TestProxySendsSessionTag(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	e.req("GET", "/api/admin/accounts", "", a, nil)
	if got := e.api.last(t).Header.Values(SessionHeader); len(got) != 1 || got[0] != a.tag || !reHex16(got[0]) {
		t.Fatalf("session header %q (tag %q)", got, a.tag)
	}
}

func reHex16(s string) bool {
	if len(s) != 16 {
		return false
	}
	for _, c := range s {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

func TestClientIPTrustedProxies(t *testing.T) {
	pfx, e := ParseTrustedProxies(" 10.0.0.0/8, 192.0.2.7 ,fd00::/8")
	if e != nil || len(pfx) != 3 {
		t.Fatal(pfx, e)
	}
	if _, e := ParseTrustedProxies("10.0.0.0/8,nope"); e == nil {
		t.Fatal("bad CIDR accepted")
	}
	s := &Server{cfg: Config{TrustedProxies: pfx}}
	plain := &Server{}
	for _, tc := range []struct {
		srv    *Server
		remote string
		xff    []string
		want   string
	}{
		{plain, "198.51.100.1:5000", []string{"203.0.113.9"}, "198.51.100.1"}, // no trusted proxies: header ignored
		{s, "198.51.100.1:5000", []string{"203.0.113.9"}, "198.51.100.1"},     // untrusted peer: header ignored
		{s, "10.1.2.3:5000", []string{"203.0.113.9"}, "203.0.113.9"},
		{s, "10.1.2.3:5000", []string{"203.0.113.9, 192.0.2.7"}, "203.0.113.9"},           // trusted hops skipped
		{s, "10.1.2.3:5000", []string{"1.1.1.1, 203.0.113.9"}, "203.0.113.9"},             // spoofed left entries ignored
		{s, "10.1.2.3:5000", []string{"1.1.1.1", "203.0.113.9, 10.9.9.9"}, "203.0.113.9"}, // several header lines
		{s, "10.1.2.3:5000", []string{"garbage"}, "10.1.2.3"},
		{s, "10.1.2.3:5000", nil, "10.1.2.3"},
		{s, "10.1.2.3:5000", []string{"10.2.2.2"}, "10.2.2.2"}, // only trusted hops: the left-most
		{s, "[fd00::1]:5000", []string{"2001:db8::5"}, "2001:db8::5"},
		{s, "[::ffff:10.1.2.3]:5000", []string{"203.0.113.9"}, "203.0.113.9"},
	} {
		r := httptest.NewRequest("POST", "/auth/signin", nil)
		r.RemoteAddr = tc.remote
		for _, v := range tc.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := tc.srv.clientIP(r); got != tc.want {
			t.Errorf("%s %v: %s want %s", tc.remote, tc.xff, got, tc.want)
		}
	}
	_ = netip.Prefix{}
}

func TestSignInGlobalBudgetDelaysAndSuccessIsFree(t *testing.T) {
	var slept atomic.Int64
	e := newEnv(t, func(c *Config) {
		c.Limiter = LimiterConfig{GlobalPerMin: 2, FreeFailures: 100, GlobalDelay: 700 * time.Millisecond}
		c.Sleep = func(_ context.Context, d time.Duration) bool { slept.Add(int64(d)); return true }
	})
	right := `{"secret":"` + testSecret + `"}`
	for i := 0; i < 10; i++ {
		if resp, _ := e.req("POST", "/auth/signin", right, nil, nil); resp.StatusCode != 200 {
			t.Fatalf("success %d: %d", i, resp.StatusCode)
		}
	}
	if slept.Load() != 0 {
		t.Fatal("successes spent the global budget")
	}
	wrong := `{"secret":"definitely not the secret, but long enough"}`
	for i := 0; i < 2; i++ {
		e.req("POST", "/auth/signin", wrong, nil, nil)
	}
	// Over budget: slowed, not refused; the right secret still works.
	if resp, b := e.req("POST", "/auth/signin", right, nil, nil); resp.StatusCode != 200 || slept.Load() != int64(700*time.Millisecond) {
		t.Fatalf("over budget: %d %s slept %v", resp.StatusCode, b, time.Duration(slept.Load()))
	}
}

func TestSignInDelaySlotsBound(t *testing.T) {
	release := make(chan struct{})
	var waiting sync.WaitGroup
	e := newEnv(t, func(c *Config) {
		c.Limiter = LimiterConfig{GlobalPerMin: 1, FreeFailures: 100, DelaySlots: 1}
		c.Sleep = func(ctx context.Context, d time.Duration) bool { waiting.Done(); <-release; return true }
	})
	wrong := `{"secret":"definitely not the secret, but long enough"}`
	e.req("POST", "/auth/signin", wrong, nil, nil)
	waiting.Add(1)
	done := make(chan int)
	go func() { resp, _ := e.req("POST", "/auth/signin", wrong, nil, nil); done <- resp.StatusCode }()
	waiting.Wait()
	resp, b := e.req("POST", "/auth/signin", wrong, nil, nil)
	if resp.StatusCode != 429 || code(b) != "signin_busy" {
		t.Errorf("second waiter: %d %s", resp.StatusCode, b)
	}
	close(release)
	if st := <-done; st != 401 {
		t.Errorf("first waiter: %d", st)
	}
}

func TestCredentialStatusAndExpiredBrowserCertificate(t *testing.T) {
	e := newEnv(t)
	a := e.signIn()
	_, b := e.req("GET", "/auth/session", "", a, nil)
	var info sessionInfo
	must(t, json.Unmarshal(b, &info))
	bc, ac := info.Credentials["browser_certificate"], info.Credentials["api_certificate"]
	if bc == nil || ac == nil || bc.RenewalDue || bc.Expired || bc.NotAfter == "" || ac.NotAfter == "" {
		t.Fatalf("fresh credentials: %s", b)
	}
	if bc.KeyAlgorithm != "ECDSA P-384" || ac.KeyAlgorithm != "ML-DSA-65" || len(ac.Names) == 0 || bc.NotBefore == "" || strings.Contains(string(b), "PRIVATE") {
		t.Fatalf("credential details: %s", b)
	}
	// The browser leaf lives 12 h: with under 20 % left it is due, logged once.
	e.clock.Add(10 * time.Hour)
	if c := e.s.Credentials()["browser_certificate"]; !c.RenewalDue || c.Expired {
		t.Fatalf("renewal due: %+v", c)
	}
	e.s.Credentials()
	if n := strings.Count(e.logText(), `"msg":"credential_renewal_due","credential":"browser_certificate"`); n != 1 {
		t.Fatalf("renewal warning logged %d times\n%s", n, e.logText())
	}
	// Past notAfter the certificate is not served at all.
	e.clock.Add(3 * time.Hour)
	e.client.CloseIdleConnections()
	r, _ := http.NewRequest("GET", e.origin+"/healthz", nil)
	if resp, err := e.client.Do(r); err == nil {
		resp.Body.Close()
		t.Fatal("expired browser certificate served")
	}
	if !strings.Contains(e.logText(), `"msg":"browser_certificate_expired"`) {
		t.Fatal("no browser_certificate_expired log")
	}
}

func TestLogLimiterAggregates(t *testing.T) {
	var buf bytes.Buffer
	c := &clock{t: time.Unix(0, 0)}
	l := newLogLimiter(slog.New(slog.NewJSONHandler(&buf, nil)), c.Now)
	for i := 0; i < 500; i++ {
		l.warn("tls_handshake_refused", "i", i)
	}
	l.warn("other")
	if n := strings.Count(buf.String(), `"msg":"tls_handshake_refused"`); n != logBurst {
		t.Fatalf("%d lines in the first minute", n)
	}
	c.Add(time.Minute)
	l.warn("tls_handshake_refused")
	if !strings.Contains(buf.String(), `"msg":"log_suppressed","event":"tls_handshake_refused","count":480`) || !strings.Contains(buf.String(), `"msg":"other"`) {
		t.Fatal(buf.String())
	}
}

func TestLimitListenerCapsConnections(t *testing.T) {
	s := &Server{cfg: Config{MaxConns: 2}}
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	must(t, err)
	ln := s.LimitListener(raw)
	defer ln.Close()
	var accepted atomic.Int32
	conns := make(chan net.Conn, 4)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			conns <- c
		}
	}()
	for i := 0; i < 3; i++ {
		c, err := net.Dial("tcp", raw.Addr().String())
		must(t, err)
		defer c.Close()
	}
	time.Sleep(200 * time.Millisecond)
	if n := accepted.Load(); n != 2 {
		t.Fatalf("accepted %d with a cap of 2", n)
	}
	(<-conns).Close()
	deadline := time.Now().Add(2 * time.Second)
	for accepted.Load() != 3 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if accepted.Load() != 3 {
		t.Fatal("slot not released on Close")
	}
}

func (f *fakeAPI) since(i int) []recorded {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]recorded(nil), f.reqs[i:]...)
}
