package websession

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	tokA = "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	tokR = "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
)

// api stands in for the real APIs: it reports what reached it.
type api struct {
	auth, body, session string
	calls               int
	answer              func(w http.ResponseWriter)
}

func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.calls++
	a.auth = r.Header.Get("Authorization")
	a.session = r.Header.Get(Header)
	b, _ := io.ReadAll(r.Body)
	a.body = string(b)
	if a.answer != nil {
		a.answer(w)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func tokens(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"access_token":"` + tokA + `","refresh_token":"` + tokR + `","access_expires_at":1,"refresh_expires_at":4102444800000,"server_time":0,"user":{"id":"u"}}`))
}

func do(a *api, method, path string, edit func(*http.Request)) *http.Response {
	r := httptest.NewRequest(method, "https://vault.test"+path, strings.NewReader(`{"x":1}`))
	if edit != nil {
		edit(r)
	}
	w := httptest.NewRecorder()
	Wrap(a).ServeHTTP(w, r)
	return w.Result()
}

func session(s string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(Header, s) }
}

func TestSignInMovesTokensToCookies(t *testing.T) {
	a := &api{answer: tokens}
	res := do(a, "POST", "/core/v1/auth/oidc/exchange", session(Admin))
	body, _ := io.ReadAll(res.Body)
	if strings.Contains(string(body), tokA) || strings.Contains(string(body), tokR) {
		t.Fatalf("a token reached the page: %s", body)
	}
	var set map[string]any
	if json.Unmarshal(body, &set) != nil || set["access_token"] != "" || set["refresh_token"] != "" || set["user"] == nil {
		t.Fatalf("body lost its shape: %s", body)
	}
	got := map[string]*http.Cookie{}
	for _, c := range res.Cookies() {
		got[c.Name] = c
	}
	ac, rc := got["__Host-mv-admin-access"], got["__Secure-mv-admin-refresh"]
	if ac == nil || rc == nil || len(got) != 2 {
		t.Fatalf("cookies: %v", res.Header.Values("Set-Cookie"))
	}
	for _, c := range []*http.Cookie{ac, rc} {
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteStrictMode || c.Domain != "" {
			t.Errorf("%s is not locked down: %v", c.Name, c)
		}
	}
	if ac.Value != tokA || ac.Path != "/" || rc.Value != tokR || rc.Path != refreshPath {
		t.Errorf("cookie values or paths: %v %v", ac, rc)
	}
	if a.session != "" {
		t.Error("the session header reached the API")
	}
}

func TestFailedSignInSetsNothing(t *testing.T) {
	a := &api{answer: func(w http.ResponseWriter) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"code":"invalid_email_code"}`))
	}}
	res := do(a, "POST", "/core/v1/auth/email/verify", session(App))
	if res.StatusCode != 401 || len(res.Cookies()) != 0 {
		t.Fatalf("status %d cookies %v", res.StatusCode, res.Cookies())
	}
}

