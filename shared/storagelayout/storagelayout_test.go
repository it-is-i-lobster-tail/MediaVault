package storagelayout

import (
	"bytes"
	"log/slog"
	"runtime"
	"strings"
	"testing"
)

func fakeDevices(m map[string]uint64) Device {
	return func(p string) (uint64, bool) {
		d, ok := m[p]
		return d, ok
	}
}

func TestSameDeviceWarning(t *testing.T) {
	dirs := []Dir{
		{Setting: "MEDIAVAULT_DATA_DIR", Path: "/data", Tier: Fast},
		{Setting: "state_dir", Path: "/state", Tier: Fast},
		{Setting: "transcode.cache_dir", Path: "/cache", Tier: Fast},
		{Setting: "MEDIAVAULT_MEDIA_ROOTS films", Path: "/media/films", Tier: Cold, Media: true},
		{Setting: "podcasts.store", Path: "/pods", Tier: Cold},
		{Setting: "libraries main", Path: "/media/music", Tier: Cold, Media: true},
	}
	cases := []struct {
		name  string
		devs  map[string]uint64
		warn  bool
		names []string // fast settings the warning must name
		not   []string // settings it must not name
	}{
		{"all apart", map[string]uint64{"/data": 1, "/state": 1, "/cache": 1, "/media/films": 2, "/pods": 2, "/media/music": 3}, false, nil, nil},
		{"data dir with films", map[string]uint64{"/data": 2, "/state": 1, "/cache": 1, "/media/films": 2, "/pods": 1, "/media/music": 3}, true,
			[]string{"MEDIAVAULT_DATA_DIR=/data"}, []string{"state_dir", "transcode.cache_dir"}},
		{"cold beside fast is fine", map[string]uint64{"/data": 1, "/state": 1, "/cache": 1, "/media/films": 2, "/pods": 1, "/media/music": 3}, false, nil, nil},
		{"one disk", map[string]uint64{"/data": 7, "/state": 7, "/cache": 7, "/media/films": 7, "/pods": 7, "/media/music": 7}, true,
			[]string{"MEDIAVAULT_DATA_DIR", "state_dir", "transcode.cache_dir"}, nil},
		{"unknown devices", map[string]uint64{}, false, nil, nil},
	}
	for _, c := range cases {
		var buf bytes.Buffer
		Check(slog.New(slog.NewTextHandler(&buf, nil)), dirs, fakeDevices(c.devs))
		out := buf.String()
		var warns []string
		infos := 0
		for _, l := range strings.Split(strings.TrimSpace(out), "\n") {
			switch {
			case strings.Contains(l, "level=WARN"):
				warns = append(warns, l)
			case strings.Contains(l, "storage directory"):
				infos++
			}
		}
		if infos != len(dirs) {
			t.Errorf("%s: %d directory lines, want %d:\n%s", c.name, infos, len(dirs), out)
		}
		if c.warn != (len(warns) == 1) || len(warns) > 1 {
			t.Errorf("%s: warnings %q, want one: %v", c.name, warns, c.warn)
			continue
		}
		for _, n := range c.names {
			if !strings.Contains(warns[0], n) {
				t.Errorf("%s: warning does not name %s: %s", c.name, n, warns[0])
			}
		}
		for _, n := range c.not {
			if len(warns) == 1 && strings.Contains(warns[0], n) {
				t.Errorf("%s: warning names %s: %s", c.name, n, warns[0])
			}
		}
		if len(c.devs) == 0 && strings.Contains(out, "device=") {
			t.Errorf("%s: logged a device it does not know: %s", c.name, out)
		}
	}
}

func TestDirectoryLineCarriesTierAndDevice(t *testing.T) {
	var buf bytes.Buffer
	Check(slog.New(slog.NewTextHandler(&buf, nil)), []Dir{{Setting: "MEDIAVAULT_DATA_DIR", Path: "/data", Tier: Fast}},
		fakeDevices(map[string]uint64{"/data": 259<<8 | 3}))
	if out := buf.String(); !strings.Contains(out, "tier=fast") || !strings.Contains(out, "device=259:3") || !strings.Contains(out, "path=/data") {
		t.Errorf("line %q", out)
	}
}

func TestRealDevice(t *testing.T) {
	dir := t.TempDir()
	dev, ok := deviceOf(dir)
	if runtime.GOOS != "linux" {
		if ok {
			t.Errorf("device known off Linux")
		}
		return
	}
	if !ok {
		t.Fatal("no device for a temporary directory")
	}
	if d2, ok := deviceOf(dir); !ok || d2 != dev {
		t.Errorf("device changed: %d, %d", dev, d2)
	}
	if _, ok := deviceOf(dir + "/missing"); ok {
		t.Error("device for a missing directory")
	}
	// Never fails start-up: a missing directory is logged without a device.
	Log(slog.New(slog.DiscardHandler), []Dir{{Setting: "x", Path: dir + "/missing", Tier: Fast}})
}
