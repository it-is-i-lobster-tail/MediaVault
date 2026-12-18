package config

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// lookupOf is envOf with os.LookupEnv's shape: a key in m is set, even to
// "".
func lookupOf(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) {
		v, ok := m[k]
		return v, ok
	}
}

func TestLoadServer(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("s3cret-value\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, []byte("\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	base := func(extra map[string]string) map[string]string {
		m := map[string]string{"MEDIAVAULT_DATA_DIR": dir}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	oidc := func(extra map[string]string) map[string]string {
		m := base(map[string]string{
			"MEDIAVAULT_OIDC_ISSUER": "https://id.example", "MEDIAVAULT_OIDC_CLIENT_ID": "mediavault",
			"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": secret, "MEDIAVAULT_PUBLIC_URL": "https://media.example",
		})
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	tests := []struct {
		name    string
		env     map[string]string
		wantVar []string // variables named in the error; empty = success
		check   func(t *testing.T, c Server)
	}{
		{name: "defaults", env: base(nil), check: func(t *testing.T, c Server) {
			if c.Listen != ":8080" || c.WorkerURL != "http://127.0.0.1:8081" || c.ServerName != "MediaVault" ||
				c.LogFormat != "json" || c.OIDC.Issuer != "" || len(c.OIDC.Redirects) != 1 || c.OIDC.Redirects[0] != DefaultRedirect ||
				c.OIDC.GroupsClaim != "groups" || !c.OIDC.AutoProvision || c.DBPath() != filepath.Join(dir, "mediavault.db") {
				t.Fatalf("%+v", c)
			}
		}},
		{name: "missing data dir", env: map[string]string{}, wantVar: []string{"MEDIAVAULT_DATA_DIR"}},
		{name: "relative data dir", env: map[string]string{"MEDIAVAULT_DATA_DIR": "data"}, wantVar: []string{"MEDIAVAULT_DATA_DIR"}},
		{name: "roots", env: base(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "films=/media/films, tv=/media/tv"}), check: func(t *testing.T, c Server) {
			if m := c.RootMap(); len(m) != 2 || m["films"] != "/media/films" || m["tv"] != "/media/tv" {
				t.Fatalf("%v", m)
			}
		}},
		{name: "bad root name", env: base(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "Films=/media/films"}), wantVar: []string{"MEDIAVAULT_MEDIA_ROOTS"}},
		{name: "relative root", env: base(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "films=media"}), wantVar: []string{"MEDIAVAULT_MEDIA_ROOTS"}},
		{name: "unclean root", env: base(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "films=/media/../etc"}), wantVar: []string{"MEDIAVAULT_MEDIA_ROOTS"}},
		{name: "duplicate root", env: base(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/m,a=/n"}), wantVar: []string{"MEDIAVAULT_MEDIA_ROOTS"}},
		{name: "oidc", env: oidc(nil), check: func(t *testing.T, c Server) {
			if c.OIDC.ClientSecret.Reveal() != "s3cret-value" || c.CallbackURL() != "https://media.example/core/v1/auth/oidc/callback" {
				t.Fatalf("%+v %s", c.OIDC, c.CallbackURL())
			}
		}},
		{name: "secret in env refused", env: oidc(map[string]string{"MEDIAVAULT_OIDC_CLIENT_SECRET": "x"}), wantVar: []string{"MEDIAVAULT_OIDC_CLIENT_SECRET"}},
		{name: "empty secret file", env: oidc(map[string]string{"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": empty}), wantVar: []string{"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE"}},
		{name: "missing secret file", env: oidc(map[string]string{"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": filepath.Join(dir, "nope")}), wantVar: []string{"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE"}},
		{name: "issuer without client id", env: oidc(map[string]string{"MEDIAVAULT_OIDC_CLIENT_ID": ""}), wantVar: []string{"MEDIAVAULT_OIDC_CLIENT_ID"}},
		{name: "issuer without public url", env: oidc(map[string]string{"MEDIAVAULT_PUBLIC_URL": ""}), wantVar: []string{"MEDIAVAULT_PUBLIC_URL"}},
		{name: "plain http public url", env: oidc(map[string]string{"MEDIAVAULT_PUBLIC_URL": "http://media.example"}), wantVar: []string{"MEDIAVAULT_PUBLIC_URL"}},
		{name: "loopback http public url", env: oidc(map[string]string{"MEDIAVAULT_PUBLIC_URL": "http://127.0.0.1:8080/"}), check: func(t *testing.T, c Server) {
			if c.CallbackURL() != "http://127.0.0.1:8080/core/v1/auth/oidc/callback" {
				t.Fatal(c.CallbackURL())
			}
		}},
		{name: "public url with query", env: oidc(map[string]string{"MEDIAVAULT_PUBLIC_URL": "https://m.example/?a=b"}), wantVar: []string{"MEDIAVAULT_PUBLIC_URL"}},
		{name: "redirects", env: base(map[string]string{"MEDIAVAULT_OIDC_REDIRECTS": "http://127.0.0.1/callback, com.example.app:/oauth"}), check: func(t *testing.T, c Server) {
			if len(c.OIDC.Redirects) != 2 {
				t.Fatal(c.OIDC.Redirects)
			}
		}},
		{name: "redirect with fragment", env: base(map[string]string{"MEDIAVAULT_OIDC_REDIRECTS": "https://a.example/cb#"}), wantVar: []string{"MEDIAVAULT_OIDC_REDIRECTS"}},
		{name: "redirect with empty query", env: base(map[string]string{"MEDIAVAULT_OIDC_REDIRECTS": "https://a.example/cb?"}), wantVar: []string{"MEDIAVAULT_OIDC_REDIRECTS"}},
		{name: "redirect with userinfo", env: base(map[string]string{"MEDIAVAULT_OIDC_REDIRECTS": "https://u@a.example/cb"}), wantVar: []string{"MEDIAVAULT_OIDC_REDIRECTS"}},
		{name: "plain http redirect", env: base(map[string]string{"MEDIAVAULT_OIDC_REDIRECTS": "http://a.example/cb"}), wantVar: []string{"MEDIAVAULT_OIDC_REDIRECTS"}},
		{name: "auto provision off", env: base(map[string]string{"MEDIAVAULT_OIDC_AUTO_PROVISION": "false"}), check: func(t *testing.T, c Server) {
			if c.OIDC.AutoProvision {
				t.Fatal("auto provision on")
			}
		}},
		{name: "bad bool", env: base(map[string]string{"MEDIAVAULT_OIDC_AUTO_PROVISION": "maybe"}), wantVar: []string{"MEDIAVAULT_OIDC_AUTO_PROVISION"}},
		{name: "trusted proxies", env: base(map[string]string{"MEDIAVAULT_TRUSTED_PROXIES": "10.0.0.0/8, 192.168.1.5,fd00::/16"}), check: func(t *testing.T, c Server) {
			if len(c.TrustedProxies) != 3 || c.TrustedProxies[1].Bits() != 32 {
				t.Fatal(c.TrustedProxies)
			}
		}},
		{name: "bad proxy", env: base(map[string]string{"MEDIAVAULT_TRUSTED_PROXIES": "nope"}), wantVar: []string{"MEDIAVAULT_TRUSTED_PROXIES"}},
		{name: "bad log level", env: base(map[string]string{"MEDIAVAULT_LOG_LEVEL": "loud"}), wantVar: []string{"MEDIAVAULT_LOG_LEVEL"}},
		{name: "bad log format", env: base(map[string]string{"MEDIAVAULT_LOG_FORMAT": "xml"}), wantVar: []string{"MEDIAVAULT_LOG_FORMAT"}},
		{name: "several errors at once", env: map[string]string{"MEDIAVAULT_LOG_FORMAT": "xml", "MEDIAVAULT_MEDIA_ROOTS": "x"},
			wantVar: []string{"MEDIAVAULT_DATA_DIR", "MEDIAVAULT_LOG_FORMAT", "MEDIAVAULT_MEDIA_ROOTS"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, err := LoadServer(envOf(tt.env))
			if len(tt.wantVar) == 0 {
				if err != nil {
					t.Fatal(err)
				}
				if tt.check != nil {
					tt.check(t, c)
				}
				return
			}
			if err == nil {
				t.Fatalf("no error, want one naming %v", tt.wantVar)
			}
			for _, v := range tt.wantVar {
				if !hasVar(err, v) {
					t.Errorf("error %q does not name %s", err, v)
				}
			}
			if strings.Contains(err.Error(), "s3cret-value") {
				t.Error("error leaks the secret")
			}
		})
	}
}

func hasVar(err error, v string) bool {
	if e, ok := err.(*Error); ok {
		return e.Var == v
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			if hasVar(e, v) {
				return true
			}
		}
	}
	var e *Error
	return errors.As(err, &e) && e.Var == v
}

