package auth_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
)

func TestSecRedirectAllowList(t *testing.T) {
	cfg := func(redirects ...string) func(*auth.Config) {
		return func(c *auth.Config) { c.Redirects = redirects }
	}
	loopback4 := []string{"http://127.0.0.1/callback", "mediavaultctl://auth", "https://app.example/cb"}
	both := []string{"http://127.0.0.1/callback", "http://[::1]/callback"}

	type tc struct {
		list []string
		uri  string
		ok   bool
	}
	cases := []tc{
		// accepted
		{loopback4, "http://127.0.0.1/callback", true},
		{loopback4, "http://127.0.0.1:53111/callback", true},
		{loopback4, "http://127.0.0.1:1/callback", true},
		{loopback4, "http://127.0.0.1:65535/callback", true},
		{loopback4, "mediavaultctl://auth", true},
		{loopback4, "https://app.example/cb", true},
		{both, "http://[::1]:8080/callback", true},
		{both, "http://[::1]/callback", true},

		// exactness of the non-loopback entries
		{loopback4, "mediavaultctl://auth/", false},
		{loopback4, "mediavaultctl://auth2", false},
		{loopback4, "mediavaultctl://AUTH", false},
		{loopback4, "MEDIAVAULTCTL://auth", false},
		{loopback4, "mediavaultctl://auth?x=1", false},
		{loopback4, "mediavaultctl://auth#f", false},
		{loopback4, "mediavaultctl://auth:5", false},
		{loopback4, "https://app.example/cb/", false},
		{loopback4, "https://APP.example/cb", false},
		{loopback4, "https://app.example:443/cb", false},
		{loopback4, "https://app.example:8443/cb", false},
		{loopback4, "https://app.example/cb?x=1", false},
		{loopback4, "https://app.example/cb#x", false},
		{loopback4, "http://app.example/cb", false},
		{loopback4, "https://app.example/CB", false},
		{loopback4, "https://app.example/cb2", false},
		{loopback4, "https://evil.example/cb", false},
		{loopback4, "https://app.example.evil.example/cb", false},
		{loopback4, "https://app.example@evil.example/cb", false},
		{loopback4, "https://evil.example\\@app.example/cb", false},

		// loopback look-alikes and variations
		{loopback4, "http://127.0.0.1:5/callback/", false},
		{loopback4, "http://127.0.0.1:5/callback?x=1", false},
		{loopback4, "http://127.0.0.1:5/callback?code=1", false},
		{loopback4, "http://127.0.0.1:5/callback#frag", false},
		{loopback4, "http://127.0.0.1:5/other", false},
		{loopback4, "http://127.0.0.1:5/Callback", false},
		{loopback4, "http://127.0.0.1:5/%63allback", false},
		{loopback4, "http://127.0.0.1:5/callback/../callback", false},
		{loopback4, "http://127.0.0.1:5//callback", false},
		{loopback4, "http://127.0.0.1:5", false},
		{loopback4, "http://127.0.0.1:5/", false},
		{loopback4, "http://127.0.0.1:5/callback%00", false},
		{loopback4, "https://127.0.0.1:5/callback", false},
		{loopback4, "https://127.0.0.1/callback", false},
		{loopback4, "http://127.0.0.1@evil.example/callback", false},
		{loopback4, "http://127.0.0.1:5@evil.example/callback", false},
		{loopback4, "http://127.0.0.1.evil.example/callback", false},
		{loopback4, "http://127.0.0.1.evil.example:5/callback", false},
		{loopback4, "http://evil.example/callback#@127.0.0.1", false},
		{loopback4, "http://evil.example\\@127.0.0.1:5/callback", false},
		{loopback4, "http://127.0.0.1:5\\@evil.example/callback", false},
		{loopback4, "http://user:pw@127.0.0.1:5/callback", false},
		{loopback4, "http://localhost/callback", false},
		{loopback4, "http://localhost:5/callback", false},
		{loopback4, "http://LOCALHOST:5/callback", false},
		{loopback4, "http://127.0.0.2:5/callback", false},
		{loopback4, "http://127.1:5/callback", false},
		{loopback4, "http://2130706433:5/callback", false},
		{loopback4, "http://0x7f.0.0.1:5/callback", false},
		{loopback4, "http://0.0.0.0:5/callback", false},
		{loopback4, "http://127.0.0.1.:5/callback", false},
		{loopback4, "http://[::ffff:127.0.0.1]:5/callback", false},
		{loopback4, "http://127.0.0.1:0/callback", false},
		{loopback4, "http://127.0.0.1:65536/callback", false},
		{loopback4, "http://127.0.0.1:99999/callback", false},
		{loopback4, "http://127.0.0.1:-1/callback", false},
		{loopback4, "http://127.0.0.1:abc/callback", false},
		{loopback4, "http://127.0.0.1:/callback", false},
		{loopback4, "http://127.0.0.1:5:6/callback", false},
		{loopback4, " http://127.0.0.1:5/callback", false},
		{loopback4, "http://127.0.0.1:5/callback ", false},
		{loopback4, "http://127.0.0.1:5/callback\n", false},
		{loopback4, "http://127.0.0.1:5/call\tback", false},
		{loopback4, "//127.0.0.1:5/callback", false},
		{loopback4, "/callback", false},
		{loopback4, "callback", false},
		{loopback4, "", false},
		{loopback4, "javascript:alert(1)", false},
		{loopback4, "data:text/html,x", false},
		{loopback4, "file:///etc/passwd", false},
		{loopback4, "http://127.0.0.1:5/callback" + strings.Repeat("a", 3000), false},

		// the wildcard exists only for the loopback entries that are listed
		{[]string{"mediavaultctl://auth"}, "http://127.0.0.1:5/callback", false},
		{[]string{"mediavaultctl://auth"}, "http://127.0.0.1/callback", false},
		{[]string{"http://127.0.0.1/callback"}, "http://localhost/callback", false},
		{[]string{"http://127.0.0.1/callback"}, "http://[::1]:5/callback", false},
		{[]string{"http://127.0.0.1/callback"}, "http://[::1]/callback", false},
		{[]string{"http://[::1]/callback"}, "http://127.0.0.1:5/callback", false},
		{[]string{"http://127.0.0.1/callback"}, "http://127.0.0.1:5/other", false},
		{[]string{"http://127.0.0.1:8000/callback"}, "http://127.0.0.1:8000/callback", true},
		{[]string{"http://127.0.0.1:8000/callback"}, "http://127.0.0.1:8001/callback", false},
		{[]string{"http://127.0.0.1/cb", "http://127.0.0.1/other"}, "http://127.0.0.1:9/other", false}, // wildcard is only for /callback
		{[]string{"https://app.example/cb"}, "https://app.example:8080/cb", false},
		{[]string{"mediavaultctl://auth"}, "mediavaultctl://auth:5", false},
		{nil, "http://127.0.0.1:5/callback", false},
		{nil, "mediavaultctl://auth", false},
	}
	svcs := map[string]*env{}
	get := func(list []string) *env {
		k := strings.Join(list, "|")
		if e, ok := svcs[k]; ok {
			return e
		}
		e := newEnv(t, envOpts{mut: cfg(list...)})
		svcs[k] = e
		return e
	}
	for _, c := range cases {
		e := get(c.list)
		if got := e.s.RedirectAllowed(c.uri); got != c.ok {
			t.Errorf("RedirectAllowed(%q) with %v = %v, want %v", c.uri, c.list, got, c.ok)
		}
		// OIDCStart enforces the same rule and records nothing when refused.
		_, ch := oidctest.PKCE()
		_, err := e.s.OIDCStart(context.Background(), auth.StartParams{RedirectURI: c.uri, CodeChallenge: ch, CodeChallengeMethod: "S256", DeviceName: "d", DevicePlatform: "cli"})
		if c.ok && err != nil {
			t.Errorf("OIDCStart(%q): %v", c.uri, err)
		}
		if !c.ok && !errors.Is(err, auth.ErrRedirectNotAllowed) {
			t.Errorf("OIDCStart(%q) = %v, want ErrRedirectNotAllowed", c.uri, err)
		}
	}
	for k, e := range svcs {
		_ = k
		_ = e
	}

	// Non-canonical spellings are refused: an empty query or fragment
	// marker, an upper case scheme and a zero-padded port.
	t.Run("non-canonical loopback spellings", func(t *testing.T) {
		e := get(loopback4)
		for _, u := range []string{
			"http://127.0.0.1:5/callback?", "http://127.0.0.1:5/callback#",
			"HTTP://127.0.0.1:5/callback", "http://127.0.0.1:05/callback",
		} {
			if e.s.RedirectAllowed(u) {
				t.Errorf("RedirectAllowed(%q) = true, want false", u)
			}
		}
	})
}

