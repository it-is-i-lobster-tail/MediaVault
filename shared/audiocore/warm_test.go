package audiocore

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/storagelayout"
	"github.com/it-is-i-lobster-tail/mediavault/shared/warmcache"
)

func writeConfig(t *testing.T, extra string) string {
	t.Helper()
	d := t.TempDir()
	p := filepath.Join(d, "config.json")
	body := `{"state_dir": "/srv/state", "exchange_dir": "/srv/exchange", "scratch_dir": "/srv/scratch",
		"libraries": {"books": "/media/books"}, "library_kinds": {"books": "audiobook"}` + extra + `}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestArtworkWarmBytesSetting(t *testing.T) {
	c, err := LoadConfig(writeConfig(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	if c.ArtworkWarmBudget() != warmcache.DefaultBudget {
		t.Errorf("default budget %d", c.ArtworkWarmBudget())
	}
	for v, want := range map[string]int64{"0": 0, "1048576": 1 << 20} {
		c, err := LoadConfig(writeConfig(t, `, "artwork_warm_bytes": `+v))
		if err != nil || c.ArtworkWarmBudget() != want {
			t.Errorf("%s: %d, %v", v, c.ArtworkWarmBudget(), err)
		}
	}
	for _, v := range []string{"-1", "1099511627777", `"2GiB"`, "1.5"} {
		if _, err := LoadConfig(writeConfig(t, `, "artwork_warm_bytes": `+v)); err == nil {
			t.Errorf("%s accepted", v)
		}
	}
}

func TestGridSizesAreStoredSizes(t *testing.T) {
	for _, s := range ArtworkGridSizes {
		if !slices.Contains(ArtworkSizes, s) {
			t.Errorf("grid size %d is not stored", s)
		}
	}
	if !slices.IsSorted(ArtworkGridSizes) {
		t.Error("grid sizes are not smallest first")
	}
}

// The warm-up itself is tested in shared/warmcache; here, that the audio
// side honours its off switch and its shutdown.
func TestWarmArtworkOffAndShutdown(t *testing.T) {
	state := t.TempDir()
	hash := "ab" + string(bytes.Repeat([]byte{'0'}, 62))
	dir := filepath.Join(state, "artwork", "ab")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	a := &App{C: Config{StateDir: state}}
	for _, s := range ArtworkSizes {
		if err := os.WriteFile(a.ArtworkPath(hash, s), []byte("jpeg"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	off := int64(0)
	a.C.ArtworkWarmBytes = &off
	// Off: returns at once, without its start-up delay.
	start := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	a.WarmArtwork(ctx)
	// On, but shut down during the delay: returns promptly.
	a.C.ArtworkWarmBytes = nil
	cancel()
	a.WarmArtwork(ctx)
	if d := time.Since(start); d > warmcache.DefaultDelay/2 {
		t.Errorf("took %s", d)
	}
}

func TestAudioLayoutDirs(t *testing.T) {
	c, err := LoadConfig(writeConfig(t, `, "transcode": {"cache_dir": "/fast/cache", "cache_max_bytes": 1073741824}`))
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]storagelayout.Dir{}
	for _, d := range c.LayoutDirs() {
		got[d.Setting] = d
	}
	want := map[string]storagelayout.Tier{"state_dir": storagelayout.Fast, "exchange_dir": storagelayout.Fast, "scratch_dir": storagelayout.Fast,
		"transcode.cache_dir": storagelayout.Fast, "libraries books": storagelayout.Cold}
	for k, tier := range want {
		if got[k].Tier != tier {
			t.Errorf("%s: tier %q, want %q", k, got[k].Tier, tier)
		}
	}
	if !got["libraries books"].Media || got["state_dir"].Media {
		t.Errorf("media flags: %+v", got)
	}
}
