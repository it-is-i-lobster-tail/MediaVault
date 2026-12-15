//go:build linux

package watch

import (
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

func x6Fds(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skipf("no /proc: %v", err)
	}
	return len(es)
}

// realDirs lists the directories of lib/ the way the scanner would (no
// links followed, hidden and system names skipped), relative paths.
func (tr *tree) x6RealDirs(sub string) []string {
	var out []string
	base := tr.abs(sub)
	_ = filepath.WalkDir(base, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		rel, _ := filepath.Rel(base, p)
		rel = filepath.ToSlash(rel)
		if rel != "." {
			for _, part := range strings.Split(rel, "/") {
				if !relevantName(part) {
					return filepath.SkipDir
				}
			}
		}
		out = append(out, rel)
		return nil
	})
	sort.Strings(out)
	return out
}

func TestX6InotifyMovedInTreeIsWatchedToTheLeaves(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib")
	tr.mkdir("staging/Show/Season 01/extras/deeper")
	tr.put("staging/Show/Season 01/a.mkv", "a")
	e := startIno(t, tr, 1000)
	e.changed("moved-in tree", func() { tr.mv("staging/Show", "lib/Show") })
	e.waitPaths(tr.x6RealDirs("lib")...)
	e.changed("file at the leaf of the moved-in tree", func() { tr.put("lib/Show/Season 01/extras/deeper/x.mkv", "x") })
	// Moved out again: no stale watches, and its later changes are silent.
	e.changed("moved out", func() { tr.mv("lib/Show", "staging/Show") })
	e.waitPaths(".")
	e.quiet("a change in the tree that left", func() { tr.put("staging/Show/Season 01/b.mkv", "b") })
}

func TestX6InotifyStormKeepsWatchesConsistent(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib")
	e := startIno(t, tr, 100000)
	for round := range 30 {
		for i := range 40 {
			d := fmt.Sprintf("lib/g%d/h%d", i%6, (i+round)%5)
			_ = os.MkdirAll(tr.abs(d+"/sub"), 0o755)
			_ = os.WriteFile(tr.abs(d+"/f.mkv"), []byte("x"), 0o644)
			if i%3 == 0 {
				dst := fmt.Sprintf("lib/g%d/moved%d_%d", (i+1)%6, round, i)
				_ = os.MkdirAll(filepath.Dir(tr.abs(dst)), 0o755)
				_ = os.Rename(tr.abs(d), tr.abs(dst))
			}
			if i%5 == 0 {
				_ = os.RemoveAll(tr.abs(fmt.Sprintf("lib/g%d", (i+2)%6)))
			}
		}
	}
	// What is watched is exactly what exists once the events are handled.
	deadline := time.Now().Add(10 * time.Second)
	for {
		want := tr.x6RealDirs("lib")
		if got := e.paths(); equalStrings(got, want) {
			break
		} else if time.Now().After(deadline) {
			missing := x6Diff(want, got)
			seen := "n/a"
			if len(missing) > 0 {
				e.drain()
				tr.put("lib/"+missing[0]+"/late.mkv", "x")
				select {
				case <-e.events:
					seen = "reported"
				case <-time.After(2 * time.Second):
					seen = "NOT reported by inotify"
				}
			}
			t.Fatalf("after the storm %d watches, %d directories exist\nwatched-only: %v\nunwatched: %v\na new file in the first unwatched directory is %s", len(got), len(want), x6Diff(got, want), missing, seen)
		}
		time.Sleep(50 * time.Millisecond)
	}
	// And the budget is balanced.
	if got, want := e.b.left.Load(), int64(100000-len(e.paths())); got != want {
		t.Fatalf("budget %d with %d watches, want %d (watches leaked or double-returned)", got, len(e.paths()), want)
	}
}

func x6Diff(a, b []string) []string {
	in := map[string]bool{}
	for _, s := range b {
		in[s] = true
	}
	var out []string
	for _, s := range a {
		if !in[s] {
			out = append(out, s)
		}
	}
	return out
}

