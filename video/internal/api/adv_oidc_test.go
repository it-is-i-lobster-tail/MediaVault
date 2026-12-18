package api_test

import (
	"fmt"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api"
)

type startResp struct {
	AuthorizationURL string `json:"authorization_url"`
}

func startBody(redirect, state, challenge string) map[string]any {
	return map[string]any{"redirect_uri": redirect, "state": state, "code_challenge": challenge, "device_name": "d", "device_platform": "cli"}
}

// TestOIDCRedirectURIAllowlist: only the exact loopback form of the
// configured redirect is accepted; every near miss is refused at start, so
// the login code can never be sent to another host.
func TestOIDCRedirectURIAllowlist(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	_, challenge := oidctest.PKCE()
	ok := []string{"http://127.0.0.1:53111/callback", "http://127.0.0.1:1/callback", "http://127.0.0.1:65535/callback", "http://127.0.0.1/callback"}
	for _, u := range ok {
		r := pc.call(e, "allowed "+u, "POST", "/core/v1/auth/oidc/start", "", startBody(u, "s", challenge), nil)
		if r.status != 200 {
			t.Errorf("%s: %d %s, want 200", u, r.status, r.body)
		}
	}
	bad := []string{
		"", "http://127.0.0.1:1234/other", "http://127.0.0.1:1234/", "http://127.0.0.1:1234", "http://localhost:1234/callback", "http://127.0.0.1.evil.com/callback",
		"http://127.0.0.1@evil.com/callback", "http://127.0.0.1:1234@evil.com/callback", "http://evil.com/?http://127.0.0.1/callback", "https://127.0.0.1:1234/callback",
		"http://127.0.0.1:99999/callback", "http://127.0.0.1:0/callback", "http://127.0.0.1:-1/callback", "http://127.0.0.1:abc/callback", "http://[::1]:1234/callback",
		"javascript:alert(1)", "data:text/html,x", "//evil.com/callback", "/callback", "http://127.0.0.1:1234/callback#x", "http://127.0.0.1:1234/callback?x=1",
		"http://127.0.0.1:1234/callback/", "http://127.0.0.1:1234/callback/..//x", "http://127.0.0.1:1234/%63allback", "http://127.0.0.1:1234/callback%00",
		"http://user@127.0.0.1:1234/callback", "http://user:pw@127.0.0.1:1234/callback", "http://127.1:1234/callback", "http://0x7f.0.0.1:1234/callback", "http://2130706433:1234/callback",
		"http://127.0.0.1:1234/callback\n", "http://127.0.0.1:1234/callback\r\nX: y", " http://127.0.0.1:1234/callback", "http://127.0.0.1:1234/callback ", "http://127.0.0.1\\@evil.com/callback",
		"http://127.0.0.1:1234\\@evil.com/callback", "http://evil.com\\.127.0.0.1/callback", "http://127.0.0.1:1234//evil.com/callback", "http://127.0.0.1:1234/../callback", "HTTP://127.0.0.1:1234/callback/x",
		"http://127.0.0.1:01234/callback", "http://127.0.0.1:+1234/callback", "http://127.0.0.1:1234:5/callback", "mediavaultctl://callback", "http://127.0.0.1:1234/callback\x00evil", strings.Repeat("a", 10000),
		"http://127.0.0.1:1234/callback?redirect=http://evil.com", "http://127.0.0.1%2e.evil.com/callback", "http://127.0.0.1%00.evil.com/callback", "http://127.0.0.1.:1234/callback",
	}
	for _, u := range bad {
		r := pc.call(e, "redirect "+truncate(u, 50), "POST", "/core/v1/auth/oidc/start", "", startBody(u, "s", challenge), nil)
		if r.status == 200 {
			t.Errorf("redirect_uri %q was accepted", truncate(u, 80))
			continue
		}
		if r.status != 400 {
			t.Errorf("redirect_uri %q: %d, want 400", truncate(u, 80), r.status)
		}
	}
	// Challenge and state shapes.
	for _, c := range []string{"", "short", strings.Repeat("a", 43) + "=", strings.Repeat("a", 44), strings.Repeat("!", 43), strings.Repeat("a", 5000)} {
		r := pc.call(e, "challenge "+truncate(c, 20), "POST", "/core/v1/auth/oidc/start", "", startBody(clientRedirect, "s", c), nil)
		if r.status == 200 && c != "" && len(c) == 43 {
			continue
		}
		if r.status == 200 {
			t.Errorf("code_challenge %q accepted", truncate(c, 30))
		}
	}
}