func TestSecNewValidatesConfig(t *testing.T) {
	e := newEnv(t, envOpts{})
	base := auth.DefaultConfig()
	base.Issuer, base.ClientID, base.CallbackURL = e.is.URL, "mediavault", "https://mediavault.example/cb"
	for name, mut := range map[string]func(*auth.Config){
		"no client id":     func(c *auth.Config) { c.ClientID = "" },
		"no callback":      func(c *auth.Config) { c.CallbackURL = "" },
		"fragment entry":   func(c *auth.Config) { c.Redirects = []string{"http://127.0.0.1/callback#x"} },
		"relative entry":   func(c *auth.Config) { c.Redirects = []string{"callback"} },
		"empty entry":      func(c *auth.Config) { c.Redirects = []string{""} },
		"unparseable":      func(c *auth.Config) { c.Redirects = []string{"http://[::1/cb"} },
		"empty-with-good":  func(c *auth.Config) { c.Redirects = []string{"mediavaultctl://auth", ""} },
		"fragment-only":    func(c *auth.Config) { c.Redirects = []string{"#x"} },
		"scheme only form": func(c *auth.Config) { c.Redirects = []string{"mediavault:"} },
	} {
		c := base
		mut(&c)
		if _, err := auth.New(e.db, c, nil, nil); err == nil {
			t.Errorf("%s: New accepted the config", name)
		}
	}
	if _, err := auth.New(nil, base, nil, nil); err == nil {
		t.Error("nil db accepted")
	}
	// OIDC disabled is a valid configuration and refuses all sign-in.
	off, err := auth.New(e.db, auth.DefaultConfig(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, ch := oidctest.PKCE()
	_, err = off.OIDCStart(context.Background(), auth.StartParams{RedirectURI: "mediavaultctl://auth", CodeChallenge: ch, CodeChallengeMethod: "S256", DeviceName: "d", DevicePlatform: "cli"})
	if !errors.Is(err, auth.ErrOIDCDisabled) || !errors.Is(err, auth.ErrUnavailable) {
		t.Fatalf("OIDC disabled: %v", err)
	}
	if _, err := off.OIDCCallback(context.Background(), strings.Repeat("A", 43), "c", ""); err == nil {
		t.Fatal("callback accepted with OIDC disabled")
	}
}

func TestSecStartRejectsBadChallenges(t *testing.T) {
	e := newEnv(t, envOpts{})
	ctx := context.Background()
	_, good := oidctest.PKCE()
	cases := map[string][2]string{
		"empty":         {"", "S256"},
		"42 chars":      {good[:42], "S256"},
		"44 chars":      {good + "A", "S256"},
		"padded":        {good[:42] + "=", "S256"},
		"plus":          {good[:42] + "+", "S256"},
		"slash":         {good[:42] + "/", "S256"},
		"space":         {good[:42] + " ", "S256"},
		"unicode":       {good[:41] + "éé", "S256"},
		"newline":       {good[:42] + "\n", "S256"},
		"plain method":  {good, "plain"},
		"empty method":  {good, ""},
		"lower method":  {good, "s256"},
		"S512":          {good, "S512"},
		"verifier-like": {strings.Repeat("a", 43) + "~", "S256"},
	}
	for name, c := range cases {
		_, err := e.s.OIDCStart(ctx, auth.StartParams{RedirectURI: defaultRedirect, CodeChallenge: c[0], CodeChallengeMethod: c[1], DeviceName: "d", DevicePlatform: "cli"})
		if !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if n := e.count(`SELECT COUNT(*) FROM oidc_flows`); n != 0 {
		t.Fatalf("%d flows recorded for bad requests", n)
	}
}

func TestSecStartURLShape(t *testing.T) {
	e := newEnv(t, envOpts{})
	_, authURL, err := e.begin(defaultRedirect, "")
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(authURL)
	q := u.Query()
	if !strings.HasPrefix(authURL, e.is.URL+"/authorize?") {
		t.Fatalf("url %s", authURL)
	}
	if q.Get("response_type") != "code" || q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" ||
		q.Get("nonce") == "" || q.Get("state") == "" || q.Get("redirect_uri") != "https://mediavault.example/auth/oidc/callback" ||
		q.Get("client_id") != "mediavault" {
		t.Fatalf("query %v", q)
	}
	if !strings.Contains(q.Get("scope"), "openid") {
		t.Fatalf("scope %q", q.Get("scope"))
	}
	// The client's own redirect, challenge, state never go to the IdP.
	for _, leak := range []string{"127.0.0.1:53111", "cs"} {
		if strings.Contains(authURL, "="+leak+"&") || strings.Contains(authURL, "="+leak) && leak != "cs" {
			t.Errorf("client value %q leaked to the issuer: %s", leak, authURL)
		}
	}
	// The IdP-facing state and nonce differ per start and from each other.
	_, authURL2, _ := e.begin(defaultRedirect, "")
	u2, _ := url.Parse(authURL2)
	if u2.Query().Get("state") == q.Get("state") || u2.Query().Get("nonce") == q.Get("nonce") || q.Get("state") == q.Get("nonce") {
		t.Fatal("state/nonce reused")
	}
	if u2.Query().Get("code_challenge") == q.Get("code_challenge") {
		t.Fatal("idp PKCE challenge reused across flows")
	}
}

func TestSecStateHandling(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	e.is.SetIdentity(map[string]any{"sub": "u1"})

	// Replay: the second callback with the same state/code is refused and
	// sends the browser nowhere.
	_, authURL, _ := e.begin(defaultRedirect, "")
	cb, _ := e.is.Authorize(authURL)
	q := cb.Query()
	to, err := e.s.OIDCCallback(ctx, q.Get("state"), q.Get("code"), "")
	if err != nil || to == "" {
		t.Fatalf("first callback: %q %v", to, err)
	}
	for i := 0; i < 2; i++ {
		to, err = e.s.OIDCCallback(ctx, q.Get("state"), q.Get("code"), "")
		if !errors.Is(err, auth.ErrBadFlowState) || to != "" {
			t.Fatalf("replayed callback %d: %q %v", i, to, err)
		}
	}
	// Replaying with the error form is refused too (state is single use).
	if to, err = e.s.OIDCCallback(ctx, q.Get("state"), "", "access_denied"); !errors.Is(err, auth.ErrBadFlowState) || to != "" {
		t.Fatalf("replayed error callback: %q %v", to, err)
	}

	// Unknown, malformed and empty states.
	for _, st := range []string{"", "x", strings.Repeat("A", 43), strings.Repeat("A", 44), "' OR 1=1", strings.Repeat("A", 1<<16)} {
		to, err := e.s.OIDCCallback(ctx, st, "code", "")
		if !errors.Is(err, auth.ErrBadFlowState) || to != "" || !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("state %.10q: %q %v", st, to, err)
		}
	}
	// A login code is not a state, and a state is not a login code.
	v, code := e.loginCode(defaultRedirect, "")
	if to, err := e.s.OIDCCallback(ctx, code, "c", ""); !errors.Is(err, auth.ErrBadFlowState) || to != "" {
		t.Fatalf("login code used as state: %q %v", to, err)
	}
	if _, err := e.s.OIDCExchange(ctx, code, v, ""); err != nil {
		t.Fatalf("login code damaged by being tried as state: %v", err)
	}
	_, authURL, _ = e.begin(defaultRedirect, "")
	stateAsCode := mustQuery(t, authURL, "state")
	if _, err := e.s.OIDCExchange(ctx, stateAsCode, v, ""); !errors.Is(err, auth.ErrBadLoginCode) {
		t.Fatalf("state used as login code: %v", err)
	}
	// ...and that attempt must not have consumed the flow.
	if _, err := e.callback(authURL); err != nil {
		t.Fatalf("flow consumed by an exchange attempt: %v", err)
	}
}

func mustQuery(t *testing.T, raw, key string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u.Query().Get(key)
}

func TestSecFlowExpiry(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		wait time.Duration
		ok   bool
	}{{"1ms before 10m", auth.FlowTTL - time.Millisecond, true}, {"at 10m", auth.FlowTTL, false}, {"11m", 11 * time.Minute, false}, {"a day", 24 * time.Hour, false}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{})
			e.is.SetIdentity(map[string]any{"sub": "u1"})
			_, authURL, _ := e.begin(defaultRedirect, "")
			cb, _ := e.is.Authorize(authURL)
			e.clk.add(tc.wait)
			q := cb.Query()
			to, err := e.s.OIDCCallback(ctx, q.Get("state"), q.Get("code"), "")
			if tc.ok {
				if err != nil || !strings.Contains(to, "code=") {
					t.Fatalf("callback: %q %v", to, err)
				}
				return
			}
			if !errors.Is(err, auth.ErrBadFlowState) || to != "" {
				t.Fatalf("expired flow: %q %v", to, err)
			}
			if e.userCount() != 0 {
				t.Fatal("expired flow created a user")
			}
			// The failed callback consumed the flow.
			if _, err := e.s.OIDCCallback(ctx, q.Get("state"), q.Get("code"), ""); !errors.Is(err, auth.ErrBadFlowState) {
				t.Fatalf("second: %v", err)
			}
		})
	}
}

