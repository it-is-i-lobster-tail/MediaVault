package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/core/websession"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audioserver"
	video "github.com/it-is-i-lobster-tail/mediavault/video/server"
	webhost "github.com/it-is-i-lobster-tail/mediavault/webApp/host"
)

type mailbox struct {
	mu   sync.Mutex
	code string
}

func (m *mailbox) SendSignInCode(_, code string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.code = code
}
func (m *mailbox) SendNothing() {}

// signIn makes a user in the video database and signs a device in by
// email code, before the server opens the database.
func signIn(t *testing.T, cfg video.Config) auth.TokenSet {
	t.Helper()
	ctx := context.Background()
	d, err := video.OpenDB(ctx, cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	m := &mailbox{}
	ac := video.AuthConfig(cfg)
	ac.Mailer = m
	s, err := auth.New(d, ac, nil, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "Ada", Email: "ada@example.com"}); err != nil {
		t.Fatal(err)
	}
	id, err := s.EmailStart(ctx, "ada@example.com")
	if err != nil {
		t.Fatal(err)
	}
	m.mu.Lock()
	code := m.code
	m.mu.Unlock()
	ts, err := s.EmailVerify(ctx, id, "ada@example.com", code, auth.DeviceParams{Name: "phone", Platform: "ios"}, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

// testKeyFile writes a new key file outside every data directory and
// returns its path.
func testKeyFile(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "keys")
	if err := os.WriteFile(p, vault.GenerateKeyFile(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func audioConfig(t *testing.T) *audioserver.Config {
	t.Helper()
	d := t.TempDir()
	for _, sub := range []string{"state", "exchange", "scratch", "media"} {
		if err := os.Mkdir(filepath.Join(d, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return &audioserver.Config{StateDir: d + "/state", ExchangeDir: d + "/exchange", ScratchDir: d + "/scratch",
		Libraries: map[string]string{"demo": d + "/media"}}
}

// postgresEnv points env at a fresh Postgres schema on the Postgres run,
// where the one server keeps video and audio.
func postgresEnv(t *testing.T, env map[string]string) {
	t.Helper()
	if db.TestPostgresURL() == "" {
		return
	}
	dsn, drop, err := db.NewTestPostgresSchema(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(drop)
	file := filepath.Join(t.TempDir(), "postgres-url")
	if err := os.WriteFile(file, []byte(dsn), 0600); err != nil {
		t.Fatal(err)
	}
	env["MEDIAVAULT_DATABASE"], env["MEDIAVAULT_POSTGRES_URL_FILE"] = "postgres", file
}

func TestOneServer(t *testing.T) {
	data, media := t.TempDir(), t.TempDir()
	env := map[string]string{
		"MEDIAVAULT_DATA_DIR":    data,
		"MEDIAVAULT_KEY_FILE":    testKeyFile(t),
		"MEDIAVAULT_MEDIA_ROOTS": "films=" + media,
		"MEDIAVAULT_MEDIA_URL":   "http://127.0.0.1:1",
		"MEDIAVAULT_LISTEN":      "127.0.0.1:0",
		"MEDIAVAULT_VIDEO_WATCH": "off",
	}
	postgresEnv(t, env)
	vcfg, err := video.LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	ts := signIn(t, vcfg)
	acfg := audioConfig(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + ln.Addr().String()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	webDir := t.TempDir()
	for name, body := range map[string]string{"index.html": "media pages", "admin/index.html": "admin console"} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(webDir, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(webDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	web, err := webhost.Open(webDir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { web.Close() })
	go func() { done <- serve(ctx, ln, vcfg, acfg, web, slog.New(slog.DiscardHandler)) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("serve: %v", err)
			}
		case <-time.After(30 * time.Second):
			t.Error("serve did not stop")
		}
	})

	get := func(path, tok string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest("GET", base+path, nil)
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	if st, body := get("/v1/libraries", ts.AccessToken); st != 200 {
		t.Fatalf("audio libraries: %d %s", st, body)
	}

	// One sign-in, both products.
	if st, body := get("/core/v1/me", ts.AccessToken); st != 200 || !strings.Contains(body, ts.UserID) {
		t.Fatalf("core /me: %d %s", st, body)
	}
	for _, c := range []struct {
		path, tok, code string
		status          int
	}{
		{"/v1/libraries", "", "unauthenticated", 401},
		{"/v1/libraries", strings.Repeat("A", 43), "unauthenticated", 401},
		{"/v1/admin/status", ts.AccessToken, "forbidden", 403},
	} {
		if st, body := get(c.path, c.tok); st != c.status || !strings.Contains(body, c.code) {
			t.Errorf("%s: %d %s, want %d %s", c.path, st, body, c.status, c.code)
		}
	}

	// The web app's pages, and API paths that stay the APIs' even when
	// nothing answers there.
	for path, want := range map[string]string{"/": "media pages", "/music": "media pages", "/admin": "admin console", "/admin/accounts": "admin console", "/core/v1/nothing": "unauthenticated", "/api/v1/nothing": "unauthenticated"} {
		if _, body := get(path, ""); !strings.Contains(body, want) {
			t.Errorf("%s: %s, want %s", path, body, want)
		}
	}

	// A browser session: the page names its session, the tokens travel
	// as cookies and never reach it.
	browser := func(method, path, session string, cookies ...*http.Cookie) (*http.Response, string) {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, nil)
		req.Header.Set(websession.Header, session)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res, string(b)
	}
	access := &http.Cookie{Name: "__Host-mv-app-access", Value: ts.AccessToken}
	if res, body := browser("GET", "/core/v1/me", websession.App, access); res.StatusCode != 200 || !strings.Contains(body, ts.UserID) {
		t.Fatalf("browser /me: %d %s", res.StatusCode, body)
	}
	if res, body := browser("GET", "/v1/libraries", websession.App, access); res.StatusCode != 200 {
		t.Fatalf("browser audio libraries: %d %s", res.StatusCode, body)
	}
	if res, body := browser("GET", "/core/v1/me", websession.Admin, access); res.StatusCode != 401 {
		t.Fatalf("the admin session took the media pages' cookie: %d %s", res.StatusCode, body)
	}
	res, body := browser("POST", "/core/v1/auth/refresh", websession.App, &http.Cookie{Name: "__Secure-mv-app-refresh", Value: ts.RefreshToken})
	if res.StatusCode != 200 || strings.Contains(body, `"access_token":"A`) || !strings.Contains(body, `"access_token":""`) || !strings.Contains(body, `"refresh_token":""`) {
		t.Fatalf("browser refresh: %d %s", res.StatusCode, body)
	}
	var fresh *http.Cookie
	for _, c := range res.Cookies() {
		if strings.Contains(body, c.Value) && c.Value != "" {
			t.Errorf("cookie %s is also in the body", c.Name)
		}
		if c.Name == "__Host-mv-app-access" {
			fresh = c
		}
	}
	if fresh == nil || fresh.Value == ts.AccessToken {
		t.Fatalf("refresh set no new access cookie: %v", res.Cookies())
	}
	if res, body := browser("GET", "/core/v1/me", websession.App, &http.Cookie{Name: fresh.Name, Value: fresh.Value}); res.StatusCode != 200 {
		t.Fatalf("after refresh: %d %s", res.StatusCode, body)
	}
	if res, _ := browser("POST", "/core/v1/auth/sign-out", websession.App, &http.Cookie{Name: fresh.Name, Value: fresh.Value}); res.StatusCode != 204 || len(res.Cookies()) != 2 {
		t.Fatalf("browser sign-out: %d %v", res.StatusCode, res.Cookies())
	}
	if res, _ := browser("GET", "/core/v1/me", websession.App, &http.Cookie{Name: fresh.Name, Value: fresh.Value}); res.StatusCode != 401 {
		t.Fatalf("signed out, still in: %d", res.StatusCode)
	}
}

func TestVideoOnly(t *testing.T) {
	env := map[string]string{
		"MEDIAVAULT_DATA_DIR":    t.TempDir(),
		"MEDIAVAULT_KEY_FILE":    testKeyFile(t),
		"MEDIAVAULT_MEDIA_ROOTS": "films=" + t.TempDir(),
		"MEDIAVAULT_MEDIA_URL":   "http://127.0.0.1:1",
		"MEDIAVAULT_VIDEO_WATCH": "off",
	}
	vcfg, err := video.LoadConfig(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- serve(ctx, ln, vcfg, nil, nil, slog.New(slog.DiscardHandler)) }()
	res, err := http.Get("http://" + ln.Addr().String() + "/v1/libraries")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 404 {
		t.Errorf("/v1 without audio: %d", res.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// TestLayoutDirs: the start-up layout covers both products, so a fast
// directory of one on the other's media device is warned about.
func TestLayoutDirs(t *testing.T) {
	vcfg, err := video.LoadConfig(func(k string) string {
		return map[string]string{"MEDIAVAULT_DATA_DIR": t.TempDir(), "MEDIAVAULT_KEY_FILE": testKeyFile(t), "MEDIAVAULT_MEDIA_ROOTS": "films=" + t.TempDir()}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	acfg := audioConfig(t)
	tiers := map[string]string{}
	media := map[string]bool{}
	for _, d := range layoutDirs(vcfg, acfg) {
		tiers[d.Setting] = string(d.Tier)
		media[d.Setting] = d.Media
	}
	for k, want := range map[string]string{"MEDIAVAULT_DATA_DIR": "fast", "MEDIAVAULT_MEDIA_ROOTS films": "cold", "state_dir": "fast", "scratch_dir": "fast", "libraries demo": "cold"} {
		if tiers[k] != want {
			t.Errorf("%s: tier %q, want %q (%v)", k, tiers[k], want, tiers)
		}
	}
	if !media["MEDIAVAULT_MEDIA_ROOTS films"] || !media["libraries demo"] || media["MEDIAVAULT_DATA_DIR"] {
		t.Errorf("media flags %v", media)
	}
	if n := len(layoutDirs(vcfg, nil)); n != 2 {
		t.Errorf("video alone: %d directories", n)
	}
}

// TestServerInfoServices: the binary's own start-up, from its settings,
// tells apps exactly the services it mounts: video always, the audio
// products with their configuration file, the web app with its build.
func TestServerInfoServices(t *testing.T) {
	all := []string{"video", "music", "audiobooks", "podcasts", "web"}
	for _, c := range []struct {
		audio, web bool
		want       []string
	}{
		{true, true, all},
		{false, false, all[:1]},
	} {
		env := map[string]string{
			"MEDIAVAULT_DATA_DIR":    t.TempDir(),
			"MEDIAVAULT_KEY_FILE":    testKeyFile(t),
			"MEDIAVAULT_MEDIA_ROOTS": "films=" + t.TempDir(),
			"MEDIAVAULT_MEDIA_URL":   "http://127.0.0.1:1",
			"MEDIAVAULT_VIDEO_WATCH": "off",
		}
		postgresEnv(t, env)
		if c.audio {
			b, err := json.Marshal(audioConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(t.TempDir(), "audio.json")
			if err := os.WriteFile(file, b, 0o600); err != nil {
				t.Fatal(err)
			}
			env["MEDIAVAULT_AUDIO_CONFIG"] = file
		}
		if c.web {
			dir := t.TempDir()
			for _, name := range []string{"index.html", "admin/index.html"} {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, name), []byte("pages"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			env["MEDIAVAULT_WEB_DIR"] = dir
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		env["MEDIAVAULT_LISTEN"] = ln.Addr().String()
		ln.Close()

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- runUntil(ctx, func(k string) string { return env[k] }, io.Discard) }()
		var info struct {
			Services []string `json:"services"`
		}
		for deadline := time.Now().Add(30 * time.Second); ; {
			res, err := http.Get("http://" + env["MEDIAVAULT_LISTEN"] + "/core/v1/server")
			if err == nil {
				err = json.NewDecoder(res.Body).Decode(&info)
				res.Body.Close()
				if err != nil || res.StatusCode != 200 {
					t.Fatalf("server info: %d %v", res.StatusCode, err)
				}
				break
			}
			select {
			case err := <-done:
				t.Fatalf("serve stopped: %v", err)
			case <-time.After(50 * time.Millisecond):
			}
			if time.Now().After(deadline) {
				t.Fatal("the server never answered")
			}
		}
		if !slices.Equal(info.Services, c.want) {
			t.Errorf("audio %v, web %v: services %v, want %v", c.audio, c.web, info.Services, c.want)
		}
		// Without a web app a page path is the APIs' answer, not a
		// handler with nothing behind it.
		if res, err := http.Get("http://" + env["MEDIAVAULT_LISTEN"] + "/"); err != nil {
			t.Errorf("GET /: %v", err)
		} else {
			res.Body.Close()
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}