func TestMalformedTokenAnswerIsNotPassedOn(t *testing.T) {
	a := &api{answer: func(w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"access_token":"short","refresh_token":"` + tokR + `"}`))
	}}
	res := do(a, "POST", "/core/v1/auth/passkey/finish", session(App))
	body, _ := io.ReadAll(res.Body)
	if res.StatusCode != 502 || strings.Contains(string(body), tokR) {
		t.Fatalf("status %d body %s", res.StatusCode, body)
	}
}

func TestCookieBecomesBearer(t *testing.T) {
	a := &api{}
	do(a, "POST", "/api/v1/items/x/played", func(r *http.Request) {
		r.Header.Set(Header, App)
		r.AddCookie(&http.Cookie{Name: "__Host-mv-app-access", Value: tokA})
	})
	if a.auth != "Bearer "+tokA {
		t.Fatalf("Authorization = %q", a.auth)
	}
	// The other session's cookie is not this session's credential.
	a = &api{}
	do(a, "GET", "/core/v1/me", func(r *http.Request) {
		r.Header.Set(Header, Admin)
		r.AddCookie(&http.Cookie{Name: "__Host-mv-app-access", Value: tokA})
	})
	if a.auth != "" {
		t.Fatalf("the admin session used the media pages' cookie: %q", a.auth)
	}
}

func TestRefreshReadsTheCookie(t *testing.T) {
	a := &api{answer: tokens}
	res := do(a, "POST", refreshPath, func(r *http.Request) {
		r.Header.Set(Header, App)
		r.AddCookie(&http.Cookie{Name: "__Secure-mv-app-refresh", Value: tokR})
	})
	if a.body != `{"refresh_token":"`+tokR+`"}` || len(res.Cookies()) != 2 {
		t.Fatalf("body %q cookies %v", a.body, res.Cookies())
	}
	a = &api{answer: tokens}
	res = do(a, "POST", refreshPath, session(App))
	if res.StatusCode != 401 || a.calls != 0 {
		t.Fatalf("refresh without a cookie: status %d calls %d", res.StatusCode, a.calls)
	}
	a = &api{answer: func(w http.ResponseWriter) { w.WriteHeader(401) }}
	res = do(a, "POST", refreshPath, func(r *http.Request) {
		r.Header.Set(Header, App)
		r.AddCookie(&http.Cookie{Name: "__Secure-mv-app-refresh", Value: tokR})
	})
	if cs := res.Cookies(); len(cs) != 2 || cs[0].Value != "" || cs[1].Value != "" {
		t.Fatalf("a refused refresh keeps its cookies: %v", cs)
	}
}

func TestSignOutClearsCookies(t *testing.T) {
	a := &api{}
	res := do(a, "POST", signOutPath, func(r *http.Request) {
		r.Header.Set(Header, Admin)
		r.AddCookie(&http.Cookie{Name: "__Host-mv-admin-access", Value: tokA})
	})
	cs := res.Cookies()
	if a.auth != "Bearer "+tokA || len(cs) != 2 || cs[0].Value != "" || cs[1].Value != "" {
		t.Fatalf("auth %q cookies %v", a.auth, cs)
	}
}

func TestRefusals(t *testing.T) {
	withCookie := func(name string) func(*http.Request) {
		return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: name, Value: tokA}) }
	}
	for name, tc := range map[string]struct {
		method, path string
		edit         []func(*http.Request)
		status       int
	}{
		"unknown session":       {"GET", "/core/v1/me", []func(*http.Request){session("root")}, 400},
		"header and bearer":     {"GET", "/core/v1/me", []func(*http.Request){session(App), func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tokA) }}, 400},
		"cross-site fetch":      {"POST", "/core/v1/auth/sign-out", []func(*http.Request){session(App), func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "cross-site") }}, 403},
		"same-site is not same": {"POST", "/core/v1/auth/sign-out", []func(*http.Request){session(App), func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-site") }}, 403},
		"foreign origin":        {"POST", "/core/v1/auth/sign-out", []func(*http.Request){session(App), func(r *http.Request) { r.Header.Set("Origin", "https://evil.test") }}, 403},
		"app on video admin":    {"GET", "/api/v1/admin/users", []func(*http.Request){session(App), withCookie("__Host-mv-app-access")}, 403},
		"app on audio admin":    {"GET", "/v1/admin/status", []func(*http.Request){session(App), withCookie("__Host-mv-app-access")}, 403},
	} {
		t.Run(name, func(t *testing.T) {
			a := &api{}
			res := do(a, tc.method, tc.path, func(r *http.Request) {
				for _, e := range tc.edit {
					e(r)
				}
			})
			if res.StatusCode != tc.status || a.calls != 0 {
				t.Fatalf("status %d, API calls %d", res.StatusCode, a.calls)
			}
		})
	}
}

func TestWithoutTheHeader(t *testing.T) {
	cookie := func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "__Host-mv-app-access", Value: tokA}) }
	sameOrigin := func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "same-origin") }
	for name, tc := range map[string]struct {
		method, path string
		edit         []func(*http.Request)
		want         string
	}{
		"a media element's GET":      {"GET", "/v1/music/tracks/x/audio", []func(*http.Request){cookie, sameOrigin}, "Bearer " + tokA},
		"a write is never cookie":    {"POST", "/v1/me/plays", []func(*http.Request){cookie, sameOrigin}, ""},
		"a navigation":               {"GET", "/v1/music/tracks/x/audio", []func(*http.Request){cookie, func(r *http.Request) { r.Header.Set("Sec-Fetch-Site", "none") }}, ""},
		"no fetch metadata":          {"GET", "/v1/music/tracks/x/audio", []func(*http.Request){cookie}, ""},
		"admin routes":               {"GET", "/v1/admin/status", []func(*http.Request){cookie, sameOrigin}, ""},
		"an app's bearer is its own": {"GET", "/core/v1/me", []func(*http.Request){cookie, sameOrigin, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+tokR) }}, "Bearer " + tokR},
		"the admin cookie alone":     {"GET", "/core/v1/me", []func(*http.Request){sameOrigin, func(r *http.Request) { r.AddCookie(&http.Cookie{Name: "__Host-mv-admin-access", Value: tokA}) }}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			a := &api{}
			do(a, tc.method, tc.path, func(r *http.Request) {
				for _, e := range tc.edit {
					e(r)
				}
			})
			if a.calls != 1 || a.auth != tc.want {
				t.Fatalf("calls %d, Authorization %q, want %q", a.calls, a.auth, tc.want)
			}
		})
	}
}

// rotating stands in for core/auth's refresh: each refresh token works
// once, and presenting a used one again revokes the session.
type rotating struct {
	mu      sync.Mutex
	current string
	revoked bool
	calls   atomic.Int32
}

func (a *rotating) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.calls.Add(1)
	var in struct {
		RefreshToken string `json:"refresh_token"`
	}
	_ = json.NewDecoder(r.Body).Decode(&in)
	// Long enough for every other tab's request to arrive meanwhile.
	time.Sleep(100 * time.Millisecond)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.revoked || in.RefreshToken != a.current {
		a.revoked = true
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	a.current = strings.Repeat("C", 43)
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"access_token":"` + tokA + `","refresh_token":"` + a.current + `","access_expires_at":1,"refresh_expires_at":4102444800000,"server_time":0}`))
}

