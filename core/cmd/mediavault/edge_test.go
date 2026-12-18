package main

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"
)

// TestEdgeRefusesOriginSecrets: `mediavault edge` with the core's key
// file or Postgres URL set stops before anything else, exit 2, one line
// naming each.
func TestEdgeRefusesOriginSecrets(t *testing.T) {
	dir := t.TempDir()
	env := []string{
		"MEDIAVAULT_EDGE_CORE_URL=https://media.example",
		"MEDIAVAULT_EDGE_CORE_ADDR=127.0.0.1:1",
		"MEDIAVAULT_DATA_DIR=" + filepath.Join(dir, "data"),
		"MEDIAVAULT_EDGE_HOT_DIR=" + filepath.Join(dir, "hot"),
		"MEDIAVAULT_EDGE_HOT_MAX_BYTES=1000",
		"MEDIAVAULT_STORE=fs",
		"MEDIAVAULT_STORE_DIR=" + filepath.Join(dir, "cold"),
		"MEDIAVAULT_KEY_FILE=/run/secrets/key",
		"MEDIAVAULT_POSTGRES_URL_FILE=/run/secrets/pg",
	}
	var stderr bytes.Buffer
	if code := runEdge(nil, env, &stderr); code != 2 {
		t.Fatalf("exit %d: %s", code, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "mediavault edge: MEDIAVAULT_KEY_FILE: ") ||
		!strings.HasPrefix(lines[1], "mediavault edge: MEDIAVAULT_POSTGRES_URL_FILE: ") {
		t.Fatalf("stderr:\n%s", stderr.String())
	}
	if m, _ := filepath.Glob(filepath.Join(dir, "*")); len(m) != 0 {
		t.Fatalf("a refused start made %v", m)
	}
}
