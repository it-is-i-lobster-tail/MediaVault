package config

import (
	"strings"
	"testing"
	"time"
)

func x6Load(t *testing.T, kv map[string]string) (Watch, error) {
	t.Helper()
	m := map[string]string{"CUEMARKD_DATA_DIR": t.TempDir()}
	for k, v := range kv {
		m[k] = v
	}
	c, err := LoadServer(envOf(m))
	return c.Watch, err
}

// Every odd spelling is either refused with the variable's name, or read
// as exactly what it says; nothing is silently turned into a default or a
// value outside the ranges.
func TestX6WatchConfigOddValues(t *testing.T) {
	bad := map[string][]string{
		"CUEMARKD_WATCH":               {"AUTO", "on", "true", "inotify", "1"},
		"CUEMARKD_WATCH_POLL_INTERVAL": {"0", "999ms", "-5s", "10", "1e3s", "NaN", "5 s", "9999999999999h", "1s1", "0x10s", "+-5s"},
		"CUEMARKD_WATCH_QUIET":         {"-1s", "-0.5s", "3601s", "1h1ns", "abc", "9223372036854775807ns"},
		"CUEMARKD_SCAN_INTERVAL":       {"59s", "-1m", "1", "1d", "1w"},
		"CUEMARKD_WATCH_MAX_DIRS":      {"-1", "10000001", "1e5", "1_000", "0x10", "99999999999999999999", "1.5", "+-1"},
	}
	for name, vals := range bad {
		for _, v := range vals {
			_, err := x6Load(t, map[string]string{name: v})
			if err == nil {
				t.Errorf("%s=%q accepted", name, v)
				continue
			}
			if !strings.Contains(err.Error(), name) {
				t.Errorf("%s=%q: the error does not name the variable: %v", name, v, err)
			}
			if strings.Count(err.Error(), "\n") > 0 && strings.Count(err.Error(), name) != 1 {
				t.Errorf("%s=%q: named more than once: %v", name, v, err)
			}
		}
	}
	good := []struct {
		name, v string
		check   func(Watch) bool
	}{
		{"CUEMARKD_WATCH_POLL_INTERVAL", "1s", func(w Watch) bool { return w.PollInterval == time.Second }},
		{"CUEMARKD_WATCH_POLL_INTERVAL", "1h30m", func(w Watch) bool { return w.PollInterval == 90*time.Minute }},
		{"CUEMARKD_WATCH_QUIET", "1h", func(w Watch) bool { return w.Quiet == time.Hour }},
		{"CUEMARKD_WATCH_QUIET", "0s", func(w Watch) bool { return w.Quiet == 0 }},
		{"CUEMARKD_WATCH_QUIET", "1ms", func(w Watch) bool { return w.Quiet == time.Millisecond }},
		{"CUEMARKD_SCAN_INTERVAL", "1m", func(w Watch) bool { return w.ScanInterval == time.Minute }},
		{"CUEMARKD_SCAN_INTERVAL", "0", func(w Watch) bool { return w.ScanInterval == 0 }},
		{"CUEMARKD_SCAN_INTERVAL", "8760h", func(w Watch) bool { return w.ScanInterval == 8760*time.Hour }},
		{"CUEMARKD_WATCH_MAX_DIRS", "10000000", func(w Watch) bool { return w.MaxDirs == MaxWatchMaxDirs }},
		{"CUEMARKD_WATCH_MAX_DIRS", "007", func(w Watch) bool { return w.MaxDirs == 7 }},
	}
	for _, g := range good {
		w, err := x6Load(t, map[string]string{g.name: g.v})
		if err != nil || !g.check(w) {
			t.Errorf("%s=%q: %+v, %v", g.name, g.v, w, err)
		}
	}
}

// An empty value is "not set", never "zero": a blank line in an env file
// must not turn the schedule off or the quiet period to nothing.
func TestX6WatchConfigEmptyMeansDefault(t *testing.T) {
	w, err := x6Load(t, map[string]string{
		"CUEMARKD_WATCH": "", "CUEMARKD_WATCH_POLL_INTERVAL": "", "CUEMARKD_WATCH_QUIET": "",
		"CUEMARKD_WATCH_MAX_DIRS": "", "CUEMARKD_SCAN_INTERVAL": "",
	})
	if err != nil {
		t.Fatal(err)
	}
	want := Watch{Mode: WatchAuto, PollInterval: DefaultWatchPollInterval, Quiet: DefaultWatchQuiet, MaxDirs: DefaultWatchMaxDirs, ScanInterval: DefaultScanInterval, MissingGrace: DefaultScanMissingGrace}
	if w != want {
		t.Fatalf("%+v, want %+v", w, want)
	}
}

// Everything wrong at once is reported at once, and the settings are
// never printed with anything but the watch values.
func TestX6WatchConfigAllProblemsAtOnce(t *testing.T) {
	_, err := x6Load(t, map[string]string{
		"CUEMARKD_WATCH": "x", "CUEMARKD_WATCH_POLL_INTERVAL": "x", "CUEMARKD_WATCH_QUIET": "x",
		"CUEMARKD_WATCH_MAX_DIRS": "x", "CUEMARKD_SCAN_INTERVAL": "x",
	})
	if err == nil {
		t.Fatal("accepted")
	}
	for _, n := range []string{"CUEMARKD_WATCH:", "CUEMARKD_WATCH_POLL_INTERVAL", "CUEMARKD_WATCH_QUIET", "CUEMARKD_WATCH_MAX_DIRS", "CUEMARKD_SCAN_INTERVAL"} {
		if !strings.Contains(err.Error(), n) {
			t.Errorf("%s missing from: %v", n, err)
		}
	}
}
