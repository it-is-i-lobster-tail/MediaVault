package logging

import (
	"bytes"
	"encoding/json"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestJSONLine(t *testing.T) {
	var b bytes.Buffer
	log := New(&b, slog.LevelInfo, "json", "mediavault")
	log.Debug("hidden")
	log.Info("scan finished", "duration", 1500*time.Millisecond, "wait", 2*time.Second, "timeout_ms", 3*time.Second)
	var m map[string]any
	if err := json.Unmarshal(b.Bytes(), &m); err != nil {
		t.Fatalf("one JSON line wanted: %v %q", err, b.String())
	}
	want := map[string]any{"service": "mediavault", "version": BuildVersion(), "msg": "scan finished",
		"duration_ms": 1500.0, "wait_ms": 2000.0, "timeout_ms": 3000.0}
	for k, v := range want {
		if m[k] != v {
			t.Errorf("%s = %v, want %v", k, m[k], v)
		}
	}
	if _, ok := m["duration"]; ok {
		t.Errorf("duration written under its own key: %v", m)
	}
}

func TestTextAndLevel(t *testing.T) {
	var b bytes.Buffer
	log := New(&b, slog.LevelWarn, "text", "mediavault-media")
	log.Info("quiet")
	log.Warn("loud", "duration", time.Second)
	out := b.String()
	if strings.Contains(out, "quiet") || strings.Count(out, "\n") != 1 {
		t.Fatalf("want only the warning: %q", out)
	}
	for _, s := range []string{"level=WARN", "service=mediavault-media", "version=", "duration_ms=1000"} {
		if !strings.Contains(out, s) {
			t.Errorf("no %s in %q", s, out)
		}
	}
}

// TestOneConstructor: every logger is made here, so no binary or package
// can write lines of another shape. Tests may make their own.
func TestOneConstructor(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	here, _ := filepath.Abs(".")
	checked := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if path != root && (strings.HasPrefix(d.Name(), ".") || d.Name() == "node_modules" || d.Name() == "testdata" || path == here) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		checked++
		if bytes.Contains(src, []byte("slog.New(")) {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s makes its own logger: use core/logging", filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 100 {
		t.Fatalf("checked only %d files: wrong root?", checked)
	}
}