func TestSecLoginCodeLifecycle(t *testing.T) {
	ctx := context.Background()

	t.Run("replay", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		v, code := e.loginCode(defaultRedirect, "")
		if _, err := e.s.OIDCExchange(ctx, code, v, ""); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 2; i++ {
			if _, err := e.s.OIDCExchange(ctx, code, v, ""); !errors.Is(err, auth.ErrBadLoginCode) || !errors.Is(err, auth.ErrInvalid) {
				t.Fatalf("replay %d: %v", i, err)
			}
		}
		if n := e.count(`SELECT COUNT(*) FROM sessions`); n != 1 {
			t.Fatalf("%d sessions after replays", n)
		}
	})

	t.Run("expiry", func(t *testing.T) {
		for _, tc := range []struct {
			wait time.Duration
			ok   bool
		}{{auth.LoginCodeTTL - time.Millisecond, true}, {auth.LoginCodeTTL, false}, {5 * time.Minute, false}} {
			e := newEnv(t, envOpts{})
			e.is.SetIdentity(map[string]any{"sub": "u1"})
			v, code := e.loginCode(defaultRedirect, "")
			e.clk.add(tc.wait)
			_, err := e.s.OIDCExchange(ctx, code, v, "")
			if tc.ok && err != nil {
				t.Fatalf("code at %v: %v", tc.wait, err)
			}
			if !tc.ok && !errors.Is(err, auth.ErrBadLoginCode) {
				t.Fatalf("code at %v: %v", tc.wait, err)
			}
		}
	})

	t.Run("wrong verifier burns the code", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		v, code := e.loginCode(defaultRedirect, "")
		other, _ := oidctest.PKCE()
		if _, err := e.s.OIDCExchange(ctx, code, other, ""); !errors.Is(err, auth.ErrBadLoginCode) {
			t.Fatalf("wrong verifier: %v", err)
		}
		if _, err := e.s.OIDCExchange(ctx, code, v, ""); !errors.Is(err, auth.ErrBadLoginCode) {
			t.Fatalf("right verifier after a wrong one must fail (code burned): %v", err)
		}
		if n := e.count(`SELECT COUNT(*) FROM sessions`); n != 0 {
			t.Fatalf("%d sessions", n)
		}
	})

	t.Run("verifier from another flow", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		v1, code1 := e.loginCode(defaultRedirect, "")
		v2, code2 := e.loginCode(defaultRedirect, "")
		if _, err := e.s.OIDCExchange(ctx, code1, v2, ""); !errors.Is(err, auth.ErrBadLoginCode) {
			t.Fatalf("cross-flow verifier: %v", err)
		}
		if _, err := e.s.OIDCExchange(ctx, code2, v1, ""); !errors.Is(err, auth.ErrBadLoginCode) {
			t.Fatalf("cross-flow verifier: %v", err)
		}
		if n := e.count(`SELECT COUNT(*) FROM sessions`); n != 0 {
			t.Fatalf("%d sessions", n)
		}
	})

	t.Run("malformed verifiers and codes", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		v, code := e.loginCode(defaultRedirect, "")
		for name, bad := range map[string]string{
			"missing":      "",
			"42 chars":     v[:42],
			"129 chars":    strings.Repeat("a", 129),
			"bad alphabet": strings.Repeat("a", 42) + "+",
			"space":        strings.Repeat("a", 42) + " ",
			"challenge":    oidctest.S256(v), // sending the challenge as the verifier
		} {
			if _, err := e.s.OIDCExchange(ctx, code, bad, ""); !errors.Is(err, auth.ErrBadLoginCode) {
				t.Errorf("verifier %s: %v", name, err)
			}
		}
		for name, badCode := range map[string]string{"empty": "", "short": "abc", "unknown": strings.Repeat("B", 43), "long": strings.Repeat("A", 5000)} {
			if _, err := e.s.OIDCExchange(ctx, badCode, v, ""); !errors.Is(err, auth.ErrBadLoginCode) {
				t.Errorf("code %s: %v", name, err)
			}
		}
		// Malformed attempts do not need to burn the code, but the
		// legitimate client must still be able to finish or fail cleanly.
		if _, err := e.s.OIDCExchange(ctx, code, v, ""); err != nil && !errors.Is(err, auth.ErrBadLoginCode) {
			t.Fatalf("final exchange: %v", err)
		}
	})

	t.Run("a 128 char verifier works", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		long := strings.Repeat("aB3-._~", 19)[:128]
		authURL, err := e.s.OIDCStart(ctx, auth.StartParams{RedirectURI: defaultRedirect, CodeChallenge: oidctest.S256(long),
			CodeChallengeMethod: "S256", DeviceName: "d", DevicePlatform: "cli"})
		if err != nil {
			t.Fatal(err)
		}
		u, err := e.callback(authURL)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.OIDCExchange(ctx, u.Query().Get("code"), long, ""); err != nil {
			t.Fatalf("exchange with 128-char verifier: %v", err)
		}
	})

	t.Run("user disabled or deleted between callback and exchange", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.adminLogin("admin")
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		v, code := e.loginCode(defaultRedirect, "")
		var uid string
		if err := e.db.QueryRow(`SELECT user_id FROM oidc_links WHERE subject = 'u1'`).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		tr := true
		if _, err := e.s.UpdateUser(ctx, uid, auth.UserPatch{Disabled: &tr}); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.OIDCExchange(ctx, code, v, ""); !errors.Is(err, auth.ErrBadLoginCode) {
			t.Fatalf("disabled: %v", err)
		}
		e.is.SetIdentity(map[string]any{"sub": "u2"})
		v, code = e.loginCode(defaultRedirect, "")
		if err := e.db.QueryRow(`SELECT user_id FROM oidc_links WHERE subject = 'u2'`).Scan(&uid); err != nil {
			t.Fatal(err)
		}
		if err := e.s.DeleteUser(ctx, uid); err != nil {
			t.Fatal(err)
		}
		if _, err := e.s.OIDCExchange(ctx, code, v, ""); !errors.Is(err, auth.ErrBadLoginCode) {
			t.Fatalf("deleted: %v", err)
		}
	})
}

