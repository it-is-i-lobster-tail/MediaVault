package host

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func build(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"index.html":       "media pages",
		"admin/index.html": "admin console",
		"assets/app-1.js":  "console.log(1)",
		"favicon.svg":      "<svg/>",
	} {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestOpenNeedsBothPages(t *testing.T) {
	dir := build(t)
	if err := os.Remove(filepath.Join(dir, "admin/index.html")); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err == nil {
		t.Fatal("a build without the admin console was accepted")
	}
}

func TestRoutes(t *testing.T) {
	dir := build(t)
	outside := filepath.Join(filepath.Dir(dir), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(outside) })
	if err := os.Symlink(outside, filepath.Join(dir, "assets", "link.js")); err != nil {
		t.Fatal(err)
	}
	h, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	for _, tc := range []struct {
		method, path string
		status       int
		body, cache  string
	}{
		{"GET", "/", 200, "media pages", "no-cache"},
		{"GET", "/music", 200, "media pages", "no-cache"},
		{"GET", "/video/items/1", 200, "media pages", "no-cache"},
		{"GET", "/admin", 200, "admin console", "no-cache"},
		{"GET", "/admin/accounts/7", 200, "admin console", "no-cache"},
		{"GET", "/administrator", 200, "media pages", "no-cache"},
		{"GET", "/assets/app-1.js", 200, "console.log(1)", "public, max-age=31536000, immutable"},
		{"GET", "/assets/gone.js", 404, "", ""},
		{"GET", "/assets/link.js", 404, "", ""},
		{"GET", "/assets/../../secret.txt", 200, "media pages", "no-cache"},
		{"GET", "/favicon.svg", 200, "<svg/>", "no-cache"},
		{"GET", "/missing.png", 200, "media pages", "no-cache"},
		{"POST", "/admin", 405, "", ""},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(tc.method, "http://vault.test/", nil)
		r.URL.Path = tc.path
		h.ServeHTTP(w, r)
		if w.Code != tc.status || (tc.body != "" && strings.TrimSpace(w.Body.String()) != tc.body) || (tc.cache != "" && w.Header().Get("Cache-Control") != tc.cache) {
			t.Errorf("%s %s: %d %q cache %q", tc.method, tc.path, w.Code, w.Body.String(), w.Header().Get("Cache-Control"))
		}
		if !strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self'") || w.Header().Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("%s %s: security headers missing", tc.method, tc.path)
		}
		if strings.Contains(w.Body.String(), "secret") {
			t.Errorf("%s %s served a file outside the build", tc.method, tc.path)
		}
	}
}

var _ http.Handler = (*Handler)(nil)
