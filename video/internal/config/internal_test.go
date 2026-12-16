package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestInternalListen(t *testing.T) {
	dir := t.TempDir()
	long := filepath.Join(dir, "long")
	short := filepath.Join(dir, "short")
	if err := os.WriteFile(long, []byte(strings.Repeat("k", MinInternalSecret)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(short, []byte(strings.Repeat("k", MinInternalSecret-1)), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(m map[string]string) func(string) string {
		m["CUEMARKD_DATA_DIR"] = t.TempDir()
		return func(k string) string { return m[k] }
	}
	c, err := LoadServer(env(map[string]string{"CUEMARKD_INTERNAL_LISTEN": "127.0.0.1:8081", "CUEMARKD_INTERNAL_SECRET_FILE": long}))
	if err != nil {
		t.Fatal(err)
	}
	if c.InternalListen != "127.0.0.1:8081" || c.InternalSecret.Reveal() != strings.Repeat("k", MinInternalSecret) {
		t.Fatalf("got %q", c.InternalListen)
	}
	if s := c.Redacted(); strings.Contains(s.InternalSecret.Reveal(), "kkkk") {
		t.Fatal("Redacted kept the internal secret")
	}
	for name, m := range map[string]map[string]string{
		"CUEMARKD_INTERNAL_SECRET_FILE": {"CUEMARKD_INTERNAL_LISTEN": "127.0.0.1:8081"},
		"CUEMARKD_INTERNAL_LISTEN":      {"CUEMARKD_INTERNAL_SECRET_FILE": long},
		"CUEMARKD_INTERNAL_SECRET":      {"CUEMARKD_INTERNAL_SECRET": "inline"},
		"at least":                      {"CUEMARKD_INTERNAL_LISTEN": "127.0.0.1:8081", "CUEMARKD_INTERNAL_SECRET_FILE": short},
		"must differ":                   {"CUEMARKD_LISTEN": ":8080", "CUEMARKD_INTERNAL_LISTEN": ":8080", "CUEMARKD_INTERNAL_SECRET_FILE": long},
	} {
		if _, err := LoadServer(env(m)); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%v: %v, want an error naming %s", m, err, name)
		}
	}
}
