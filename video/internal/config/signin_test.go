package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func signinEnv(t *testing.T, extra map[string]string) map[string]string {
	t.Helper()
	m := map[string]string{"MEDIAVAULT_DATA_DIR": t.TempDir()}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

func TestSignInConfig(t *testing.T) {
	dir := t.TempDir()
	pw := filepath.Join(dir, "pw")
	key := filepath.Join(dir, "key")
	os.WriteFile(pw, []byte("relay-password\n"), 0o600)
	os.WriteFile(key, []byte(strings.Repeat("k", 40)), 0o600)
	c, err := LoadServer(envOf(signinEnv(t, map[string]string{
		"MEDIAVAULT_SMTP_ADDR": "smtp.example.com:587", "MEDIAVAULT_SMTP_FROM": "MediaVault <noreply@example.com>",
		"MEDIAVAULT_SMTP_USERNAME": "relay", "MEDIAVAULT_SMTP_PASSWORD_FILE": pw, "MEDIAVAULT_AUTH_KEY_FILE": key,
		"MEDIAVAULT_SMTP_CA_FILE":  "/etc/ssl/relay.pem",
		"MEDIAVAULT_APPLE_APP_IDS": "ABCDE12345.net.example.app, ABCDE12345.net.example.tv",
	})))
	if err != nil {
		t.Fatal(err)
	}
	s := c.SignIn
	if !s.EmailEnabled() || s.SMTP.TLS != SMTPStartTLS || s.SMTP.Password.Reveal() != "relay-password" ||
		len(s.AuthKey.Reveal()) != 40 || len(s.AppleAppIDs) != 2 {
		t.Fatalf("%+v", s)
	}
	var buf bytes.Buffer
	slog.New(slog.NewTextHandler(&buf, nil)).Info("cfg", "config", c)
	out := buf.String() + fmt.Sprintf("%v %+v %#v", c.Redacted(), c.Redacted(), c.Redacted())
	if strings.Contains(out, "relay-password") || strings.Contains(out, strings.Repeat("k", 40)) {
		t.Fatal("secret printed")
	}
	if !strings.Contains(buf.String(), "smtp_password_set=true") {
		t.Fatalf("log %s", buf.String())
	}

	// Defaults: nothing configured, email off.
	c, err = LoadServer(envOf(signinEnv(t, nil)))
	if err != nil || c.SignIn.EmailEnabled() || c.SignIn.AuthKey.IsSet() {
		t.Fatalf("%v %+v", err, c.SignIn)
	}
}

func TestSignInConfigErrors(t *testing.T) {
	dir := t.TempDir()
	short := filepath.Join(dir, "short")
	os.WriteFile(short, []byte("short"), 0o600)
	for name, tc := range map[string]struct {
		env  map[string]string
		vars []string
	}{
		"plain password":    {map[string]string{"MEDIAVAULT_SMTP_PASSWORD": "x"}, []string{"MEDIAVAULT_SMTP_PASSWORD"}},
		"plain auth key":    {map[string]string{"MEDIAVAULT_AUTH_KEY": "x"}, []string{"MEDIAVAULT_AUTH_KEY"}},
		"short auth key":    {map[string]string{"MEDIAVAULT_AUTH_KEY_FILE": short}, []string{"MEDIAVAULT_AUTH_KEY_FILE"}},
		"no from":           {map[string]string{"MEDIAVAULT_SMTP_ADDR": "smtp.example.com:587"}, []string{"MEDIAVAULT_SMTP_FROM"}},
		"from with CRLF":    {map[string]string{"MEDIAVAULT_SMTP_ADDR": "s:25", "MEDIAVAULT_SMTP_FROM": "a@example.com\r\nBcc: e@example.com"}, []string{"MEDIAVAULT_SMTP_FROM"}},
		"bad from":          {map[string]string{"MEDIAVAULT_SMTP_ADDR": "s:25", "MEDIAVAULT_SMTP_FROM": "nope"}, []string{"MEDIAVAULT_SMTP_FROM"}},
		"bad addr":          {map[string]string{"MEDIAVAULT_SMTP_ADDR": "smtp.example.com", "MEDIAVAULT_SMTP_FROM": "a@example.com"}, []string{"MEDIAVAULT_SMTP_ADDR"}},
		"plaintext tls":     {map[string]string{"MEDIAVAULT_SMTP_ADDR": "s:25", "MEDIAVAULT_SMTP_FROM": "a@example.com", "MEDIAVAULT_SMTP_TLS": "none"}, []string{"MEDIAVAULT_SMTP_TLS"}},
		"user no password":  {map[string]string{"MEDIAVAULT_SMTP_ADDR": "s:25", "MEDIAVAULT_SMTP_FROM": "a@example.com", "MEDIAVAULT_SMTP_USERNAME": "u"}, []string{"MEDIAVAULT_SMTP_USERNAME"}},
		"from without addr": {map[string]string{"MEDIAVAULT_SMTP_FROM": "a@example.com"}, []string{"MEDIAVAULT_SMTP_FROM"}},
		"relative ca":       {map[string]string{"MEDIAVAULT_SMTP_ADDR": "s:25", "MEDIAVAULT_SMTP_FROM": "a@example.com", "MEDIAVAULT_SMTP_CA_FILE": "ca.pem"}, []string{"MEDIAVAULT_SMTP_CA_FILE"}},
		"bad app id":        {map[string]string{"MEDIAVAULT_APPLE_APP_IDS": "net.example.app"}, []string{"MEDIAVAULT_APPLE_APP_IDS"}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := LoadServer(envOf(signinEnv(t, tc.env)))
			if err == nil {
				t.Fatal("accepted")
			}
			for _, v := range tc.vars {
				if !strings.Contains(err.Error(), v) {
					t.Errorf("error %q does not name %s", err, v)
				}
			}
		})
	}
}

func TestPasskeyRP(t *testing.T) {
	for url, want := range map[string]string{
		"https://media.example.com/mediavault": "media.example.com https://media.example.com",
		"https://Media.Example.com:8443":       "media.example.com https://media.example.com:8443",
		"http://localhost:8080":                "localhost http://localhost:8080",
		"http://127.0.0.1:8080":                "",
		"https://192.0.2.1":                    "",
		"":                                     "",
	} {
		c := Server{PublicURL: url}
		if url != "" {
			var err error
			c, err = LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": t.TempDir(), "MEDIAVAULT_PUBLIC_URL": url}))
			if err != nil {
				t.Fatal(err)
			}
		}
		rp, origin, ok, reason := c.PasskeyRP()
		got := ""
		if ok {
			got = rp + " " + origin
		} else if reason == "" {
			t.Errorf("%s: off without a reason", url)
		}
		if got != want {
			t.Errorf("%q: %q, want %q", url, got, want)
		}
	}
}
