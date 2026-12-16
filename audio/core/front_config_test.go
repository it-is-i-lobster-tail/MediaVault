package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFrontConfig(t *testing.T) {
	d := t.TempDir()
	base := func(front any) string {
		c := map[string]any{"listen": ":8443", "server_name": "s", "state_dir": d + "/state", "backup_dir": d + "/backup", "exchange_dir": d + "/exchange", "tls_dir": d + "/tls", "scratch_dir": d + "/scratch",
			"libraries": map[string]string{"demo": d + "/media"}}
		if front != nil {
			c["front"] = front
		}
		b, _ := json.Marshal(c)
		p := filepath.Join(t.TempDir(), "c.json")
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := map[string]any{"listen": "10.0.0.5:8080", "introspect_url": "http://video:8081", "secret_file": "/run/secrets/introspect", "trusted_proxies": []string{"10.0.0.0/24"}}
	if c, err := LoadConfig(base(good)); err != nil || c.Front == nil || c.Front.Listen != "10.0.0.5:8080" {
		t.Fatalf("good: %+v %v", c.Front, err)
	}
	with := func(k string, v any) map[string]any {
		m := map[string]any{}
		for a, b := range good {
			m[a] = b
		}
		m[k] = v
		return m
	}
	for name, f := range map[string]map[string]any{
		"same listen":       with("listen", ":8443"),
		"bad listen":        with("listen", "nope"),
		"url path":          with("introspect_url", "http://video:8081/x"),
		"url scheme":        with("introspect_url", "ftp://video"),
		"url user":          with("introspect_url", "http://u:p@video"),
		"relative secret":   with("secret_file", "secret"),
		"no proxies":        with("trusted_proxies", []string{}),
		"proxy too wide":    with("trusted_proxies", []string{"0.0.0.0/0"}),
		"proxy not an addr": with("trusted_proxies", []string{"front"}),
		"unknown field":     with("extra", 1),
	} {
		if _, err := LoadConfig(base(f)); err == nil {
			t.Errorf("%s: accepted", name)
		} else if name != "unknown field" && !strings.Contains(err.Error(), "front") {
			t.Errorf("%s: %v, want an error naming front", name, err)
		}
	}
}
