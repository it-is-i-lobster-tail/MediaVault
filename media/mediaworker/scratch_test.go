package mediaworker

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// fsAnswer stands in for the file system's tmpfs check, recording the
// directory asked about.
func fsAnswer(tmpfs bool, err error, asked *string) func(string) (bool, error) {
	return func(dir string) (bool, error) {
		*asked = dir
		return tmpfs, err
	}
}

// TestScratchMustBeTmpfs: plaintext media in the scratch dir never goes to
// a disk, so a scratch dir that is not a tmpfs refuses the start unless the
// override is set; health says which it is.
func TestScratchMustBeTmpfs(t *testing.T) {
	var asked string
	scratch := t.TempDir()
	_, err := New(t.Context(), Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: scratch, onTmpfs: fsAnswer(false, nil, &asked)})
	if !errors.Is(err, ErrScratchNotTmpfs) {
		t.Fatalf("disk scratch without the override: %v, want ErrScratchNotTmpfs", err)
	}
	if want := filepath.Join(scratch, scratchSubdir); asked != want {
		t.Errorf("checked %q, want the worker's own subdirectory %q", asked, want)
	}
	failed := errors.New("statfs failed")
	if _, err := New(t.Context(), Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: t.TempDir(), ScratchOnDisk: true, onTmpfs: fsAnswer(false, failed, &asked)}); !errors.Is(err, failed) {
		t.Errorf("a failed check: %v, want the failure, even with the override", err)
	}

	for _, c := range []struct {
		name          string
		tmpfs, onDisk bool
	}{
		{"tmpfs", true, false},
		{"tmpfs with the override", true, true},
		{"disk with the override", false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEnv(t, func(cfg *Config) { cfg.ScratchOnDisk = c.onDisk; cfg.onTmpfs = fsAnswer(c.tmpfs, nil, &asked) })
			if e.srv.ScratchTmpfs() != c.tmpfs {
				t.Errorf("ScratchTmpfs() = %v, want %v", e.srv.ScratchTmpfs(), c.tmpfs)
			}
			h := e.health().Scratch
			if h.Tmpfs != c.tmpfs || h.TotalBytes != defaultHLSTotalScratchBytes {
				t.Errorf("health scratch %+v, want tmpfs %v and %d bytes", h, c.tmpfs, int64(defaultHLSTotalScratchBytes))
			}
		})
	}
}

// TestScratchCapsForMemory: the defaults fit a tmpfs in memory, and the
// download cache must fit in the total, at its boundary, with the default
// total and a configured one.
func TestScratchCapsForMemory(t *testing.T) {
	if defaultHLSScratchBytes != 512<<20 || defaultHLSTotalScratchBytes != 2<<30 {
		t.Errorf("defaults %d per job, %d in all; want 512 MiB and 2 GiB", defaultHLSScratchBytes, defaultHLSTotalScratchBytes)
	}
	e := newEnv(t, nil)
	if c := e.srv.cfg; c.HLSScratchBytes != 512<<20 || c.HLSTotalScratchBytes != 2<<30 {
		t.Errorf("applied %d per job, %d in all; want 512 MiB and 2 GiB", c.HLSScratchBytes, c.HLSTotalScratchBytes)
	}

	refused := func(mod func(*Config)) error {
		cfg := Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: t.TempDir(), ScratchOnDisk: true}
		mod(&cfg)
		_, err := New(t.Context(), cfg)
		return err
	}
	if err := refused(func(c *Config) { c.DownloadCacheBytes = defaultHLSTotalScratchBytes + 1 }); !errors.Is(err, ErrCacheOverScratch) {
		t.Errorf("cache one byte over the default total: %v, want ErrCacheOverScratch", err)
	}
	if err := refused(func(c *Config) { c.HLSTotalScratchBytes = 256 << 20; c.DownloadCacheBytes = 256<<20 + 1 }); !errors.Is(err, ErrCacheOverScratch) {
		t.Errorf("cache one byte over the total: %v, want ErrCacheOverScratch", err)
	}
	for _, mod := range []func(*Config){
		func(c *Config) { c.DownloadCacheBytes = defaultHLSTotalScratchBytes },
		func(c *Config) { c.HLSTotalScratchBytes = 256 << 20; c.DownloadCacheBytes = 256 << 20 },
	} {
		e := newEnv(t, mod)
		if c := e.srv.cfg; c.DownloadCacheBytes != c.HLSTotalScratchBytes {
			t.Errorf("cache %d equal to the total %d not kept", c.DownloadCacheBytes, c.HLSTotalScratchBytes)
		}
	}
}

// TestScratchSubdirSymlinkRefused: the worker's own subdirectory is where
// files go, so a symlink in its place (to a disk, say) is refused whatever
// the file system check says, with or without the override.
func TestScratchSubdirSymlinkRefused(t *testing.T) {
	for _, onDisk := range []bool{false, true} {
		scratch, elsewhere := t.TempDir(), t.TempDir()
		if err := os.Symlink(elsewhere, filepath.Join(scratch, scratchSubdir)); err != nil {
			t.Fatal(err)
		}
		var asked string
		_, err := New(t.Context(), Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: scratch, ScratchOnDisk: onDisk, onTmpfs: fsAnswer(true, nil, &asked)})
		if err == nil {
			t.Errorf("override %v: started on a scratch subdirectory that is a symlink", onDisk)
		}
		if ents, _ := os.ReadDir(elsewhere); len(ents) != 0 {
			t.Errorf("override %v: the worker wrote %d entries through the symlink", onDisk, len(ents))
		}
	}
}

// TestScratchFitsCaps: the scratch file system must hold the HLS total,
// the download cache and ScratchMarginBytes, checked at its boundary, with
// the override as without it.
func TestScratchFitsCaps(t *testing.T) {
	var asked string
	const total, cache = 256 << 20, 128 << 20
	need := int64(total + cache + ScratchMarginBytes)
	caps := func(c *Config) { c.HLSTotalScratchBytes, c.DownloadCacheBytes = total, cache }
	for _, onDisk := range []bool{false, true} {
		cfg := Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: t.TempDir(), ScratchOnDisk: onDisk,
			onTmpfs:     fsAnswer(!onDisk, nil, &asked),
			scratchSize: func(string) (int64, error) { return need - 1, nil }}
		caps(&cfg)
		if _, err := New(t.Context(), cfg); !errors.Is(err, ErrScratchTooSmall) {
			t.Errorf("override %v, scratch one byte short: %v, want ErrScratchTooSmall", onDisk, err)
		}
	}
	failed := errors.New("statfs failed")
	if _, err := New(t.Context(), Config{Roots: map[string]string{"a": t.TempDir()}, ScratchDir: t.TempDir(), ScratchOnDisk: true,
		scratchSize: func(string) (int64, error) { return 0, failed }}); !errors.Is(err, failed) {
		t.Errorf("a failed size read: %v, want the failure", err)
	}
	e := newEnv(t, func(c *Config) {
		caps(c)
		c.scratchSize = func(string) (int64, error) { return need, nil }
	})
	if c := e.srv.cfg; c.HLSTotalScratchBytes != total || c.DownloadCacheBytes != cache {
		t.Errorf("scratch of exactly the caps: started with %d and %d", c.HLSTotalScratchBytes, c.DownloadCacheBytes)
	}
}
