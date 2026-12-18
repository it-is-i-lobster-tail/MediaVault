package ctl

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeServer implements just enough of the MediaVault API for the CLI tests.
type fakeServer struct {
	t   *testing.T
	srv *httptest.Server
	cfg string // the CLI's config dir, to observe what is on disk

	mu                       sync.Mutex
	redirect, state, chall   string
	access, refresh          string
	accessTTL                time.Duration
	gen, refreshCalls, nItem int
	onAuthed                 func(token string)

	// For the playback tests (playback_test.go): more routes, access
	// tokens of further devices (token -> device id), and overrides of the
	// item list and item detail.
	mux        *http.ServeMux
	authed     func(http.HandlerFunc) http.HandlerFunc
	extra      map[string]string
	listItems  func(q url.Values) []any
	itemDetail func(id string) (any, bool)
	urls       []string // every request URI, to check no token is in one
	// prefix, when set, mounts the whole API below this path (a reverse
	// proxy's path prefix); a request outside it is a 404 and recorded.
	prefix     string
	unprefixed []string
	meAdmin    bool // GET /me says the caller is an admin
}

// base is the server URL the CLI is given, prefix included.
func (f *fakeServer) base() string { return f.srv.URL + f.prefix }

func newFake(t *testing.T) *fakeServer {
	f := &fakeServer{t: t, cfg: t.TempDir(), accessTTL: 15 * time.Minute, nItem: 23}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /core/v1/auth/oidc/start", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RedirectURI    string `json:"redirect_uri"`
			State          string `json:"state"`
			CodeChallenge  string `json:"code_challenge"`
			DevicePlatform string `json:"device_platform"`
		}
		decode(r, &req)
		if !strings.HasPrefix(req.RedirectURI, "http://127.0.0.1:") || req.DevicePlatform != "cli" || len(req.CodeChallenge) != 43 {
			problem(w, 400, "Bad request", "bad start", "invalid_request")
			return
		}
		f.mu.Lock()
		f.redirect, f.state, f.chall = req.RedirectURI, req.State, req.CodeChallenge
		f.mu.Unlock()
		writeJSON(w, 200, map[string]any{"authorization_url": f.base() + "/authorize"})
	})
	mux.HandleFunc("GET /authorize", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		u := f.redirect + "?" + url.Values{"code": {"login-code"}, "state": {f.state}}.Encode()
		f.mu.Unlock()
		http.Redirect(w, r, u, http.StatusFound)
	})
	mux.HandleFunc("POST /core/v1/auth/oidc/exchange", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Code         string `json:"code"`
			CodeVerifier string `json:"code_verifier"`
		}
		decode(r, &req)
		sum := sha256.Sum256([]byte(req.CodeVerifier))
		f.mu.Lock()
		defer f.mu.Unlock()
		if req.Code != "login-code" || base64.RawURLEncoding.EncodeToString(sum[:]) != f.chall {
			problem(w, 403, "Forbidden", "bad code or verifier", "invalid_grant")
			return
		}
		writeJSON(w, 200, f.issueLocked())
	})
	mux.HandleFunc("POST /core/v1/auth/refresh", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			RefreshToken string `json:"refresh_token"`
		}
		decode(r, &req)
		f.mu.Lock()
		defer f.mu.Unlock()
		f.refreshCalls++
		if req.RefreshToken == "" || req.RefreshToken != f.refresh {
			f.refresh = "" // reuse revokes the session
			problem(w, 401, "Unauthorized", "refresh token not valid", "invalid_refresh_token")
			return
		}
		writeJSON(w, 200, f.issueLocked())
	})
	authed := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			tok, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			f.mu.Lock()
			ok := tok != "" && (tok == f.access || f.extra[tok] != "")
			cb := f.onAuthed
			f.mu.Unlock()
			if !ok {
				problem(w, 401, "Unauthorized", "no valid access token", "unauthorized")
				return
			}
			if cb != nil {
				cb(tok)
			}
			h(w, r)
		}
	}
	mux.HandleFunc("GET /core/v1/me", authed(func(w http.ResponseWriter, r *http.Request) {
		u := user()
		f.mu.Lock()
		u["is_admin"] = f.meAdmin
		f.mu.Unlock()
		writeJSON(w, 200, u)
	}))
	mux.HandleFunc("GET /api/v1/libraries", authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"items": []any{map[string]any{"id": libID, "name": "Films", "kind": "movies", "created_at": 1, "updated_at": 1}}, "next_cursor": nil})
	}))
	mux.HandleFunc("GET /api/v1/items", authed(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("library_id") != "" && q.Get("library_id") != libID {
			problem(w, 400, "Bad request", "unknown library", "invalid_parameter")
			return
		}
		if f.listItems != nil {
			writeJSON(w, 200, map[string]any{"items": f.listItems(q), "next_cursor": nil})
			return
		}
		start, _ := strconv.Atoi(q.Get("cursor"))
		limit, _ := strconv.Atoi(q.Get("limit"))
		if limit == 0 {
			limit = 50
		}
		var items []any
		end := min(start+limit, f.nItem)
		for i := start; i < end; i++ {
			items = append(items, map[string]any{
				"id": fmt.Sprintf("00000000-0000-4000-8000-%012d", i), "library_id": libID, "kind": "movie",
				"title": fmt.Sprintf("Film %02d", i), "sort_title": fmt.Sprintf("film %02d", i), "child_count": 0,
				"added_at": 1, "artwork": map[string]any{}, "user_data": map[string]any{"played": false, "play_count": 0, "favourite": false, "position_ms": 0},
			})
		}
		var next any
		if end < f.nItem {
			next = strconv.Itoa(end)
		}
		writeJSON(w, 200, map[string]any{"items": items, "next_cursor": next})
	}))
	mux.HandleFunc("GET /api/v1/items/{id}", authed(func(w http.ResponseWriter, r *http.Request) {
		if f.itemDetail != nil {
			if d, ok := f.itemDetail(r.PathValue("id")); ok {
				writeJSON(w, 200, d)
				return
			}
		}
		problem(w, 404, "Not found", "no such item", "item_not_found")
	}))
	f.mux, f.authed = mux, authed
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.urls = append(f.urls, r.URL.RequestURI())
		prefix := f.prefix
		f.mu.Unlock()
		if prefix != "" {
			rest, ok := strings.CutPrefix(r.URL.Path, prefix)
			if !ok || !strings.HasPrefix(rest, "/") {
				f.mu.Lock()
				f.unprefixed = append(f.unprefixed, r.URL.Path)
				f.mu.Unlock()
				http.NotFound(w, r)
				return
			}
			r2 := r.Clone(r.Context())
			r2.URL.Path, r2.URL.RawPath = rest, ""
			r = r2
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

const libID = "11111111-1111-4111-8111-111111111111"

func user() map[string]any {
	return map[string]any{"id": "22222222-2222-4222-8222-222222222222", "display_name": "Ann", "is_admin": false, "all_libraries": true, "created_at": 1}
}

func (f *fakeServer) issueLocked() map[string]any {
	f.gen++
	f.access, f.refresh = fmt.Sprintf("secret-access-%d", f.gen), fmt.Sprintf("secret-refresh-%d", f.gen)
	now := time.Now()
	return map[string]any{
		"access_token": f.access, "access_expires_at": now.Add(f.accessTTL).UnixMilli(),
		"refresh_token": f.refresh, "refresh_expires_at": now.Add(30 * 24 * time.Hour).UnixMilli(),
		"user":   user(),
		"device": map[string]any{"id": "33333333-3333-4333-8333-333333333333", "name": "test", "platform": "cli", "app_version": "dev", "created_at": 1, "last_seen_at": 1, "current": true},
	}
}

func decode(r *http.Request, v any) { json.NewDecoder(r.Body).Decode(v) }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func problem(w http.ResponseWriter, status int, title, detail, code string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"type": "about:blank", "title": title, "status": status, "detail": detail, "code": code})
}

