package main

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/mail/mailtest"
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
			"CUEMARKD_DATA_DIR": data, "CUEMARKD_PUBLIC_URL": "https://media.example.com",
			"CUEMARKD_SMTP_ADDR": srv.Addr, "CUEMARKD_SMTP_FROM": "noreply@example.com", "CUEMARKD_SMTP_CA_FILE": ca,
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
	if ac.Mailer == nil || ac.Passkeys == nil || len(ac.HMACKey) != 32 {
		t.Fatalf("mailer %v passkeys %v key %d", ac.Mailer, ac.Passkeys, len(ac.HMACKey))
	}
	if st, err := os.Stat(filepath.Join(data, auth.KeyFile)); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("auth key file: %v", err)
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
