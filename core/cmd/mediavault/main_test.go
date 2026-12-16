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
	"strings"
	"sync"
	"testing"
	"time"

	audiocore "github.com/it-is-i-lobster-tail/mediavault/audio/core"
	audio "github.com/it-is-i-lobster-tail/mediavault/audio/server"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/shared/transport/tlstest"
	video "github.com/it-is-i-lobster-tail/mediavault/video/server"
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

func audioConfig(t *testing.T) *audio.Config {
	t.Helper()
	lab := tlstest.NewLab(t, tlstest.Options{})
	d := t.TempDir()
	for _, sub := range []string{"state", "backup", "exchange", "scratch", "media"} {
		if err := os.Mkdir(filepath.Join(d, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	op := lab.Operator(t, "urn:neptone:operator:primary")
	boot, _ := json.Marshal(audiocore.Enrollment{URI: op.URI, Fingerprint: op.Fingerprint, AccountID: "operator", Role: "operator"})
	if err := os.WriteFile(filepath.Join(d, "bootstrap.json"), boot, 0o600); err != nil {
		t.Fatal(err)
	}
	c := audio.Config{Listen: "127.0.0.1:0", ServerName: lab.Name, StateDir: d + "/state", BackupDir: d + "/backup",
		ExchangeDir: d + "/exchange", TLSDir: lab.Dir, ScratchDir: d + "/scratch",
		Libraries: map[string]string{"demo": d + "/media"}, BackupIntervalSeconds: 3600}
	init := c
	init.BootstrapFile = filepath.Join(d, "bootstrap.json")
	if err := audio.Initialize(init); err != nil {
		t.Fatal(err)
	}
	return &c
}

func TestOneServer(t *testing.T) {
	data, media := t.TempDir(), t.TempDir()
	env := map[string]string{
		"CUEMARKD_DATA_DIR":    data,
		"CUEMARKD_MEDIA_ROOTS": "films=" + media,
		"CUEMARKD_WORKER_URL":  "http://127.0.0.1:1",
		"CUEMARKD_LISTEN":      "127.0.0.1:0",
		"CUEMARKD_WATCH":       "off",
	}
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
	go func() { done <- serve(ctx, ln, vcfg, acfg, slog.New(slog.DiscardHandler)) }()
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

	// The audio side opens in the background; wait for it.
	deadline := time.Now().Add(20 * time.Second)
	for {
		st, body := get("/v1/libraries", ts.AccessToken)
		if st == 200 {
			break
		}
		if st != 503 || !strings.Contains(body, "service_unavailable") || time.Now().After(deadline) {
			t.Fatalf("audio not ready: %d %s", st, body)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// One sign-in, both products.
	if st, body := get("/api/v1/me", ts.AccessToken); st != 200 || !strings.Contains(body, ts.UserID) {
		t.Fatalf("video /me: %d %s", st, body)
	}
	if st, body := get("/v1/me", ts.AccessToken); st != 200 || !strings.Contains(body, ts.DeviceID) || strings.Contains(body, "certificate\"") {
		t.Fatalf("audio /me: %d %s", st, body)
	}
	for _, c := range []struct {
		path, tok, code string
		status          int
	}{
		{"/v1/libraries", "", "token_required", 401},
		{"/v1/libraries", strings.Repeat("A", 43), "invalid_token", 401},
		{"/v1/admin/status", ts.AccessToken, "operator_required", 403},
	} {
		if st, body := get(c.path, c.tok); st != c.status || !strings.Contains(body, c.code) {
			t.Errorf("%s: %d %s, want %d %s", c.path, st, body, c.status, c.code)
		}
	}
}

func TestVideoOnly(t *testing.T) {
	env := map[string]string{
		"CUEMARKD_DATA_DIR":    t.TempDir(),
		"CUEMARKD_MEDIA_ROOTS": "films=" + t.TempDir(),
		"CUEMARKD_WORKER_URL":  "http://127.0.0.1:1",
		"CUEMARKD_WATCH":       "off",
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
	go func() { done <- serve(ctx, ln, vcfg, nil, slog.New(slog.DiscardHandler)) }()
	res, err := http.Get("http://" + ln.Addr().String() + "/v1/libraries")
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	if res.StatusCode != 503 {
		t.Errorf("/v1 without audio: %d", res.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