type result struct {
	code           int
	stdout, stderr string
}

func (f *fakeServer) run(args ...string) result {
	var out, errb bytes.Buffer
	env := Env{
		Stdout: &out, Stderr: &errb, ConfigDir: f.cfg,
		Getenv: func(k string) string {
			if k == "MEDIAVAULT_CTL_SERVER" {
				return f.base()
			}
			return ""
		},
		OpenBrowser: func(u string) error {
			// The fake browser follows the issuer's redirect to the loopback callback.
			resp, err := http.Get(u)
			if err != nil {
				return err
			}
			resp.Body.Close()
			if resp.StatusCode != 200 {
				return fmt.Errorf("callback page: %d", resp.StatusCode)
			}
			return nil
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code := Run(ctx, args, env)
	return result{code, out.String(), errb.String()}
}

func (f *fakeServer) profilePath() string {
	return filepath.Join(f.cfg, "mediavaultctl", "default.json")
}

func (f *fakeServer) readProfile() profile {
	f.t.Helper()
	b, err := os.ReadFile(f.profilePath())
	if err != nil {
		f.t.Fatal(err)
	}
	var p profile
	if err := json.Unmarshal(b, &p); err != nil {
		f.t.Fatal(err)
	}
	return p
}

func noSecrets(t *testing.T, r result) {
	t.Helper()
	if strings.Contains(r.stdout+r.stderr, "secret-") {
		t.Errorf("output contains a token:\n%s\n%s", r.stdout, r.stderr)
	}
}

func TestLoginFlow(t *testing.T) {
	f := newFake(t)
	r := f.run("login", "--json", "--verbose")
	if r.code != 0 {
		t.Fatalf("login exit %d: %s", r.code, r.stderr)
	}
	noSecrets(t, r)
	st, err := os.Stat(f.profilePath())
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("profile mode %v, want 0600", st.Mode().Perm())
	}
	dst, _ := os.Stat(filepath.Dir(f.profilePath()))
	if dst.Mode().Perm() != 0o700 {
		t.Errorf("dir mode %v, want 0700", dst.Mode().Perm())
	}
	p := f.readProfile()
	if p.RefreshToken != "secret-refresh-1" || p.Server != f.srv.URL {
		t.Errorf("profile = %+v", p)
	}
	r = f.run("whoami")
	if r.code != 0 || !strings.Contains(r.stdout, "Ann") {
		t.Fatalf("whoami: %d %s %s", r.code, r.stdout, r.stderr)
	}
	noSecrets(t, r)
}

func TestLoginErrorParam(t *testing.T) {
	f := newFake(t)
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, ConfigDir: f.cfg, Getenv: func(string) string { return "" },
		OpenBrowser: func(string) error {
			f.mu.Lock()
			u := f.redirect + "?" + url.Values{"error": {"access_denied"}, "state": {f.state}}.Encode()
			f.mu.Unlock()
			resp, err := http.Get(u)
			if err == nil {
				resp.Body.Close()
			}
			return err
		}}
	code := Run(context.Background(), []string{"--server", f.srv.URL, "login"}, env)
	if code != ExitAuth || !strings.Contains(errb.String(), "access_denied") {
		t.Fatalf("exit %d, stderr %s", code, errb.String())
	}
}