// TestOIDCCallbackPage: the callback is browser-facing; with unknown or
// replayed state it answers one static page that reflects nothing.
func TestOIDCCallbackPage(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	marker := "REFLECTME"
	var pages [][]byte
	for _, q := range []string{
		"", "?state=" + marker, "?code=" + marker + "&state=" + marker, "?error=" + marker + "&state=" + marker, "?error=access_denied", "?state=%3Cscript%3Ealert(1)%3C/script%3E&code=%22%3E%3Csvg%20onload=alert(1)%3E",
		"?state=" + strings.Repeat("a", 5000), "?state=a&state=b&code=c&code=d", "?error_description=" + marker + "&error=x&state=" + marker, "?state=%00",
	} {
		r := e.do("GET", "/core/v1/auth/oidc/callback"+q, "", nil)
		if q == "?state=a&state=b&code=c&code=d" {
			// Duplicate parameters are refused by the generated binder.
			if r.status != 400 {
				t.Errorf("duplicate callback parameters: %d", r.status)
			}
			continue
		}
		if r.status != 400 {
			t.Errorf("callback%s: %d, want 400", truncate(q, 40), r.status)
			continue
		}
		if ct := r.header.Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Errorf("callback%s: Content-Type %q", truncate(q, 40), ct)
		}
		if strings.Contains(string(r.body), marker) || strings.Contains(string(r.body), "<script") || strings.Contains(string(r.body), "svg") {
			t.Errorf("callback%s reflects its input: %s", truncate(q, 40), r.body)
		}
		if r.header.Get("Cache-Control") != "no-store" {
			t.Errorf("callback%s: Cache-Control %q", truncate(q, 40), r.header.Get("Cache-Control"))
		}
		if r.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("callback page lacks nosniff")
		}
		if csp := r.header.Get("Content-Security-Policy"); csp == "" {
			t.Logf("NOTE: the HTML callback page has no Content-Security-Policy header")
		}
		pages = append(pages, r.body)
	}
	for _, p := range pages {
		if string(p) != string(pages[0]) {
			t.Errorf("the callback page varies with its input")
		}
	}

	// A used state cannot be replayed.
	_, challenge := oidctest.PKCE()
	var st startResp
	e.mustJSON(e.do("POST", "/core/v1/auth/oidc/start", "", startBody(clientRedirect, "cs", challenge)), 200, &st)
	e.is.SetIdentity(map[string]any{"sub": "replay", "name": "R"})
	cb, err := e.is.Authorize(st.AuthorizationURL)
	if err != nil {
		t.Fatal(err)
	}
	first := e.do("GET", strings.TrimPrefix(cb.String(), e.ts.URL), "", nil)
	if first.status != 302 {
		t.Fatalf("first callback: %d", first.status)
	}
	second := e.do("GET", strings.TrimPrefix(cb.String(), e.ts.URL), "", nil)
	if second.status != 400 || second.header.Get("Location") != "" {
		t.Errorf("replayed callback: %d Location=%q, want 400 without redirect", second.status, second.header.Get("Location"))
	}
	if strings.Contains(string(second.body), cb.Query().Get("state")) {
		t.Errorf("replayed callback reflects the state")
	}
}

