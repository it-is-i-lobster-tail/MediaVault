package warmcache

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tree makes files (slash path -> size) below a fresh directory.
func tree(t *testing.T, files map[string]int) string {
	t.Helper()
	dir := t.TempDir()
	for p, n := range files {
		full := filepath.Join(dir, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, bytes.Repeat([]byte{'x'}, n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func TestReadsOnlyTheSelectedSizes(t *testing.T) {
	dir := tree(t, map[string]int{
		"artwork/ab/ab1-s.jpg": 100, "artwork/ab/ab1-m.jpg": 200, "artwork/ab/ab1-l.jpg": 5000,
		"artwork/cd/cd1-s.jpg": 100, "artwork/tmp/x.jpg": 7000, "other/zz-s.jpg": 9000,
	})
	var logs bytes.Buffer
	r := Warm(context.Background(), openRoot(t, dir), Options{
		Label: "video artwork", Dir: "artwork", Suffixes: []string{"-s.jpg", "-m.jpg"}, Budget: DefaultBudget,
		Logger: slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if r.Files != 3 || r.Bytes != 400 || r.Full || r.Stopped {
		t.Errorf("result %+v, want 3 files, 400 bytes", r)
	}
	out := logs.String()
	if strings.Count(out, "\n") != 1 || !strings.Contains(out, "files=3") || !strings.Contains(out, "bytes=400") || !strings.Contains(out, "duration_ms=") {
		t.Errorf("want one log line with files, bytes and duration, got %q", out)
	}
}

func TestBudgetIsRespected(t *testing.T) {
	files := map[string]int{}
	for _, d := range []string{"aa", "bb", "cc"} {
		for _, n := range []string{"1", "2", "3", "4"} {
			files["artwork/"+d+"/"+d+n+"-96.jpg"] = 1000
			files["artwork/"+d+"/"+d+n+"-300.jpg"] = 3000
		}
	}
	dir := tree(t, files)
	for _, budget := range []int64{1, 999, 1000, 5500, 12000, 20000, 1 << 20} {
		r := Warm(context.Background(), openRoot(t, dir), Options{Dir: "artwork", Suffixes: []string{"-96.jpg", "-300.jpg"}, Budget: budget, Logger: quiet()})
		if r.Bytes > budget {
			t.Errorf("budget %d: read %d bytes", budget, r.Bytes)
		}
		// Priority: every small file before any larger one.
		wantSmall := min(budget/1000, 12)
		if budget < 1<<20 && r.Bytes < wantSmall*1000 {
			t.Errorf("budget %d: read %d bytes, want at least the %d small files", budget, r.Bytes, wantSmall)
		}
		if full := budget < 48000; r.Full != full {
			t.Errorf("budget %d: Full = %v", budget, r.Full)
		}
	}
}

func TestZeroBudgetIsOff(t *testing.T) {
	dir := tree(t, map[string]int{"artwork/ab/ab-s.jpg": 10})
	var logs bytes.Buffer
	r := Warm(context.Background(), openRoot(t, dir), Options{Dir: "artwork", Suffixes: []string{"-s.jpg"}, Budget: 0,
		Delay: time.Hour, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	if r != (Result{}) || logs.Len() != 0 {
		t.Errorf("budget 0 did something: %+v, %q", r, logs.String())
	}
}

func TestStopsOnShutdown(t *testing.T) {
	files := map[string]int{}
	for i := range 50 {
		files["artwork/aa/"+strings.Repeat("a", i+1)+"-s.jpg"] = 10
	}
	dir := tree(t, files)
	ctx, cancel := context.WithCancel(context.Background())
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	// A long pause per file: without the cancel this would take minutes.
	wait := Start(ctx, root, Options{Dir: "artwork", Suffixes: []string{"-s.jpg"}, Budget: DefaultBudget, Pause: 5 * time.Second, Logger: quiet()})
	time.Sleep(50 * time.Millisecond)
	cancel()
	done := make(chan struct{})
	go func() { wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("warm-up did not stop after its context ended")
	}

	// Cancelled during the start-up delay: nothing is read.
	ctx2, cancel2 := context.WithCancel(context.Background())
	cancel2()
	if r := Warm(ctx2, openRoot(t, dir), Options{Dir: "artwork", Suffixes: []string{"-s.jpg"}, Budget: DefaultBudget, Delay: time.Hour, Logger: quiet()}); r.Files != 0 {
		t.Errorf("read %d files after shutdown", r.Files)
	}
}

func TestLinksAreNotFollowed(t *testing.T) {
	outside := tree(t, map[string]int{"secret-s.jpg": 777, "dir/inner-s.jpg": 555})
	dir := tree(t, map[string]int{"artwork/ab/real-s.jpg": 10})
	links := map[string]string{
		"artwork/ab/escape-s.jpg": filepath.Join(outside, "secret-s.jpg"),
		"artwork/out":             filepath.Join(outside, "dir"),
		"artwork/ab/inside-s.jpg": filepath.Join(dir, "artwork/ab/real-s.jpg"),
		"artwork/ab/dotdot-s.jpg": "../../../" + filepath.Base(outside) + "/secret-s.jpg",
	}
	for l, target := range links {
		if err := os.Symlink(target, filepath.Join(dir, filepath.FromSlash(l))); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	r := Warm(context.Background(), openRoot(t, dir), Options{Dir: "artwork", Suffixes: []string{"-s.jpg"}, Budget: DefaultBudget, Logger: quiet()})
	if r.Files != 1 || r.Bytes != 10 {
		t.Errorf("result %+v: want only the one regular file inside the root", r)
	}

	// Even if a walk listed a link, the root refuses to open it out of
	// the root.
	root := openRoot(t, dir)
	if n, err := readOne(context.Background(), root, "artwork/ab/escape-s.jpg", 1<<20, make([]byte, 512)); err == nil || n != 0 {
		t.Errorf("read %d bytes through a link out of the root (err %v)", n, err)
	}
}

func TestMissingDirectory(t *testing.T) {
	r := Warm(context.Background(), openRoot(t, t.TempDir()), Options{Dir: "artwork", Suffixes: []string{"-s.jpg"}, Budget: DefaultBudget, Logger: quiet()})
	if r.Files != 0 || r.Stopped || r.Full {
		t.Errorf("result %+v", r)
	}
}
