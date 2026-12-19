package websession_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth/oidctest"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/core/websession"
)

// TestReusedRefreshCookieEndsTheSession runs the cookie path against the
// real core API and auth service: a browser that presents a refresh cookie
// already rotated out must lose the whole session, as an app presenting a
// reused bearer refresh token does, since a stolen cookie replayed after
// the page refreshed looks exactly like this. The access cookie a refresh
// replaced keeps working only for the grace, and dies with the session.
func TestReusedRefreshCookieEndsTheSession(t *testing.T) {
	ctx := context.Background()
	d, err := db.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	is := oidctest.New()
	t.Cleanup(is.Close)
	cfg := auth.DefaultConfig()
	cfg.Issuer, cfg.ClientID, cfg.ClientSecret = is.URL, is.ClientID, is.ClientSecret
	cfg.CallbackURL = "https://vault.test/core/v1/auth/oidc/callback"
	cfg.Redirects = []string{"https://vault.test/callback"}
	cfg.HTTPClient = is.Client()
	svc, err := auth.New(d, cfg, time.Now, nil)
	if err != nil {
		t.Fatal(err)
	}
	host, err := httpapi.New(httpapi.Options{Auth: svc})
	if err != nil {
		t.Fatal(err)
	}
	// The web app is what holds a refresh cookie.
	web := []coregen.ServiceName{coregen.ServiceNameWeb}
	if _, err := authapi.Mount(host, authapi.Deps{Auth: svc, Access: access.New(d, nil, nil), Services: web, Limits: authapi.DefaultLimits(time.Now)}); err != nil {
		t.Fatal(err)
	}
	h := websession.Wrap(host.Handler())

	do := func(method, path, body string, cookies ...*http.Cookie) *http.Response {
		t.Helper()
		r := httptest.NewRequest(method, "https://vault.test"+path, strings.NewReader(body))
		r.Header.Set(websession.Header, websession.App)
		r.Header.Set("Sec-Fetch-Site", "same-origin")
		if body != "" {
			r.Header.Set("Content-Type", "application/json")
		}
		for _, c := range cookies {
			r.AddCookie(c)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w.Result()
	}
	// jar keeps the cookies an answer set, by name, as a browser would.
	jar := func(res *http.Response) (access, refresh *http.Cookie) {
		t.Helper()
		for _, c := range res.Cookies() {
			switch c.Name {
			case "__Host-mv-app-access":
				access = c
			case "__Secure-mv-app-refresh":
				refresh = c
			}
		}
		if access == nil || refresh == nil || access.Value == "" || refresh.Value == "" {
			t.Fatalf("status %d set no session cookies: %v", res.StatusCode, res.Header.Values("Set-Cookie"))
		}
		return access, refresh
	}
	signedIn := func(access *http.Cookie) int {
		t.Helper()
		return do("GET", "/core/v1/me", "", access).StatusCode
	}

	// Sign in: the broker flow, then the page redeems its login code.
	verifier, challenge := oidctest.PKCE()
	authURL, err := svc.OIDCStart(ctx, auth.StartParams{
		RedirectURI: "https://vault.test/callback", State: "s",
		CodeChallenge: challenge, CodeChallengeMethod: "S256",
		DeviceName: "browser", DevicePlatform: "other",
	})
	if err != nil {
		t.Fatal(err)
	}
	cb, err := is.Authorize(authURL)
	if err != nil {
		t.Fatal(err)
	}
	to, err := svc.OIDCCallback(ctx, cb.Query().Get("state"), cb.Query().Get("code"), cb.Query().Get("error"))
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(to)
	res := do("POST", "/core/v1/auth/oidc/exchange", `{"code":"`+u.Query().Get("code")+`","code_verifier":"`+verifier+`"}`)
	access1, refresh1 := jar(res)
	if st := signedIn(access1); st != http.StatusOK {
		t.Fatalf("signed in, /me: %d", st)
	}

	// The page refreshes: the refresh cookie rotates.
	res = do("POST", "/core/v1/auth/refresh", "", refresh1)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("refresh: %d", res.StatusCode)
	}
	access2, refresh2 := jar(res)
	if refresh2.Value == refresh1.Value || access2.Value == access1.Value {
		t.Fatal("refresh did not rotate the cookies")
	}
	if st := signedIn(access2); st != http.StatusOK {
		t.Fatalf("after refresh, /me: %d", st)
	}
	// A request sent with the old access cookie just before the refresh
	// landed still passes: the replaced token has a short grace.
	if st := signedIn(access1); st != http.StatusOK {
		t.Fatalf("right after refresh, the old access cookie: %d, want 200", st)
	}

	// The old refresh cookie comes back.
	res = do("POST", "/core/v1/auth/refresh", "", refresh1)
	if res.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused refresh cookie: %d, want 401", res.StatusCode)
	}
	if cs := res.Cookies(); len(cs) != 2 || cs[0].Value != "" || cs[1].Value != "" {
		t.Errorf("a refused refresh keeps its cookies: %v", res.Header.Values("Set-Cookie"))
	}
	// The session is gone, not just the replayed token.
	if st := signedIn(access2); st != http.StatusUnauthorized {
		t.Errorf("after reuse, the new access cookie: %d, want 401", st)
	}
	if st := signedIn(access1); st != http.StatusUnauthorized {
		t.Errorf("after reuse, the old access cookie: %d, want 401", st)
	}
	if st := do("POST", "/core/v1/auth/refresh", "", refresh2).StatusCode; st != http.StatusUnauthorized {
		t.Errorf("after reuse, the new refresh cookie: %d, want 401", st)
	}
}