func TestX6InotifyWatchCapAndBudgetReturn(t *testing.T) {
	tr := newTree(t)
	for i := range 10 {
		tr.mkdir(fmt.Sprintf("lib/d%d/e", i))
	}
	b := &budget{}
	b.left.Store(4)
	w, err := startInotify(nopLog(), tr.roots, []library.Folder{{Root: "m", Path: "lib"}}, b, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if w.complete() || w.watched() != 4 {
		t.Fatalf("complete=%v watched=%d with a cap of 4 over 21 directories", w.complete(), w.watched())
	}
	if b.left.Load() != 0 {
		t.Fatalf("budget left %d", b.left.Load())
	}
	// A second library finds nothing left but still starts (polled).
	w2, err := startInotify(nopLog(), tr.roots, []library.Folder{{Root: "m", Path: "lib"}}, b, func() {})
	if err == nil {
		if w2.complete() {
			t.Fatal("second library complete with no budget")
		}
		w2.close()
	}
	w.close()
	if b.left.Load() != 4 {
		t.Fatalf("budget %d after close, want 4", b.left.Load())
	}
}

func TestX6InotifyDoesNotFollowLinks(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/a/x.mkv", "x")
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(outside, "o"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, l := range []struct{ target, at string }{{outside, "lib/out"}, {"..", "lib/a/up"}, {".", "lib/self"}, {"a", "lib/alias"}} {
		if err := os.Symlink(l.target, tr.abs(l.at)); err != nil {
			t.Fatal(err)
		}
	}
	e := startIno(t, tr, 1000)
	e.waitPaths(".", "a")
	e.quiet("a change outside the library through a link", func() {
		if err := os.WriteFile(filepath.Join(outside, "o", "new.mkv"), []byte("n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	// A link created later is not followed either.
	e.changed("a new link", func() {
		if err := os.Symlink(outside, tr.abs("lib/late")); err != nil {
			t.Fatal(err)
		}
	})
	e.waitPaths(".", "a")
}

func TestX6InotifyNoFDLeakOnRepeatedStartStop(t *testing.T) {
	tr := newTree(t)
	for i := range 20 {
		tr.mkdir(fmt.Sprintf("lib/d%d/e", i))
	}
	base := x6Fds(t)
	for range 50 {
		b := &budget{}
		b.left.Store(1000)
		w, err := startInotify(nopLog(), tr.roots, []library.Folder{{Root: "m", Path: "lib"}}, b, func() {})
		if err != nil {
			t.Fatal(err)
		}
		w.close()
	}
	time.Sleep(100 * time.Millisecond)
	if now := x6Fds(t); now > base+2 {
		t.Fatalf("%d descriptors before, %d after 50 start/stop cycles", base, now)
	}
}

func TestX6ServiceFDsReleasedWhenLibraryDeletedAndOnShutdown(t *testing.T) {
	tr := newTree(t)
	for i := range 30 {
		tr.mkdir(fmt.Sprintf("lib/d%d/e", i))
	}
	libs := newFakeLibs(lib("L1", "lib"), lib("L2", "lib"))
	libs.setLast("L1", time.Now().Add(time.Hour).UnixMilli())
	libs.setLast("L2", time.Now().Add(time.Hour).UnixMilli())
	base := x6Fds(t)
	sc := newX6Scans(realClock{})
	stop := x6Run(t, tr, libs, sc, Options{Mode: config.WatchAuto, MaxDirs: 10000, PollInterval: 50 * time.Millisecond, Quiet: 50 * time.Millisecond}, nil)
	time.Sleep(300 * time.Millisecond)
	during := x6Fds(t)
	if during < base+2 {
		t.Skipf("inotify not in use (%d -> %d descriptors)", base, during)
	}
	libs.set(lib("L1", "lib"))
	deadline := time.Now().Add(5 * time.Second)
	for x6Fds(t) >= during {
		if time.Now().After(deadline) {
			t.Fatalf("deleting a library kept its inotify instance: %d descriptors while both ran, %d after", during, x6Fds(t))
		}
		time.Sleep(20 * time.Millisecond)
	}
	libs.set()
	stop()
	time.Sleep(100 * time.Millisecond)
	if now := x6Fds(t); now > base+1 {
		t.Fatalf("%d descriptors before, %d after shutdown", base, now)
	}
}

// The library's own folder replaced (unmounted and mounted again, or
// removed and recreated): the watch comes back or the poll net notices.
func TestX6ServiceLibraryFolderReplaced(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/a.mkv", "a")
	libs := newFakeLibs(lib("L1", "lib"))
	libs.setLast("L1", time.Now().Add(time.Hour).UnixMilli())
	sc := newX6Scans(realClock{})
	sc.hold = 40 * time.Millisecond
	x6Run(t, tr, libs, sc, Options{Mode: config.WatchAuto, MaxDirs: 1000, PollInterval: 30 * time.Millisecond, NetInterval: 30 * time.Millisecond, Quiet: 80 * time.Millisecond}, nil)
	time.Sleep(300 * time.Millisecond)
	tr.rm("lib")
	time.Sleep(200 * time.Millisecond)
	n0 := func() int { s, _, _ := sc.snapshot(); return len(s) }
	before := n0()
	tr.put("lib/b/new.mkv", "n")
	deadline := time.Now().Add(5 * time.Second)
	for n0() == before {
		if time.Now().After(deadline) {
			t.Fatal("a recreated library folder is never scanned again")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// And inside it, new changes are seen again.
	time.Sleep(200 * time.Millisecond)
	before = n0()
	tr.put("lib/b/another.mkv", "n")
	deadline = time.Now().Add(5 * time.Second)
	for n0() == before {
		if time.Now().After(deadline) {
			t.Fatal("changes inside a recreated folder are not noticed")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// If the event queue cannot hold a burst the library is rebuilt and
// counted as changed. The kernel setting is lowered when the container
// lets us.
func TestX6InotifyOverflowRebuildsAndReports(t *testing.T) {
	const knob = "/proc/sys/fs/inotify/max_queued_events"
	old, err := os.ReadFile(knob)
	if err != nil {
		t.Skip("no inotify sysctls")
	}
	if err := os.WriteFile(knob, []byte("16"), 0o644); err != nil {
		t.Skipf("cannot lower max_queued_events: %v", err)
	}
	t.Cleanup(func() { _ = os.WriteFile(knob, old, 0o644) })
	tr := newTree(t)
	tr.mkdir("lib/a")
	e := startIno(t, tr, 100000)
	e.changed("burst", func() {
		for i := range 5000 {
			tr.put(fmt.Sprintf("lib/a/n%d/f.mkv", i%300), "x")
		}
	})
	deadline := time.Now().Add(10 * time.Second)
	for {
		if got, want := e.paths(), tr.x6RealDirs("lib"); equalStrings(got, want) {
			return
		} else if time.Now().After(deadline) {
			t.Fatalf("after an overflow the watches are %d, directories %d", len(got), len(want))
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func nopLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// A watched directory moved into a directory created just before the move
// stays watched under its new name.
func TestX6InotifyMoveIntoFreshDirectory(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib/g0/h0/sub")
	e := startIno(t, tr, 1000)
	e.waitPaths(tr.x6RealDirs("lib")...)
	tr.mkdir("lib/g1")
	tr.mv("lib/g0/h0", "lib/g1/moved")
	e.waitPaths(tr.x6RealDirs("lib")...)
}
