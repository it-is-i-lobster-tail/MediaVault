package auth_test

import (
	"context"
	"crypto/hkdf"
	"crypto/sha512"
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestEmailCodeKeyIsDomainSeparated: a code stored under the key file's
// auth-code key is dead under the URL-signing and sync-cursor keys of the
// same file (the other server secrets), and live under the auth-code key
// read again, as after a restart.
func TestEmailCodeKeyIsDomainSeparated(t *testing.T) {
	ctx := context.Background()
	kr, err := vault.ParseKeyFile(vault.GenerateKeyFile())
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]func() (vault.Key, error){"auth": kr.AuthCodeKey, "url": kr.URLSigningKey, "cursor": kr.SyncCursorKey}
	get := func(n string) vault.Key {
		k, err := keys[n]()
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	e := x6New(t, func(c *auth.Config) { c.HMACKey = get("auth") })
	e.user(t, "ada@example.com")
	mk := func(name string) *auth.Service {
		cfg := auth.DefaultConfig()
		cfg.Mailer = e.m
		cfg.HMACKey = get(name)
		s, err := auth.New(e.db, cfg, e.c.now, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	id := e.start(t, "ada@example.com")
	code := e.m.last("ada@example.com")
	for _, other := range []string{"url", "cursor"} {
		if _, err := mk(other).EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1"); err == nil {
			t.Fatalf("a code verified under the %s key", other)
		}
	}
	// The wrong tries above burn tries on that row, not the code itself.
	if _, err := mk("auth").EmailVerify(ctx, id, "ada@example.com", code, dev("y"), "192.0.2.1"); err != nil {
		t.Fatalf("the auth-code key read again: %v", err)
	}
}

// TestHMACKeyNeverPrinted: an auth.Config holding the key file's
// auth-code key prints none of the key file's lines or derived keys, in
// any shape or verb.
func TestHMACKeyNeverPrinted(t *testing.T) {
	file := vault.GenerateKeyFile()
	kr, err := vault.ParseKeyFile(file)
	if err != nil {
		t.Fatal(err)
	}
	k, err := kr.AuthCodeKey()
	if err != nil {
		t.Fatal(err)
	}
	cfg := auth.DefaultConfig()
	cfg.HMACKey = k
	var needles [][]byte
	for _, l := range strings.Split(strings.TrimSpace(string(file)), "\n")[1:] {
		raw, _ := base64.RawURLEncoding.DecodeString(l[strings.IndexByte(l, ' ')+1:])
		needles = append(needles, raw)
		if strings.HasPrefix(l, "server ") {
			d, err := hkdf.Key(sha512.New384, raw, nil, "MV server v1 auth-codes", 32)
			if err != nil {
				t.Fatal(err)
			}
			needles = append(needles, d)
		}
	}
	secrettest.NeverPrinted(t, "auth.Config", cfg, needles...)
	secrettest.NeverPrinted(t, "*auth.Config", &cfg, needles...)
}