// TestOIDCErrorRedirects: an issuer error comes back to the client as a
// whitelisted code, never as the issuer's free text.
func TestOIDCErrorRedirects(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	_, challenge := oidctest.PKCE()
	allowed := map[string]bool{"access_denied": true, "server_error": true, "temporarily_unavailable": true, "login_failed": true, "invalid_request": true, "unauthorized_client": true, "interaction_required": true}
	for _, code := range []string{"access_denied", "server_error", "temporarily_unavailable", "invalid_scope", "<script>alert(1)</script>", "evil\r\nSet-Cookie: x=1", "https://evil.example/", strings.Repeat("e", 3000), "consent_required"} {
		var st startResp
		e.mustJSON(e.do("POST", "/core/v1/auth/oidc/start", "", startBody(clientRedirect, "cs", challenge)), 200, &st)
		e.is.Deny(code)
		cb, err := e.is.Authorize(st.AuthorizationURL)
		if err != nil {
			t.Logf("issuer refused to play code %q: %v", truncate(code, 20), err)
			continue
		}
		r := e.do("GET", strings.TrimPrefix(cb.String(), e.ts.URL), "", nil)
		if r.status != 302 {
			t.Errorf("error %q: callback %d", truncate(code, 20), r.status)
			continue
		}
		loc, err := url.Parse(r.header.Get("Location"))
		if err != nil || !strings.HasPrefix(r.header.Get("Location"), clientRedirect+"?") {
			t.Errorf("error %q redirected to %q", truncate(code, 20), r.header.Get("Location"))
			continue
		}
		got := loc.Query().Get("error")
		if got == "" || !allowed[got] {
			t.Errorf("issuer error %q came back as %q (not a whitelisted code)", truncate(code, 20), truncate(got, 30))
		}
		if loc.Query().Get("code") != "" {
			t.Errorf("error redirect carries a login code")
		}
		if loc.Query().Get("state") != "cs" {
			t.Errorf("error redirect lost the client state: %q", loc.Query().Get("state"))
		}
		if strings.ContainsAny(r.header.Get("Location"), "\r\n<>") || r.header.Get("Set-Cookie") != "" {
			t.Errorf("error redirect not clean: %q", r.header.Get("Location"))
		}
	}
}

// TestOIDCExchange: a code is single use, bound to its verifier, and a wrong
// verifier burns it.
func TestOIDCExchange(t *testing.T) {
	e := newAdvEnv(t, advOpts{})
	pc := newProblemChecker(t)
	begin := func() (code, verifier string) {
		v, c := oidctest.PKCE()
		var st startResp
		e.mustJSON(e.do("POST", "/core/v1/auth/oidc/start", "", startBody(clientRedirect, "cs", c)), 200, &st)
		e.is.SetIdentity(map[string]any{"sub": "ex", "name": "Ex"})
		cb, err := e.is.Authorize(st.AuthorizationURL)
		if err != nil {
			t.Fatal(err)
		}
		r := e.do("GET", strings.TrimPrefix(cb.String(), e.ts.URL), "", nil)
		loc, _ := url.Parse(r.header.Get("Location"))
		return loc.Query().Get("code"), v
	}
	code, v := begin()
	if r := pc.call(e, "first", "POST", "/core/v1/auth/oidc/exchange", "", map[string]any{"code": code, "code_verifier": v}, nil); r.status != 200 {
		t.Fatalf("exchange: %d %s", r.status, r.body)
	}
	r := pc.call(e, "replay", "POST", "/core/v1/auth/oidc/exchange", "", map[string]any{"code": code, "code_verifier": v}, nil)
	if r.status != 400 {
		t.Errorf("replayed exchange: %d, want 400", r.status)
	}
	code, v = begin()
	other, _ := oidctest.PKCE()
	r = pc.call(e, "wrong verifier", "POST", "/core/v1/auth/oidc/exchange", "", map[string]any{"code": code, "code_verifier": other}, nil)
	if r.status != 400 {
		t.Errorf("wrong verifier: %d, want 400", r.status)
	}
	r = pc.call(e, "right verifier after a wrong one", "POST", "/core/v1/auth/oidc/exchange", "", map[string]any{"code": code, "code_verifier": v}, nil)
	if r.status == 200 {
		t.Errorf("a login code survived a wrong verifier: it can be guessed at by anyone who saw the code")
	}
	for _, body := range []map[string]any{
		{"code": "", "code_verifier": ""}, {"code": "x", "code_verifier": "y"}, {"code": strings.Repeat("a", 100000), "code_verifier": v}, {"code": code},
		{"code_verifier": v}, {"code": 1, "code_verifier": 2}, {"code": nil, "code_verifier": nil},
	} {
		r := pc.call(e, "junk exchange", "POST", "/core/v1/auth/oidc/exchange", "", body, nil)
		if r.status != 400 {
			t.Errorf("junk exchange %v: %d", truncate(string(r.body), 40), r.status)
		}
	}
}

type fakeClock struct{ ns atomic.Int64 }

func (c *fakeClock) now() time.Time          { return time.Unix(0, c.ns.Load()) }
func (c *fakeClock) advance(d time.Duration) { c.ns.Add(int64(d)) }