// TestLoginOpenerFailingLate: a browser opener that fails after the
// callback has arrived must not write to Stderr once login has returned
// (the race detector catches the late write; the output check catches it
// without -race).
func TestLoginOpenerFailingLate(t *testing.T) {
	f := newFake(t)
	var out, errb bytes.Buffer
	openerDone := make(chan struct{})
	env := Env{Stdout: &out, Stderr: &errb, ConfigDir: f.cfg, Getenv: func(string) string { return "" },
		OpenBrowser: func(u string) error {
			defer close(openerDone)
			resp, err := http.Get(u)
			if err != nil {
				return err
			}
			resp.Body.Close()
			time.Sleep(200 * time.Millisecond)
			return errors.New("opener gave up late")
		}}
	code := Run(context.Background(), []string{"--server", f.srv.URL, "login"}, env)
	if code != 0 {
		t.Fatalf("login: exit %d, stderr %s", code, errb.String())
	}
	<-openerDone
	time.Sleep(50 * time.Millisecond)
	if strings.Contains(errb.String(), "could not open a browser") {
		t.Errorf("opener error written after login returned: %s", errb.String())
	}
}

// signIn logs in and returns with a valid profile on disk.
func signIn(t *testing.T, f *fakeServer) {
	t.Helper()
	if r := f.run("login"); r.code != 0 {
		t.Fatalf("login: %s", r.stderr)
	}
}

func TestRefreshBeforeExpiry(t *testing.T) {
	f := newFake(t)
	f.accessTTL = 30 * time.Second // inside the 60 s window
	signIn(t, f)
	f.accessTTL = 15 * time.Minute
	r := f.run("whoami")
	if r.code != 0 {
		t.Fatalf("whoami: %s", r.stderr)
	}
	if f.refreshCalls != 1 {
		t.Errorf("refresh calls = %d, want 1", f.refreshCalls)
	}
	if p := f.readProfile(); p.RefreshToken != "secret-refresh-2" {
		t.Errorf("rotated refresh token not stored: %q", p.RefreshToken)
	}
}