// failureRedirect asserts the redirect sent to the client after a failed
// sign-in carries only error and state, with nothing internal.
func failureRedirect(t *testing.T, e *env, u *url.URL, wantErr string) {
	t.Helper()
	if u.Query().Get("code") != "" {
		t.Fatalf("failed sign-in handed out a login code: %s", u)
	}
	if got := u.Query().Get("error"); wantErr != "" && got != wantErr {
		t.Fatalf("error = %q, want %q (%s)", got, wantErr, u)
	}
	if u.Query().Get("error") == "" {
		t.Fatalf("no error in %s", u)
	}
	if u.Query().Get("state") != "cs" {
		t.Fatalf("client state not echoed: %s", u)
	}
	for k := range u.Query() {
		if k != "error" && k != "state" {
			t.Fatalf("unexpected parameter %q in %s", k, u)
		}
	}
	if len(u.Query().Get("error")) > 40 {
		t.Fatalf("error code looks like a message: %q", u.Query().Get("error"))
	}
	lower := strings.ToLower(u.String())
	for _, bad := range []string{e.is.URL, "127.0.0.1:" + mustPort(e.is.URL), "nonce", "token", "signature", "verif", "sql", "json", "oidc:", "audience", "expired", "subject", "panic", "goroutine", "/home/"} {
		if strings.Contains(lower, strings.ToLower(bad)) {
			t.Fatalf("redirect leaks %q: %s", bad, u)
		}
	}
	if u.Host != "127.0.0.1:53111" || u.Path != "/callback" {
		t.Fatalf("error redirect left the client's URI: %s", u)
	}
}