// TestRateLimitRecovery: a limited route answers 429 with a usable
// Retry-After, and works again once that time has passed.
func TestRateLimitRecovery(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := &api.Limits{Start: auth.NewLimiter(10*time.Second, 3, 0, clk.now), Exchange: auth.NewLimiter(10*time.Second, 2, 0, clk.now), SetupClaim: auth.NewLimiter(time.Minute, 2, 0, clk.now)}
	e := newAdvEnv(t, advOpts{limits: lim})
	pc := newProblemChecker(t)
	_, c := oidctest.PKCE()
	var last result
	for i := 0; i < 3; i++ {
		last = pc.call(e, "start", "POST", "/core/v1/auth/oidc/start", "", startBody(clientRedirect, "s", c), nil)
		if last.status != 200 {
			t.Fatalf("start %d inside the burst: %d", i, last.status)
		}
	}
	last = pc.call(e, "start over limit", "POST", "/core/v1/auth/oidc/start", "", startBody(clientRedirect, "s", c), nil)
	if last.status != 429 {
		t.Fatalf("start over the burst: %d, want 429", last.status)
	}
	ra := last.header.Get("Retry-After")
	secs := 0
	for _, ch := range ra {
		if ch < '0' || ch > '9' {
			t.Fatalf("Retry-After %q is not whole seconds", ra)
		}
		secs = secs*10 + int(ch-'0')
	}
	if secs < 1 || secs > 11 {
		t.Errorf("Retry-After %d, want about 10", secs)
	}
	var p struct {
		Code string `json:"code"`
	}
	e.mustJSON(last, 429, &p)
	if p.Code != "rate_limited" {
		t.Errorf("429 code %q", p.Code)
	}
	// Waiting less than advertised is still limited; waiting it out recovers.
	clk.advance(time.Duration(secs-1) * time.Second / 2)
	if r := e.do("POST", "/core/v1/auth/oidc/start", "", startBody(clientRedirect, "s", c)); r.status != 429 {
		t.Errorf("half the wait: %d, want 429", r.status)
	}
	clk.advance(time.Duration(secs) * time.Second)
	if r := e.do("POST", "/core/v1/auth/oidc/start", "", startBody(clientRedirect, "s", c)); r.status != 200 {
		t.Errorf("after Retry-After: %d, want 200", r.status)
	}
	// The limiter sits in front of validation: junk bodies use up the budget.
	for i := 0; i < 2; i++ {
		e.do("POST", "/core/v1/auth/oidc/exchange", "", map[string]any{"code": "x", "code_verifier": "y"})
	}
	if r := e.do("POST", "/core/v1/auth/oidc/exchange", "", map[string]any{"code": "x", "code_verifier": "y"}); r.status != 429 {
		t.Errorf("exchange over the burst: %d, want 429", r.status)
	}
	// Other routes are unaffected.
	if r := e.do("GET", "/api/v1/healthz", "", nil); r.status != 200 {
		t.Errorf("healthz while limited: %d", r.status)
	}
	// 429 must not be cacheable.
	if cc := last.header.Get("Cache-Control"); cc != "" && !strings.Contains(cc, "no-store") {
		t.Errorf("429 Cache-Control %q", cc)
	}
}

