package logging

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func TestJSONLine(t *testing.T) {
	var b bytes.Buffer
	log := New(&b, slog.LevelInfo, "json", "mediavault")
	log.Debug("hidden")
	var none []string
	log.Info("scan finished", "duration", 1500*time.Millisecond, "wait", 2*time.Second, "timeout_ms", 3*time.Second,
		slog.Group("watch", slog.Duration("quiet", time.Minute), slog.Any("ids", none)))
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
	if w, _ := m["watch"].(map[string]any); w["quiet_ms"] != 60000.0 || w["ids"] == nil {
		t.Errorf("in a group: %v", m["watch"])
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

func TestSettings(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	for _, lv := range []string{"DEBUG", "Info", "WARN", "warning", "error", ""} {
		if _, _, err := Settings(env(map[string]string{"MEDIAVAULT_LOG_LEVEL": lv})); err != nil {
			t.Errorf("level %q: %v", lv, err)
		}
	}
	for _, lv := range []string{"trace", "fatal", "0", "4", "loud"} {
		if _, _, err := Settings(env(map[string]string{"MEDIAVAULT_LOG_LEVEL": lv})); err == nil {
			t.Errorf("level %q accepted", lv)
		}
	}
	if l, f, err := Settings(env(nil)); err != nil || l != slog.LevelInfo || f != "json" {
		t.Errorf("defaults: %v %q %v", l, f, err)
	}
	_, _, err := Settings(env(map[string]string{"MEDIAVAULT_LOG_LEVEL": "loud", "MEDIAVAULT_LOG_FORMAT": "xml"}))
	var b bytes.Buffer
	if code := Report(&b, "prog", err); code != 2 || b.String() != "prog: MEDIAVAULT_LOG_LEVEL: want debug, info, warn or error, got \"loud\"\nprog: MEDIAVAULT_LOG_FORMAT: want json or text, got \"xml\"\n" {
		t.Errorf("exit %d:\n%s", code, b.String())
	}
}