func mustPort(raw string) string {
	u, _ := url.Parse(raw)
	return u.Port()
}

func TestSecBadIDTokensAreRejected(t *testing.T) {
	farPast := func(c map[string]any) { c["exp"] = time.Unix(1_700_000_000, 0).Unix() }
	cases := map[string]oidctest.Knobs{
		"wrong signing key":        {WrongKey: true},
		"alg none":                 {AlgNone: true},
		"wrong audience":           {Mutate: func(c map[string]any) { c["aud"] = "someone-else" }},
		"audience list without us": {Mutate: func(c map[string]any) { c["aud"] = []string{"a", "b"} }},
		"wrong issuer":             {Mutate: func(c map[string]any) { c["iss"] = "https://evil.example" }},
		"expired":                  {Mutate: farPast},
		"expired by 1s":            {Mutate: func(c map[string]any) { c["exp"] = time.UnixMilli(1_800_000_000_000).Unix() - 1 }},
		"no exp":                   {Mutate: func(c map[string]any) { delete(c, "exp") }},
		"no nonce":                 {Mutate: func(c map[string]any) { delete(c, "nonce") }},
		"empty nonce":              {Mutate: func(c map[string]any) { c["nonce"] = "" }},
		"nonce of another flow":    {Mutate: func(c map[string]any) { c["nonce"] = strings.Repeat("A", 43) }},
		"numeric subject":          {Mutate: func(c map[string]any) { c["sub"] = 42 }},
		"not yet valid":            {Mutate: func(c map[string]any) { c["nbf"] = time.UnixMilli(1_800_000_000_000).Add(time.Hour).Unix() }},
	}
	for name, k := range cases {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, envOpts{})
			e.is.SetIdentity(map[string]any{"sub": "victim", "name": "V"})
			e.is.SetKnobs(k)
			_, authURL, _ := e.begin(defaultRedirect, "")
			u, err := e.callback(authURL)
			if err != nil {
				t.Fatalf("callback returned a hard error instead of a client redirect: %v", err)
			}
			failureRedirect(t, e, u, "")
			if n := e.userCount(); n != 0 {
				t.Fatalf("rejected ID token still created %d users", n)
			}
			if n := e.count(`SELECT COUNT(*) FROM oidc_flows`); n != 0 {
				t.Fatalf("flow rows left behind: %d", n)
			}
		})
	}

	t.Run("nonce mismatch via TamperNonce", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		e.is.TamperNonce = true
		_, authURL, _ := e.begin(defaultRedirect, "")
		u, err := e.callback(authURL)
		if err != nil {
			t.Fatal(err)
		}
		failureRedirect(t, e, u, "")
		if e.userCount() != 0 {
			t.Fatal("user created despite nonce mismatch")
		}
	})

	for _, variant := range []string{"empty subject", "missing subject", "blank subject", "overlong subject"} {
		t.Run(variant, func(t *testing.T) {
			// A token with sub "" (or no sub) must not sign anyone in:
			// otherwise every such token maps onto the same (issuer, "")
			// account.
			e := newEnv(t, envOpts{})
			e.is.SetIdentity(map[string]any{"sub": ""})
			switch variant {
			case "blank subject":
				e.is.SetIdentity(map[string]any{"sub": "  \t "})
			case "overlong subject":
				e.is.SetIdentity(map[string]any{"sub": strings.Repeat("s", 256)})
			}
			if variant == "missing subject" {
				e.is.SetKnobs(oidctest.Knobs{Mutate: func(c map[string]any) { delete(c, "sub") }})
			}
			_, authURL, _ := e.begin(defaultRedirect, "")
			u, err := e.callback(authURL)
			if err != nil {
				t.Fatal(err)
			}
			if u.Query().Get("code") != "" {
				t.Fatalf("ID token with %s signed in", variant)
			}
			if got := u.Query().Get("error"); got != "server_error" {
				t.Fatalf("error = %q, want server_error", got)
			}
			if n := e.userCount(); n != 0 {
				t.Fatalf("%d users created", n)
			}
		})
	}

	t.Run("good token still works after bad ones", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.SetKnobs(oidctest.Knobs{WrongKey: true})
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		_, a, _ := e.begin(defaultRedirect, "")
		_, _ = e.callback(a)
		e.is.SetKnobs(oidctest.Knobs{})
		e.login("u1", nil, "")
	})
}