func refreshWith(h http.Handler, token string) *http.Response {
	r := httptest.NewRequest("POST", "https://vault.test"+refreshPath, nil)
	r.Header.Set(Header, App)
	r.AddCookie(&http.Cookie{Name: refreshCookie(App), Value: token})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Result()
}

func TestRefreshesTogetherRotateOnce(t *testing.T) {
	a := &rotating{current: tokR}
	h := Wrap(a)
	var wg sync.WaitGroup
	results := make([]*http.Response, 20)
	for i := range results {
		wg.Go(func() { results[i] = refreshWith(h, tokR) })
	}
	wg.Wait()
	if n := a.calls.Load(); n != 1 {
		t.Errorf("%d refreshes reached the API, want 1", n)
	}
	for i, res := range results {
		var got string
		for _, c := range res.Cookies() {
			if c.Name == refreshCookie(App) {
				got = c.Value
			}
		}
		if res.StatusCode != 200 || got != a.current {
			t.Errorf("tab %d: %d with refresh cookie %q, want 200 and %q", i, res.StatusCode, got, a.current)
		}
	}
	if a.revoked {
		t.Fatal("the session was revoked")
	}
	// Once answered, the old token is checked as always: a reuse.
	if res := refreshWith(h, tokR); res.StatusCode != 401 || !a.revoked {
		t.Errorf("a used token after the flight: %d, revoked %v", res.StatusCode, a.revoked)
	}
}
