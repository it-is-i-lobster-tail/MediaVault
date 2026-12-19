package config

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

func TestWatchConfig(t *testing.T) {
	dir := t.TempDir()
	load := func(extra map[string]string) (Server, error) {
		m := map[string]string{"MEDIAVAULT_DATA_DIR": dir}
		for k, v := range extra {
			m[k] = v
		}
		return LoadServer(envOf(m))
	}
	c, err := load(nil)
	if err != nil {
		t.Fatal(err)
	}
	want := Watch{Mode: WatchAuto, PollInterval: time.Minute, Quiet: 30 * time.Second, MaxDirs: 100_000, ScanInterval: 24 * time.Hour, MissingGrace: 24 * time.Hour}
	if c.Watch != want {
		t.Fatalf("defaults = %+v, want %+v", c.Watch, want)
	}

	c, err = load(map[string]string{
		"MEDIAVAULT_VIDEO_WATCH": "poll", "MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL": "5m", "MEDIAVAULT_VIDEO_WATCH_QUIET": "0",
		"MEDIAVAULT_VIDEO_WATCH_MAX_DIRS": "0", "MEDIAVAULT_VIDEO_SCAN_INTERVAL": "0", "MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE": "0",
	})
	if err != nil {
		t.Fatal(err)
	}
	want = Watch{Mode: WatchPoll, PollInterval: 5 * time.Minute, Quiet: 0, MaxDirs: 0, ScanInterval: 0, MissingGrace: 0}
	if c.Watch != want {
		t.Fatalf("set = %+v, want %+v", c.Watch, want)
	}
	if c, err := load(map[string]string{"MEDIAVAULT_VIDEO_WATCH": "off", "MEDIAVAULT_VIDEO_SCAN_INTERVAL": "6h"}); err != nil || c.Watch.Mode != WatchOff || c.Watch.ScanInterval != 6*time.Hour {
		t.Fatalf("off: %+v, %v", c.Watch, err)
	}

	// Every problem at once, one line per variable.
	_, err = load(map[string]string{
		"MEDIAVAULT_VIDEO_WATCH":               "inotify",
		"MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL": "100ms",
		"MEDIAVAULT_VIDEO_WATCH_QUIET":         "2h",
		"MEDIAVAULT_VIDEO_WATCH_MAX_DIRS":      "-1",
		"MEDIAVAULT_VIDEO_SCAN_INTERVAL":       "daily",
	})
	if err == nil {
		t.Fatal("bad values accepted")
	}
	lines := logging.Lines(err)
	vars := []string{"MEDIAVAULT_VIDEO_WATCH:", "MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL:", "MEDIAVAULT_VIDEO_WATCH_QUIET:", "MEDIAVAULT_VIDEO_WATCH_MAX_DIRS:", "MEDIAVAULT_VIDEO_SCAN_INTERVAL:"}
	if len(lines) != len(vars) {
		t.Fatalf("lines = %q", lines)
	}
	for _, v := range vars {
		found := false
		for _, l := range lines {
			found = found || strings.HasPrefix(l, v)
		}
		if !found {
			t.Errorf("no line for %s in %q", v, lines)
		}
	}
	for _, bad := range []map[string]string{
		{"MEDIAVAULT_VIDEO_SCAN_INTERVAL": "30s"},
		{"MEDIAVAULT_VIDEO_SCAN_INTERVAL": "-1h"},
		{"MEDIAVAULT_VIDEO_WATCH_QUIET": "-1s"},
		{"MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL": "0"},
		{"MEDIAVAULT_VIDEO_WATCH_MAX_DIRS": "lots"},
		{"MEDIAVAULT_VIDEO_WATCH": "AUTO"},
	} {
		_, err := load(bad)
		var ce *Error
		if !errors.As(err, &ce) {
			t.Errorf("%v: err = %v", bad, err)
		}
	}

	// The configuration's log line carries the watch settings.
	var b bytes.Buffer
	slog.New(slog.NewTextHandler(&b, nil)).Info("cfg", "config", c)
	if !strings.Contains(b.String(), "config.watch.mode=poll") || !strings.Contains(b.String(), "config.watch.scan_interval=0s") {
		t.Errorf("log line: %s", b.String())
	}
}

func TestScanMissingGraceConfig(t *testing.T) {
	load := func(v string) (Server, error) {
		return LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": t.TempDir(), "MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE": v}))
	}
	for v, want := range map[string]time.Duration{"0": 0, "0s": 0, "1ms": time.Millisecond, "72h": 72 * time.Hour, "720h": MaxScanMissingGrace} {
		c, err := load(v)
		if err != nil || c.Watch.MissingGrace != want {
			t.Errorf("%q: %v, %v; want %v", v, c.Watch.MissingGrace, err, want)
		}
	}
	for _, v := range []string{"-1s", "720h1ms", "1d", "x", "24"} {
		_, err := load(v)
		if err == nil || !strings.Contains(err.Error(), "MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE") {
			t.Errorf("%q: %v", v, err)
		}
	}
}