func TestSecIssuerErrorsAndDenial(t *testing.T) {
	ctx := context.Background()

	t.Run("access_denied from the issuer", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.Deny("access_denied")
		_, authURL, _ := e.begin(defaultRedirect, "")
		u, err := e.callback(authURL)
		if err != nil {
			t.Fatal(err)
		}
		failureRedirect(t, e, u, "access_denied")
		if e.userCount() != 0 {
			t.Fatal("user created")
		}
	})

	t.Run("hostile error text from the issuer is not echoed", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		for _, ep := range []string{"<script>alert(1)</script>", "\r\nSet-Cookie: x=1", strings.Repeat("e", 100000), "server_error&code=EVIL", "access_denied\x00"} {
			_, authURL, _ := e.begin(defaultRedirect, "")
			state := mustQuery(t, authURL, "state")
			to, err := e.s.OIDCCallback(ctx, state, "", ep)
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(to)
			failureRedirect(t, e, u, "")
			if strings.Contains(to, "script") || strings.Contains(to, "EVIL") || strings.Contains(to, "Set-Cookie") {
				t.Fatalf("issuer text echoed: %.200s", to)
			}
		}
	})

	t.Run("callback without code or error", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		_, authURL, _ := e.begin(defaultRedirect, "")
		to, err := e.s.OIDCCallback(ctx, mustQuery(t, authURL, "state"), "", "")
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(to)
		failureRedirect(t, e, u, "")
	})

	t.Run("bogus authorization code", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		_, authURL, _ := e.begin(defaultRedirect, "")
		to, err := e.s.OIDCCallback(ctx, mustQuery(t, authURL, "state"), "not-a-real-code", "")
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(to)
		failureRedirect(t, e, u, "")
		if e.userCount() != 0 {
			t.Fatal("user created")
		}
	})

	t.Run("issuer goes away after start", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		_, authURL, _ := e.begin(defaultRedirect, "")
		cb, err := e.is.Authorize(authURL)
		if err != nil {
			t.Fatal(err)
		}
		e.is.Close()
		q := cb.Query()
		to, err := e.s.OIDCCallback(ctx, q.Get("state"), q.Get("code"), "")
		if err != nil {
			t.Fatal(err)
		}
		u, _ := url.Parse(to)
		failureRedirect(t, e, u, "")
	})

	t.Run("a flow cannot be finished against another client's redirect", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.is.SetIdentity(map[string]any{"sub": "u1"})
		_, authURL, _ := e.begin("http://127.0.0.1:53111/callback", "")
		u, err := e.callback(authURL)
		if err != nil {
			t.Fatal(err)
		}
		if u.Host != "127.0.0.1:53111" {
			t.Fatalf("code sent to %s", u.Host)
		}
	})
}

