package server

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/mail/mailtest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

func TestSetupSignIn(t *testing.T) {
	srv, err := mailtest.New(mailtest.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	dir := t.TempDir()
	ca := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(ca, srv.CAPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	data := t.TempDir()
	cfg, err := config.LoadServer(func(k string) string {
		return map[string]string{
			"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_KEY_FILE": testKeyFile(t), "MEDIAVAULT_STORE": "fs", "MEDIAVAULT_STORE_DIR": t.TempDir(), "MEDIAVAULT_PUBLIC_URL": "https://media.example.com",
			"MEDIAVAULT_SMTP_ADDR": srv.Addr, "MEDIAVAULT_SMTP_FROM": "noreply@example.com", "MEDIAVAULT_SMTP_CA_FILE": ca,
		}[k]
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ac := auth.DefaultConfig()
	if err := setupSignIn(ctx, cfg, &ac, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if ac.Mailer == nil || ac.Passkeys == nil || ac.HMACKey == (vault.Key{}) {
		t.Fatalf("mailer %v passkeys %v", ac.Mailer, ac.Passkeys)
	}
	// The key comes from the key file: nothing is written to the data
	// directory.
	if ents, err := os.ReadDir(data); err != nil || len(ents) != 0 {
		t.Fatalf("data directory %v %v", ents, err)
	}
	ac.Mailer.SendSignInCode("ada@example.com", "12345678", auth.EmailCodeTTL)
	if m, ok := srv.Wait(10 * time.Second); !ok || m.Code() != "12345678" || !m.TLS {
		t.Fatalf("message %+v %v", m, ok)
	}

	// An IP public URL: passkeys off; no relay: email off.
	cfg.PublicURL, cfg.SignIn.SMTP = "http://127.0.0.1:8080", config.SMTP{}
	ac = auth.DefaultConfig()
	if err := setupSignIn(ctx, cfg, &ac, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if ac.Mailer != nil || ac.Passkeys != nil {
		t.Fatal("methods on without configuration")
	}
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

// TestLoadConfigNeedsKeyFile: serve refuses to start without the key file,
// naming the variable among the other problems.
func TestLoadConfigNeedsKeyFile(t *testing.T) {
	_, err := LoadConfig(func(k string) string { return map[string]string{"MEDIAVAULT_LOG_FORMAT": "xml"}[k] })
	if err == nil || !strings.Contains(err.Error(), "MEDIAVAULT_KEY_FILE: required") || !strings.Contains(err.Error(), "MEDIAVAULT_LOG_FORMAT") {
		t.Fatalf("%v", err)
	}
	if _, err := Start(context.Background(), Config{DataDir: t.TempDir()}, "test", slog.New(slog.DiscardHandler), nil, []coregen.ServiceName{coregen.ServiceNameVideo}); err == nil || !strings.Contains(err.Error(), "MEDIAVAULT_KEY_FILE") {
		t.Fatalf("Start without a keyring: %v", err)
	}
}
