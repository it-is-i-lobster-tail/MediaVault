package backup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// With the clock behind existing backups, this run's backup is kept and so
// is every newer one; a warning says so.
func TestClockBehindKeepsOwnAndNewer(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	out := t.TempDir()
	newer := prefix + x5Stamp(100) + dbSuffix
	x5Touch(t, out, newer)
	x5Touch(t, out, prefix+x5Stamp(100)+keySuffix)
	older := prefix + x5Stamp(-100) + dbSuffix
	x5Touch(t, out, older)
	o := opts(data, out, x5T0)
	o.Keep = 1
	res, err := Run(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	names := x5Names(t, out)
	for _, n := range []string{filepath.Base(res.Path), newer, prefix + x5Stamp(100) + keySuffix} {
		if !slices.Contains(names, n) {
			t.Errorf("%s pruned; left %v", n, names)
		}
	}
	if slices.Contains(names, older) {
		t.Errorf("an older backup was kept: %v", names)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "later time") {
		t.Errorf("warnings %q", res.Warnings)
	}
	// A normal run warns about nothing.
	o.Now = func() time.Time { return x5T0.Add(200 * time.Second) }
	if res, err = Run(ctx, o); err != nil || len(res.Warnings) != 0 {
		t.Fatalf("%v %q", err, res.Warnings)
	}
}

// All or nothing: a key that cannot be copied fails the run, and no
// database copy of that run is left behind.
func TestKeyFailureLeavesNoBackup(t *testing.T) {
	ctx := context.Background()
	for name, setup := range map[string]func(data, out string){
		"too large": func(data, _ string) {
			os.WriteFile(filepath.Join(data, keyName), bytes.Repeat([]byte("k"), maxKeyFile+1), 0o600)
		},
		"a directory": func(data, _ string) { os.Mkdir(filepath.Join(data, keyName), 0o700) },
		"name taken":  func(_, out string) { x5Touch(t, out, prefix+x5Stamp(0)+keySuffix) },
		"name a link": func(_, out string) { os.Symlink("/nowhere", filepath.Join(out, prefix+x5Stamp(0)+keySuffix)) },
		"name a dir":  func(_, out string) { os.Mkdir(filepath.Join(out, prefix+x5Stamp(0)+keySuffix), 0o700) },
		"unreadable":  func(data, _ string) { os.WriteFile(filepath.Join(data, keyName), []byte("k"), 0o000) },
	} {
		t.Run(name, func(t *testing.T) {
			if name == "unreadable" && os.Getuid() == 0 {
				t.Skip("root reads anything")
			}
			data, _ := newDataDir(t)
			os.WriteFile(filepath.Join(data, keyName), []byte("key"), 0o600)
			out := t.TempDir()
			if name == "too large" || name == "a directory" || name == "unreadable" {
				os.Remove(filepath.Join(data, keyName))
			}
			setup(data, out)
			before := x5Names(t, out)
			_, err := Run(ctx, opts(data, out, x5T0))
			if err == nil {
				t.Fatal("accepted")
			}
			if strings.HasPrefix(name, "name") && !errors.Is(err, ErrExists) {
				t.Errorf("err = %v, want ErrExists", err)
			}
			if after := x5Names(t, out); !slices.Equal(before, after) {
				t.Errorf("a failed run changed the directory: %v -> %v", before, after)
			}
		})
	}
}

// Temp files and work directories of crashed runs are removed once a day
// old; younger ones (a run in progress) and look-alikes stay.
func TestStaleTempsPruned(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	out := t.TempDir()
	old := time.Now().Add(-25 * time.Hour)
	staleFile := "." + prefix + x5Stamp(-9) + dbSuffix + ".0123456789abcdef.tmp"
	staleKey := "." + prefix + x5Stamp(-9) + keySuffix + ".0123456789abcdef.tmp"
	staleDir := "." + prefix + x5Stamp(-8) + dbSuffix + ".fedcba9876543210.tmp"
	fresh := "." + prefix + x5Stamp(-7) + dbSuffix + ".00112233aabbccdd.tmp"
	alikes := []string{
		"." + prefix + x5Stamp(-9) + dbSuffix + ".0123.tmp", "." + prefix + x5Stamp(-9) + dbSuffix + ".FFFFFFFFFFFFFFFF.tmp",
		prefix + x5Stamp(-9) + dbSuffix + ".0123456789abcdef.tmp", ".notes.0123456789abcdef.tmp",
	}
	for _, n := range append([]string{staleFile, staleKey, fresh}, alikes...) {
		x5Touch(t, out, n)
	}
	os.Mkdir(filepath.Join(out, staleDir), 0o700)
	x5Touch(t, filepath.Join(out, staleDir), workDB)
	x5Touch(t, filepath.Join(out, staleDir), workDB+"-journal")
	for _, n := range append([]string{staleFile, staleKey, staleDir, fresh}, alikes...) {
		if n == fresh {
			continue
		}
		if err := os.Chtimes(filepath.Join(out, n), old, old); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Run(ctx, opts(data, out, x5T0))
	if err != nil {
		t.Fatal(err)
	}
	names := x5Names(t, out)
	for _, n := range []string{staleFile, staleKey, staleDir} {
		if slices.Contains(names, n) {
			t.Errorf("stale %s left", n)
		}
		if !slices.Contains(res.Pruned, n) {
			t.Errorf("stale %s not reported in %v", n, res.Pruned)
		}
	}
	for _, n := range append([]string{fresh}, alikes...) {
		if !slices.Contains(names, n) {
			t.Errorf("%s removed", n)
		}
	}
}