func TestSecClientRedirectPreservesState(t *testing.T) {
	e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.Redirects = append(c.Redirects, "https://app.example/cb?fixed=1") }})
	e.is.SetIdentity(map[string]any{"sub": "u1"})
	weird := "a b&c=d#e?f%00é"
	_, ch := oidctest.PKCE()
	authURL, err := e.s.OIDCStart(context.Background(), auth.StartParams{RedirectURI: "https://app.example/cb?fixed=1", State: weird,
		CodeChallenge: ch, CodeChallengeMethod: "S256", DeviceName: "d", DevicePlatform: "ios"})
	if err != nil {
		t.Fatal(err)
	}
	u, err := e.callback(authURL)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if q.Get("state") != weird || q.Get("fixed") != "1" || q.Get("code") == "" || u.Host != "app.example" || u.Path != "/cb" || u.Fragment != "" {
		t.Fatalf("redirect = %s", u)
	}
}

func TestSecIssuerDownAtBootComesUpLater(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	var down atomic.Bool
	down.Store(true)
	inner := e.is.Client()
	e.is.SetIdentity(map[string]any{"sub": "u1"})
	hc := &http.Client{Transport: rtFunc(func(r *http.Request) (*http.Response, error) {
		if down.Load() {
			return nil, errors.New("connection refused (simulated)")
		}
		return inner.Transport.RoundTrip(r)
	})}
	cfg := auth.DefaultConfig()
	cfg.Issuer, cfg.ClientID, cfg.ClientSecret = e.is.URL, e.is.ClientID, e.is.ClientSecret
	cfg.CallbackURL = "https://mediavault.example/auth/oidc/callback"
	cfg.Redirects = []string{"http://127.0.0.1/callback"}
	cfg.HTTPClient = hc
	s, err := auth.New(e.db, cfg, e.clk.now, nil)
	if err != nil {
		t.Fatalf("New must not need the issuer: %v", err)
	}
	_, ch := oidctest.PKCE()
	sp := auth.StartParams{RedirectURI: defaultRedirect, CodeChallenge: ch, CodeChallengeMethod: "S256", DeviceName: "d", DevicePlatform: "cli"}
	_, err = s.OIDCStart(ctx, sp)
	if !errors.Is(err, auth.ErrUnavailable) {
		t.Fatalf("start while down: %v", err)
	}
	if strings.Contains(err.Error(), e.is.URL) && false {
		t.Log("error mentions issuer URL")
	}
	if err := s.CheckIssuer(ctx); !errors.Is(err, auth.ErrUnavailable) {
		t.Fatalf("CheckIssuer while down: %v", err)
	}
	if n := e.count(`SELECT COUNT(*) FROM oidc_flows`); n != 0 {
		t.Fatalf("flow rows recorded while down: %d", n)
	}
	down.Store(false)
	// Retries are throttled (5 s on the service clock) so a down issuer is
	// not hammered; the throttled answer is still ErrUnavailable.
	if _, err := s.OIDCStart(ctx, sp); !errors.Is(err, auth.ErrUnavailable) {
		t.Fatalf("immediate retry: %v", err)
	}
	e.clk.add(5200 * time.Millisecond)
	if _, err := s.OIDCStart(ctx, sp); err != nil {
		t.Fatalf("start after the issuer came up: %v", err)
	}
	if err := s.CheckIssuer(ctx); err != nil {
		t.Fatal(err)
	}
}
