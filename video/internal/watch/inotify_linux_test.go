//go:build linux

package watch

import (
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

type inoEnv struct {
	t      *testing.T
	tr     *tree
	w      *inoWatch
	b      *budget
	events chan struct{}
}

func startIno(t *testing.T, tr *tree, maxDirs int, folders ...library.Folder) *inoEnv {
	t.Helper()
	if len(folders) == 0 {
		folders = []library.Folder{{Root: "m", Path: "lib"}}
	}
	e := &inoEnv{t: t, tr: tr, b: &budget{}, events: make(chan struct{}, 10000)}
	e.b.left.Store(int64(maxDirs))
	w, err := startInotify(slog.New(slog.DiscardHandler), tr.roots, folders, e.b, func() {
		select {
		case e.events <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatalf("inotify: %v", err)
	}
	e.w = w.(*inoWatch)
	t.Cleanup(e.w.close)
	return e
}

// changed waits for a change notification, after dropping older ones.
func (e *inoEnv) changed(what string, fn func()) {
	e.t.Helper()
	e.drain()
	fn()
	select {
	case <-e.events:
	case <-time.After(5 * time.Second):
		e.t.Fatalf("%s: no change reported", what)
	}
}

func (e *inoEnv) quiet(what string, fn func()) {
	e.t.Helper()
	e.drain()
	fn()
	select {
	case <-e.events:
		e.t.Fatalf("%s: a change was reported", what)
	case <-time.After(300 * time.Millisecond):
	}
}

func (e *inoEnv) drain() {
	time.Sleep(50 * time.Millisecond) // let the kernel deliver what is in flight
	for {
		select {
		case <-e.events:
		default:
			return
		}
	}
}

// paths are the watched directories of folder 0, sorted.
func (e *inoEnv) paths() []string {
	e.w.mu.Lock()
	defer e.w.mu.Unlock()
	var out []string
	for ref := range e.w.byPath {
		out = append(out, ref.rel)
	}
	sort.Strings(out)
	return out
}

func (e *inoEnv) waitPaths(want ...string) {
	e.t.Helper()
	sort.Strings(want)
	deadline := time.Now().Add(5 * time.Second)
	for {
		got := e.paths()
		if equalStrings(got, want) {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("watched %q, want %q", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestInotifyTree(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/Film (2001)/Film (2001).mkv", "x")
	tr.put("lib/@eaDir/x.jpg", "x")
	tr.mkdir("lib/.hidden")
	e := startIno(t, tr, 1000)
	e.waitPaths(".", "Film (2001)")
	if !e.w.complete() {
		t.Fatal("not complete")
	}

	e.changed("create", func() { tr.put("lib/New (2020).mkv", "n") })
	e.changed("modify", func() { tr.put("lib/New (2020).mkv", "nn") })
	e.changed("touch", func() {
		if err := os.Chtimes(tr.abs("lib/New (2020).mkv"), time.Now(), time.Now().Add(-time.Hour)); err != nil {
			t.Fatal(err)
		}
	})
	e.changed("rename file", func() { tr.mv("lib/New (2020).mkv", "lib/Renamed (2020).mkv") })
	e.changed("delete file", func() { tr.rm("lib/Renamed (2020).mkv") })
	e.quiet("hidden file", func() { tr.put("lib/.part.mkv", "p") })
	e.quiet("NAS folder", func() { tr.put("lib/@eaDir/y.jpg", "y") })

	// New directories are watched as they appear, nested ones included.
	e.changed("nested directories", func() { tr.mkdir("lib/Show/Season 01/extras") })
	e.waitPaths(".", "Film (2001)", "Show", "Show/Season 01", "Show/Season 01/extras")
	e.changed("file deep down", func() { tr.put("lib/Show/Season 01/extras/a.mkv", "a") })

	// A directory renamed inside the library is watched under its new name.
	e.changed("rename directory", func() { tr.mv("lib/Show", "lib/Series") })
	e.waitPaths(".", "Film (2001)", "Series", "Series/Season 01", "Series/Season 01/extras")
	e.changed("file in a renamed directory", func() { tr.put("lib/Series/Season 01/b.mkv", "b") })

	// One moved out of the library is no longer watched, and what happens
	// in it is no change of the library.
	outside := t.TempDir()
	e.changed("move out", func() {
		if err := os.Rename(tr.abs("lib/Series"), filepath.Join(outside, "Series")); err != nil {
			t.Fatal(err)
		}
	})
	e.waitPaths(".", "Film (2001)")
	e.quiet("change in a moved-out directory", func() {
		if err := os.WriteFile(filepath.Join(outside, "Series", "c.mkv"), []byte("c"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	// Moved back in, it is watched again.
	e.changed("move in", func() {
		if err := os.Rename(filepath.Join(outside, "Series"), tr.abs("lib/Back")); err != nil {
			t.Fatal(err)
		}
	})
	e.waitPaths(".", "Film (2001)", "Back", "Back/Season 01", "Back/Season 01/extras")

	e.changed("delete tree", func() { tr.rm("lib/Back") })
	e.waitPaths(".", "Film (2001)")
	if left := e.b.left.Load(); left != 1000-2 {
		t.Fatalf("budget left %d, want %d", left, 1000-2)
	}

	// An ignore marker matters; below it nothing is watched.
	e.changed("marker", func() { tr.put("lib/Film (2001)/.ignore", "") })
}

func TestInotifySymlinkOutOfRootNotFollowed(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib/real")
	outside := t.TempDir()
	if err := os.Symlink(outside, tr.abs("lib/out")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", tr.abs("lib/alias")); err != nil {
		t.Fatal(err)
	}
	e := startIno(t, tr, 1000)
	e.waitPaths(".", "real")
	e.quiet("change behind a link out of the root", func() {
		if err := os.WriteFile(filepath.Join(outside, "x.mkv"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	// A link created later is not followed either.
	e.changed("new link", func() {
		if err := os.Symlink(outside, tr.abs("lib/out2")); err != nil {
			t.Fatal(err)
		}
	})
	e.waitPaths(".", "real")
}

func TestInotifyWatchCap(t *testing.T) {
	tr := newTree(t)
	for _, d := range []string{"a", "b", "c", "d"} {
		tr.mkdir("lib/" + d)
	}
	e := startIno(t, tr, 3)
	if e.w.complete() {
		t.Fatal("complete with 5 directories and a cap of 3")
	}
	if got := len(e.paths()); got != 3 {
		t.Fatalf("watched %d directories, want 3", got)
	}
	if left := e.b.left.Load(); left != 0 {
		t.Fatalf("budget left %d", left)
	}
	e.w.close()
	if left := e.b.left.Load(); left != 3 {
		t.Fatalf("close gave back budget to %d, want 3", left)
	}
}

func TestInotifyFolderGoneAndBack(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/sub/a.mkv", "a")
	e := startIno(t, tr, 1000)
	e.changed("folder deleted", func() { tr.rm("lib") })
	deadline := time.Now().Add(5 * time.Second)
	for e.w.complete() {
		if time.Now().After(deadline) {
			t.Fatal("still complete after the folder went")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.waitPaths()
	if left := e.b.left.Load(); left != 1000 {
		t.Fatalf("budget left %d", left)
	}
	tr.put("lib/sub2/b.mkv", "b")
	e.w.retry()
	if !e.w.complete() {
		t.Fatal("not complete after the folder came back")
	}
	e.waitPaths(".", "sub2")
	e.changed("change in the folder that came back", func() { tr.put("lib/c.mkv", "c") })

	// Moved away, the same.
	e.changed("folder moved", func() { tr.mv("lib", "lib-old") })
	e.waitPaths()
	e.quiet("change in the moved-away folder", func() { tr.put("lib-old/d.mkv", "d") })
}

func TestInotifyMissingAtStart(t *testing.T) {
	tr := newTree(t)
	e := startIno(t, tr, 1000, library.Folder{Root: "m", Path: "later"}, library.Folder{Root: "nope", Path: "."})
	if e.w.complete() {
		t.Fatal("complete with folders missing")
	}
	tr.mkdir("later")
	e.w.retry()
	if e.w.complete() {
		t.Fatal("complete with an unknown root")
	}
	if got := e.paths(); !equalStrings(got, []string{"."}) {
		t.Fatalf("watched %q", got)
	}
}

func TestInotifyOverflowRewatches(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib/a")
	e := startIno(t, tr, 1000)
	e.waitPaths(".", "a")
	// Directories made while events were being lost are found by the
	// rebuild.
	e.w.mu.Lock()
	e.w.removeWatches(e.w.byPath[dirRef{0, "a"}])
	e.w.mu.Unlock()
	tr.mkdir("lib/b")
	e.waitPaths(".", "b")
	if !e.w.handle(-1, syscall.IN_Q_OVERFLOW, "") {
		t.Fatal("an overflow is no change")
	}
	e.waitPaths(".", "a", "b")
	if left := e.b.left.Load(); left != 1000-3 {
		t.Fatalf("budget left %d", left)
	}
}

func TestInotifyRewalkKeepsWatches(t *testing.T) {
	// Walking a watched directory again (a new directory event for one
	// already watched) keeps one watch per directory.
	tr := newTree(t)
	tr.mkdir("lib/a/deep")
	e := startIno(t, tr, 1000)
	e.waitPaths(".", "a", "a/deep")
	e.w.mu.Lock()
	epoch := e.w.epoch
	e.w.mu.Unlock()
	ok := e.w.addTree(0, "a", epoch)
	if !ok {
		t.Fatal("re-adding a watched directory failed")
	}
	e.waitPaths(".", "a", "a/deep")
}

func TestInotifyUnreadableDirectory(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: permissions are not enforced")
	}
	tr := newTree(t)
	tr.put("lib/locked/a.mkv", "a")
	if err := os.Chmod(tr.abs("lib/locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(tr.abs("lib/locked"), 0o755) })
	e := startIno(t, tr, 1000)
	e.waitPaths(".")
	e.changed("beside it", func() { tr.put("lib/b.mkv", "b") })
	// Once readable it is a change, and watched.
	e.changed("readable", func() { os.Chmod(tr.abs("lib/locked"), 0o755) })
	e.waitPaths(".", "locked")
	e.changed("inside it", func() { tr.put("lib/locked/c.mkv", "c") })
}

// An overflow that comes again right after a rebuild does not rebuild in a
// loop: the library is polled (incomplete, no watches) for a back-off that
// doubles, then watched again.
func TestInotifyRepeatedOverflowBacksOff(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib/a/b")
	e := startIno(t, tr, 1000)
	all := []string{".", "a", "a/b"}
	e.waitPaths(all...)
	e.w.handle(-1, syscall.IN_Q_OVERFLOW, "")
	e.waitPaths(all...) // the first one rebuilds at once
	deadline := time.Now().Add(5 * time.Second)
	for !e.w.complete() {
		if time.Now().After(deadline) {
			t.Fatal("not complete after the first rebuild")
		}
		time.Sleep(10 * time.Millisecond)
	}
	for _, want := range []time.Duration{overflowBackoffMin, 2 * overflowBackoffMin} {
		at := time.Now()
		e.w.handle(-1, syscall.IN_Q_OVERFLOW, "")
		if e.w.complete() {
			t.Fatal("complete while backing off")
		}
		if got := e.paths(); len(got) != 0 {
			t.Fatalf("watched %q while backing off", got)
		}
		if left := e.b.left.Load(); left != 1000 {
			t.Fatalf("budget %d while backing off", left)
		}
		e.waitPathsWithin(want+5*time.Second, all...)
		if waited := time.Since(at); waited < want {
			t.Fatalf("watched again after %v, back-off %v", waited, want)
		}
		e.w.mu.Lock()
		backoff := e.w.backoff
		e.w.mu.Unlock()
		if backoff != want {
			t.Fatalf("back-off %v, want %v", backoff, want)
		}
	}
	if left := e.b.left.Load(); left != 1000-3 {
		t.Fatalf("budget %d", left)
	}
}

func (e *inoEnv) waitPathsWithin(d time.Duration, want ...string) {
	e.t.Helper()
	sort.Strings(want)
	deadline := time.Now().Add(d)
	for {
		got := e.paths()
		if equalStrings(got, want) {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("watched %q, want %q", got, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A watched tree moved within the library (both ends watched) keeps its
// watches, and the old path holds none; a new directory at the old path is
// watched as itself.
func TestInotifyMoveWithinLibraryRemaps(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib/a/x/y")
	tr.mkdir("lib/b")
	e := startIno(t, tr, 1000)
	e.waitPaths(".", "a", "a/x", "a/x/y", "b")
	e.changed("move", func() { tr.mv("lib/a/x", "lib/b/x") })
	e.waitPaths(".", "a", "b", "b/x", "b/x/y")
	e.changed("new dir at the old path", func() { tr.mkdir("lib/a/x/z") })
	e.waitPaths(".", "a", "a/x", "a/x/z", "b", "b/x", "b/x/y")
	e.changed("file in the moved tree", func() { tr.put("lib/b/x/y/f.mkv", "f") })
	if left := e.b.left.Load(); left != 1000-7 {
		t.Fatalf("budget %d, want %d", left, 1000-7)
	}
}
