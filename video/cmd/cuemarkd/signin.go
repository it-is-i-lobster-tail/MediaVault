package main

import (
	"context"
	"crypto/x509"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/mail"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey"
)

// maxCAFile caps CUEMARKD_SMTP_CA_FILE.
const maxCAFile = 1 << 20

// setupSignIn completes the auth configuration with the sign-in methods
// besides OIDC: the auth key (configured, else generated into the data
// directory), the mail sender (whose goroutine runs until ctx ends) when a
// relay is configured, and the passkey relying party when the public URL
// allows one. Each method that stays off is logged with the reason.
func setupSignIn(ctx context.Context, cfg config.Server, ac *auth.Config, log *slog.Logger) error {
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		return fmt.Errorf("CUEMARKD_DATA_DIR: %w", err)
	}
	key, err := auth.LoadOrCreateKey(root, []byte(cfg.SignIn.AuthKey.Reveal()))
	root.Close()
	if err != nil {
		return fmt.Errorf("auth key: %w", err)
	}
	ac.HMACKey = key

	if cfg.SignIn.EmailEnabled() {
		m := cfg.SignIn.SMTP
		mc := mail.Config{
			Addr: m.Addr, From: m.From, Username: m.Username, Password: m.Password.Reveal(),
			TLS: m.TLS, ServerName: cfg.ServerName,
		}
		if m.CAFile != "" {
			pool, err := loadCAFile(m.CAFile)
			if err != nil {
				return fmt.Errorf("CUEMARKD_SMTP_CA_FILE: %w", err)
			}
			mc.RootCAs = pool
		}
		sender, err := mail.New(mc, log)
		if err != nil {
			return fmt.Errorf("CUEMARKD_SMTP_ADDR: %w", err)
		}
		go sender.Run(ctx)
		ac.Mailer = sender
		log.Info("email sign-in enabled", "relay", m.Addr, "tls", m.TLS)
	}

	if rpID, origin, ok, reason := cfg.PasskeyRP(); ok {
		name := cfg.ServerName
		if name == "" {
			name = "cueMarkD"
		}
		pk, err := passkey.New(passkey.Config{RPID: rpID, RPName: name, Origin: origin})
		if err != nil {
			return fmt.Errorf("CUEMARKD_PUBLIC_URL: passkeys: %w", err)
		}
		ac.Passkeys = pk
		log.Info("passkeys enabled", "rp_id", rpID, "origin", origin)
	} else {
		log.Info("passkeys are off", "reason", reason)
	}
	return nil
}

func loadCAFile(name string) (*x509.CertPool, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxCAFile+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxCAFile {
		return nil, fmt.Errorf("%s is over %d bytes", name, maxCAFile)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(b) {
		return nil, fmt.Errorf("%s holds no PEM certificate", name)
	}
	return pool, nil
}
