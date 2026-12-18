package config

import (
	"strings"
	"testing"
)

func TestArtworkWarmBytes(t *testing.T) {
	dir := t.TempDir()
	c, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir}))
	if err != nil {
		t.Fatal(err)
	}
	if c.ArtworkWarm.Bytes != 2<<30 {
		t.Errorf("default %d, want 2 GiB", c.ArtworkWarm.Bytes)
	}
	for v, want := range map[string]int64{"0": 0, "1048576": 1 << 20, " 4294967296 ": 4 << 30} {
		c, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES": v}))
		if err != nil || c.ArtworkWarm.Bytes != want {
			t.Errorf("%q: %d, %v; want %d", v, c.ArtworkWarm.Bytes, err, want)
		}
	}
	// Every bad value is reported with the others, naming its variable.
	for _, v := range []string{"-1", "2GiB", "1e9", "1099511627777", "lots"} {
		_, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES": v, "MEDIAVAULT_LOG_FORMAT": "xml"}))
		if !hasVar(err, "MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES") || !hasVar(err, "MEDIAVAULT_LOG_FORMAT") || !hasVar(err, "MEDIAVAULT_DATA_DIR") {
			t.Errorf("%q: error %v does not report every problem", v, err)
		}
	}
	if s := c.LogValue().String(); !strings.Contains(s, "artwork_warm_bytes") {
		t.Errorf("LogValue lacks the setting: %s", s)
	}
}
