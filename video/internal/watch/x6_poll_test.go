package watch

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

func TestX6SnapshotDeepTree(t *testing.T) {
	tr := newTree(t)
	rel := "lib"
	for i := range 40 {
		rel += fmt.Sprintf("/d%d", i)
	}
	tr.mkdir(rel)
	start := time.Now()
	s := tr.snap()
	if time.Since(start) > 5*time.Second {
		t.Fatal("slow")
	}
	if len(s.dirs) > maxDepth+2 {
		t.Fatalf("%d directories listed, the walk stops at depth %d", len(s.dirs), maxDepth)
	}
	shallow := "lib/d0/d1/d2"
	if !tr.changes(func() { tr.put(shallow+"/x.mkv", "x") }) {
		t.Fatal("change at depth 4 not seen")
	}
	// Deeper than the scanner reads: not a change, and no failure.
	if tr.changes(func() { tr.put(rel+"/y.mkv", "y") }) {
		t.Fatal("change below the scanner's depth limit counted")
	}
}

func TestX6SnapshotManyFiles(t *testing.T) {
	tr := newTree(t)
	for d := range 40 {
		for f := range 100 {
			tr.put(fmt.Sprintf("lib/d%02d/f%03d.mkv", d, f), "x")
		}
	}
	start := time.Now()
	a := tr.snap()
	if el := time.Since(start); el > 10*time.Second {
		t.Fatalf("4000 files took %v", el)
	}
	if len(a.dirs) != 41 {
		t.Fatalf("dirs %d", len(a.dirs))
	}
	if !a.equal(tr.snap()) {
		t.Fatal("an unchanged tree differs from itself")
	}
	if !tr.changes(func() { tr.rm("lib/d17/f050.mkv") }) {
		t.Fatal("one deletion among 4000 not seen")
	}
}

func TestX6SnapshotTypeFlips(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/thing/a.mkv", "a")
	s0 := tr.snap()
	tr.rm("lib/thing")
	tr.put("lib/thing", "now a file")
	s1 := tr.snap()
	if s0.equal(s1) {
		t.Fatal("directory replaced by a file is no change")
	}
	tr.rm("lib/thing")
	tr.put("lib/thing/a.mkv", "a")
	if s1.equal(tr.snap()) {
		t.Fatal("file replaced by a directory is no change")
	}
	// The same names and sizes recreated with new mtimes are a change too
	// (a copy over the same files).
	s2 := tr.snap()
	time.Sleep(5 * time.Millisecond)
	tr.rm("lib/thing/a.mkv")
	tr.put("lib/thing/a.mkv", "a")
	if err := os.Chtimes(tr.abs("lib/thing/a.mkv"), time.Now().Add(time.Minute), time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if s2.equal(tr.snap()) {
		t.Fatal("replaced file with a new mtime is no change")
	}
}

func TestX6SnapshotSymlinkLoops(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/a/b/x.mkv", "x")
	for _, l := range []struct{ target, at string }{{"../..", "lib/a/b/up"}, {".", "lib/self"}, {"loop2", "lib/loop1"}, {"loop1", "lib/loop2"}, {"/", "lib/rootlink"}, {"../../../..", "lib/a/escape"}} {
		if err := os.Symlink(l.target, tr.abs(l.at)); err != nil {
			t.Skipf("symlinks: %v", err)
		}
	}
	done := make(chan snapshot, 1)
	go func() { done <- tr.snap() }()
	select {
	case s := <-done:
		for k := range s.dirs {
			if strings.Contains(k, "up") || strings.Contains(k, "self") || strings.Contains(k, "root") || strings.Contains(k, "escape") || strings.Contains(k, "loop") {
				t.Fatalf("followed a link: %q", k)
			}
		}
		if len(s.dirs) != 3 {
			t.Fatalf("dirs %v", s.dirs)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("a symlink loop stalls the snapshot")
	}
	// A link replaced by a loop is a change (it is an entry), but what it
	// points to never is.
	if tr.changes(func() { tr.put("lib/a/escape-target.txt", "") }) == false {
		t.Fatal("a new file beside the links is no change")
	}
}

func TestX6SnapshotRootUnmountedOrEmptied(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/Film (2001).mkv", "f")
	full := tr.snap()
	// Unmounted: the folder is gone (or its mount point is an empty
	// directory above it).
	tr.rm("lib")
	gone1 := tr.snap()
	gone2 := tr.snap()
	if full.equal(gone1) {
		t.Fatal("a vanished folder is no change")
	}
	if !gone1.equal(gone2) {
		t.Fatal("an unavailable folder looks different every time (a scan every poll)")
	}
	// The mount point exists but is empty.
	tr.mkdir("lib")
	empty := tr.snap()
	if empty.equal(gone1) || empty.equal(full) {
		t.Fatal("empty folder equals the gone or the full one")
	}
	// A folder whose media root is not configured, or that tries to leave
	// its root, lists nothing outside.
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.mkv"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	rel, _ := filepath.Rel(tr.root, outside)
	for _, f := range []library.Folder{{Root: "nope", Path: "x"}, {Root: "m", Path: rel}, {Root: "m", Path: "../" + filepath.Base(outside)}, {Root: "m", Path: outside}, {Root: "m", Path: "lib/../../x"}} {
		s, err := takeSnapshot(context.Background(), tr.roots, []library.Folder{f})
		if err != nil {
			t.Fatalf("%+v: %v", f, err)
		}
		if len(s.dirs) != 1 {
			t.Fatalf("%+v: listed %v", f, s.dirs)
		}
		for k := range s.dirs {
			if !strings.HasSuffix(k, "!") {
				t.Fatalf("%+v: listed %q", f, k)
			}
		}
	}
}

func TestX6SnapshotPermissionFlips(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permissions are not enforced here")
	}
	tr := newTree(t)
	tr.put("lib/a/x.mkv", "x")
	before := tr.snap()
	if err := os.Chmod(tr.abs("lib"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(tr.abs("lib"), 0o755) })
	locked1, locked2 := tr.snap(), tr.snap()
	if before.equal(locked1) {
		t.Fatal("a library folder that became unreadable looks unchanged: it would be scanned as if nothing happened, then again on every flip")
	}
	if !locked1.equal(locked2) {
		t.Fatal("unreadable folder flaps")
	}
	if err := os.Chmod(tr.abs("lib"), 0o755); err != nil {
		t.Fatal(err)
	}
	if !before.equal(tr.snap()) {
		t.Fatal("permissions restored but the tree reads as changed")
	}
}

func TestX6SnapshotWhileTheTreeChanges(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib/a")
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			dir := fmt.Sprintf("lib/a/s%d", i%20)
			_ = os.MkdirAll(tr.abs(dir), 0o755)
			_ = os.WriteFile(tr.abs(dir+"/f.mkv"), []byte("x"), 0o644)
			_ = os.RemoveAll(tr.abs(fmt.Sprintf("lib/a/s%d", (i+7)%20)))
		}
	}()
	for range 200 {
		if _, err := takeSnapshot(context.Background(), tr.roots, []library.Folder{{Root: "m", Path: "lib"}}); err != nil {
			t.Fatalf("snapshot error during churn: %v", err)
		}
	}
	close(stop)
	wg.Wait()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := takeSnapshot(ctx, tr.roots, []library.Folder{{Root: "m", Path: "lib"}}); err == nil {
		t.Fatal("a cancelled snapshot returned a partial result as complete")
	}
}