func TestRefreshOn401PersistsBeforeRetry(t *testing.T) {
	f := newFake(t)
	signIn(t, f)
	f.mu.Lock()
	f.access = "server-forgot-it" // the stored access token is now rejected
	f.mu.Unlock()
	var sawPersisted bool
	f.onAuthed = func(string) {
		b, _ := os.ReadFile(f.profilePath())
		sawPersisted = strings.Contains(string(b), "secret-refresh-2")
	}
	r := f.run("whoami")
	if r.code != 0 {
		t.Fatalf("whoami: %s", r.stderr)
	}
	if f.refreshCalls != 1 || !sawPersisted {
		t.Errorf("refresh calls %d, persisted before retry %v", f.refreshCalls, sawPersisted)
	}
}

func TestRefreshRevoked(t *testing.T) {
	f := newFake(t)
	signIn(t, f)
	f.mu.Lock()
	f.access, f.refresh = "x", "y"
	f.mu.Unlock()
	r := f.run("whoami")
	if r.code != ExitAuth {
		t.Fatalf("exit %d, want %d: %s", r.code, ExitAuth, r.stderr)
	}
	if p := f.readProfile(); p.RefreshToken != "" {
		t.Error("dead refresh token kept")
	}
}

func TestNotSignedIn(t *testing.T) {
	f := newFake(t)
	r := f.run("whoami")
	if r.code != ExitAuth || !strings.Contains(r.stderr, "Unauthorized: no valid access token (unauthorized)") {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
}

func TestItemsAll(t *testing.T) {
	f := newFake(t)
	signIn(t, f)
	r := f.run("items", "--library", "films", "--limit", "5", "--all", "--json")
	if r.code != 0 {
		t.Fatalf("items: %s", r.stderr)
	}
	var page struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &page); err != nil {
		t.Fatalf("not one JSON document: %v\n%s", err, r.stdout)
	}
	seen := map[string]bool{}
	for _, it := range page.Items {
		seen[it.ID] = true
	}
	if len(page.Items) != 23 || len(seen) != 23 || page.NextCursor != nil {
		t.Errorf("got %d items (%d unique)", len(page.Items), len(seen))
	}
	r = f.run("items", "--limit", "5")
	if r.code != 0 || strings.Count(r.stdout, "\n") != 6 || !strings.Contains(r.stderr, "--all") {
		t.Errorf("one page text: %q %q", r.stdout, r.stderr)
	}
}

func TestProblemRendering(t *testing.T) {
	f := newFake(t)
	signIn(t, f)
	r := f.run("item", "00000000-0000-4000-8000-000000000999")
	if r.code != ExitFailure || !strings.Contains(r.stderr, "Not found: no such item (item_not_found)") {
		t.Fatalf("exit %d: %q", r.code, r.stderr)
	}
	if r := f.run("items", "--kind", "film"); r.code != ExitUsage {
		t.Errorf("bad kind exit %d", r.code)
	}
	if r := f.run("items", "--library", "nope"); r.code != ExitFailure || !strings.Contains(r.stderr, `no library named "nope"`) {
		t.Errorf("unknown library: %d %s", r.code, r.stderr)
	}
}

func TestLockExcludes(t *testing.T) {
	s := &store{path: filepath.Join(t.TempDir(), "p.json")}
	unlock, err := s.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := s.lock(ctx); err == nil {
		t.Fatal("second lock succeeded while the first is held")
	}
	unlock()
	unlock2, err := s.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	unlock2()
}

// TestConfigDirHonoursXDG: an absolute XDG_CONFIG_HOME holds the profiles on
// every platform (os.UserConfigDir ignores it on macOS); a relative one is
// ignored, as the XDG specification says.
func TestConfigDirHonoursXDG(t *testing.T) {
	x := t.TempDir()
	env := func(v string) func(string) string {
		return func(k string) string {
			if k == "XDG_CONFIG_HOME" {
				return v
			}
			return ""
		}
	}
	if d, err := configDir(env(x)); err != nil || d != x {
		t.Errorf("configDir = %q, %v; want %q", d, err, x)
	}
	want, werr := os.UserConfigDir()
	if d, err := configDir(env("relative/dir")); d != want || (err == nil) != (werr == nil) {
		t.Errorf("relative XDG_CONFIG_HOME: %q, %v; want %q", d, err, want)
	}
	c := &cmdCtx{env: Env{Getenv: env(x)}, g: globals{profile: "p1"}}
	st, err := c.store()
	if err != nil {
		t.Fatal(err)
	}
	if st.path != filepath.Join(x, "mediavaultctl", "p1.json") {
		t.Errorf("store path %q", st.path)
	}
}