// TestRefreshNotStarvedBySignInFlood: anonymous sign-in starts from many
// networks spend the shared sign-in budget (AuthAll), and a signed-in app's
// refresh from another address still succeeds: refresh has its own.
func TestRefreshNotStarvedBySignInFlood(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	lim := api.DefaultLimits(clk.now)
	e := newAdvEnv(t, advOpts{limits: &lim, trustedProxies: []string{"127.0.0.0/8"}})
	tok := e.signIn("sub-flood", "Flood", "")
	from := func(ip string) map[string]string { return map[string]string{"X-Forwarded-For": ip} }
	limited := 0
	for i := range 200 {
		for range 3 {
			if e.doHeaders("POST", "/core/v1/auth/passkey/start", "", map[string]any{}, from(fmt.Sprintf("2001:db8:%x::1", i))).status == 429 {
				limited++
			}
		}
	}
	if limited == 0 {
		t.Fatal("600 passkey starts from 200 networks never drained the sign-in budget")
	}
	if r := e.doHeaders("POST", "/core/v1/auth/passkey/start", "", map[string]any{}, from("2001:db8:ffff::1")); r.status != 429 {
		t.Fatalf("a start from a fresh network after the flood: %d, want 429 (the shared budget is spent)", r.status)
	}
	r := e.doHeaders("POST", "/core/v1/auth/refresh", "", map[string]any{"refresh_token": tok.RefreshToken}, from("198.51.100.7"))
	if r.status != 200 {
		t.Fatalf("refresh during a sign-in flood: %d %s, want 200", r.status, r.body)
	}

	// Refresh has no budget of all callers: junk from many addresses is
	// 401 every time, never 429, and leaves the live token working.
	junk := strings.Repeat("A", 43)
	for i := range 600 {
		if r := e.doHeaders("POST", "/core/v1/auth/refresh", "", map[string]any{"refresh_token": junk}, from(fmt.Sprintf("2001:db8:1:%x::1", i))); r.status != 401 {
			t.Fatalf("junk refresh %d from its own network: %d, want 401", i, r.status)
		}
	}
	var next struct {
		RefreshToken string `json:"refresh_token"`
	}
	e.mustJSON(r, 200, &next)
	if r := e.doHeaders("POST", "/core/v1/auth/refresh", "", map[string]any{"refresh_token": next.RefreshToken}, from("198.51.100.8")); r.status != 200 {
		t.Fatalf("live refresh after 600 junk refreshes: %d %s", r.status, r.body)
	}
}

// TestClientIPForwarding: X-Forwarded-For does not choose the rate-limit
// bucket for a direct client, and does for a trusted proxy (rightmost
// untrusted hop).
func TestClientIPForwarding(t *testing.T) {
	newLim := func() *api.Limits {
		clk := &fakeClock{}
		clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
		return &api.Limits{Global: auth.NewLimiter(time.Hour, 4, 0, clk.now)}
	}
	count := func(e *env, hdr func(i int) map[string]string) (ok int) {
		for i := 0; i < 12; i++ {
			if e.doHeaders("GET", "/api/v1/healthz", "", nil, hdr(i)).status == 200 {
				ok++
			}
		}
		return ok
	}
	t.Run("untrusted peer", func(t *testing.T) {
		e := newAdvEnv(t, advOpts{limits: newLim()})
		for _, h := range []string{"X-Forwarded-For", "X-Real-IP", "Forwarded", "True-Client-IP", "X-Client-IP", "CF-Connecting-IP", "X-Originating-IP"} {
			e2 := newAdvEnv(t, advOpts{limits: newLim()})
			got := count(e2, func(i int) map[string]string {
				v := "10.0.0." + string(rune('1'+i))
				if h == "Forwarded" {
					v = "for=" + v
				}
				return map[string]string{h: v}
			})
			if got != 4 {
				t.Errorf("%s from an untrusted peer changes the limiter bucket: %d requests allowed, want 4", h, got)
			}
		}
		_ = e
	})
	t.Run("trusted proxy", func(t *testing.T) {
		e := newAdvEnv(t, advOpts{limits: newLim(), trustedProxies: []string{"127.0.0.0/8"}})
		got := count(e, func(i int) map[string]string {
			return map[string]string{"X-Forwarded-For": "10.0.0." + string(rune('1'+i))}
		})
		if got != 12 {
			t.Errorf("distinct forwarded clients behind a trusted proxy share a bucket: %d/12 allowed", got)
		}
		// The client controls only what is left of the proxy's own entry.
		e = newAdvEnv(t, advOpts{limits: newLim(), trustedProxies: []string{"127.0.0.0/8"}})
		got = count(e, func(i int) map[string]string {
			return map[string]string{"X-Forwarded-For": "6.6.6." + string(rune('1'+i)) + ", 10.9.9.9"}
		})
		if got != 4 {
			t.Errorf("a client-supplied left entry picks the bucket: %d allowed, want 4", got)
		}
		// Garbage is ignored, not trusted.
		e = newAdvEnv(t, advOpts{limits: newLim(), trustedProxies: []string{"127.0.0.0/8"}})
		got = count(e, func(i int) map[string]string {
			return map[string]string{"X-Forwarded-For": "not-an-ip-" + string(rune('a'+i))}
		})
		if got > 4 {
			t.Errorf("unparseable X-Forwarded-For gives each request its own bucket: %d allowed", got)
		}
	})
}
