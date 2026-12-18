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

func xKeyEnv(dir, keyFile string) func(string) string {
	return envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_URL_SIGNING_KEY_FILE": keyFile})
}

func xWrite(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestXSigningKeyFile: the length rule at its edges, trimming, errors that
// name the variable and never echo the key.
func TestXSigningKeyFile(t *testing.T) {
	dir := t.TempDir()
	k31 := strings.Repeat("k", 31)
	k32 := strings.Repeat("k", 32)
	cases := []struct {
		name string
		body string
		ok   bool
		want string
	}{
		{"31 bytes", k31, false, ""},
		{"32 bytes", k32, true, k32},
		{"32 bytes and newline", k32 + "\n", true, k32},
		{"32 bytes and CRLF", k32 + "\r\n", true, k32},
		{"31 bytes and newline", k31 + "\n", false, ""},
		{"spaces pad a short key to length", "  " + k31 + "  ", false, ""},
		{"empty", "", false, ""},
		{"only whitespace", "\n\n  \t", false, ""},
		{"64 KiB limit", strings.Repeat("k", 65*1024), false, ""},
		{"interior newline kept", k32 + "\n" + k32, true, k32 + "\n" + k32},
	}
	for _, c := range cases {
		p := xWrite(t, dir, "key", []byte(c.body))
		s, err := LoadServer(xKeyEnv(dir, p))
		if c.ok {
			if err != nil || s.URLSigningKey.Reveal() != c.want {
				t.Errorf("%s: err=%v key len %d", c.name, err, len(s.URLSigningKey.Reveal()))
			}
			continue
		}
		if err == nil {
			t.Errorf("%s: accepted", c.name)
			continue
		}
		if !strings.Contains(err.Error(), "MEDIAVAULT_URL_SIGNING_KEY_FILE") {
			t.Errorf("%s: error does not name the variable: %v", c.name, err)
		}
		if strings.Contains(c.body, "kkkk") && strings.Contains(err.Error(), "kkkk") {
			t.Errorf("%s: error echoes key material: %v", c.name, err)
		}
	}
	// Missing file and a directory.
	if _, err := LoadServer(xKeyEnv(dir, filepath.Join(dir, "absent"))); err == nil {
		t.Error("missing key file accepted")
	}
	if _, err := LoadServer(xKeyEnv(dir, dir)); err == nil {
		t.Error("a directory accepted as the key file")
	}
	// A plain-variable key is refused, with the value kept out of the error.
	env := envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_URL_SIGNING_KEY": "super-secret-inline-key-value-0123456789"})
	if _, err := LoadServer(env); err == nil || strings.Contains(err.Error(), "super-secret") {
		t.Errorf("inline key: %v", err)
	}
	// No key configured: allowed (the server then keeps one in the data dir).
	if s, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir})); err != nil || s.URLSigningKey.IsSet() {
		t.Errorf("no key: %v %v", err, s.URLSigningKey.IsSet())
	}
}

// TestXSigningKeyNeverPrinted: no way of printing the configuration shows
// the key (nor the OIDC client secret).
func TestXSigningKeyNeverPrinted(t *testing.T) {
	dir := t.TempDir()
	key := "KEYMATERIAL-" + strings.Repeat("z", 40)
	p := xWrite(t, dir, "key", []byte(key))
	secret := xWrite(t, dir, "oidc", []byte("OIDC-SECRET-VALUE-1234"))
	s, err := LoadServer(envOf(map[string]string{
		"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_URL_SIGNING_KEY_FILE": p,
		"MEDIAVAULT_OIDC_ISSUER": "https://id.example", "MEDIAVAULT_OIDC_CLIENT_ID": "c", "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": secret,
		"MEDIAVAULT_PUBLIC_URL": "https://media.example",
	}))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	for _, h := range []slog.Handler{slog.NewJSONHandler(&buf, nil), slog.NewTextHandler(&buf, nil)} {
		slog.New(h).Info("config", "config", s, "again", slog.AnyValue(s), "ptr", &s)
	}
	outs := []string{
		buf.String(), fmt.Sprintf("%v", s), fmt.Sprintf("%+v", s), fmt.Sprintf("%#v", s), fmt.Sprint(s.URLSigningKey),
		fmt.Sprintf("%v", s.URLSigningKey), fmt.Sprintf("%+v", s.URLSigningKey), fmt.Sprintf("%#v", s.URLSigningKey), fmt.Sprintf("%s", s.URLSigningKey),
		fmt.Sprintf("%q", s.URLSigningKey), fmt.Sprintf("%x", s.URLSigningKey),
		fmt.Sprintf("%v", &s), fmt.Sprintf("%+v", s.OIDC), fmt.Sprintf("%v", s.Redacted()), fmt.Sprintf("%+v", s.Redacted()),
	}
	for i, o := range outs {
		if strings.Contains(o, "KEYMATERIAL") || strings.Contains(o, "OIDC-SECRET") {
			t.Errorf("output %d prints a secret: %.200s", i, o)
		}
	}
}