func TestSecretNeverPrinted(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	if err := os.WriteFile(secret, []byte("s3cret-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadServer(envOf(map[string]string{
		"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_OIDC_ISSUER": "https://id.example", "MEDIAVAULT_OIDC_CLIENT_ID": "c",
		"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": secret, "MEDIAVAULT_PUBLIC_URL": "https://m.example",
	}))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("config", "config", c, "oidc", c.OIDC)
	slog.New(slog.NewTextHandler(&buf, nil)).Info("config", "config", c)
	for _, verb := range []string{"%v", "%+v", "%s"} {
		fmt.Fprintf(&buf, verb, c.OIDC)
	}
	fmt.Fprintf(&buf, "%+v", c)
	if strings.Contains(buf.String(), "s3cret-value") {
		t.Fatalf("secret printed: %s", buf.String())
	}
	if !strings.Contains(buf.String(), "client_secret_set") {
		t.Fatalf("log lacks client_secret_set: %s", buf.String())
	}
	if c.OIDC.ClientSecret.Reveal() != "s3cret-value" {
		t.Fatal("printing changed the secret")
	}
}

func TestLoadWorker(t *testing.T) {
	w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "films=/media/films", "MEDIAVAULT_MEDIA_MAX_CONCURRENT": "3"}))
	if err != nil || w.Listen != ":8081" || w.MaxConcurrent != 3 || w.RootMap()["films"] != "/media/films" {
		t.Fatalf("%+v %v", w, err)
	}
	_, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_MAX_CONCURRENT": "0"}))
	if !hasVar(err, "MEDIAVAULT_MEDIA_ROOTS") || !hasVar(err, "MEDIAVAULT_MEDIA_MAX_CONCURRENT") {
		t.Fatalf("err %v", err)
	}
}
