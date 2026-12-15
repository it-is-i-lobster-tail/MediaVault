//go:build linux

package watch

import (
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// A walk that opened a directory from its parent before the parent moved
// records it where the parent is now, under the parent's watch, so the
// directory follows its parent's later moves. (The walk used to record it
// under the path it was opened at, a path that no longer existed, outside
// the parent's subtree: after the storm test's moves, a moved directory's
// child stayed watched under the old path and its new path went
// unwatched.)
func TestP6R3WalkRecordsUnderTheMovedParent(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib/a/s")
	// A budget of two watches: the library folder and a; s stays unwatched
	// until the walk below.
	e := startIno(t, tr, 2)
	e.waitPaths(".", "a")

	// The walk's view: a and s opened before the move.
	a, err := os.OpenRoot(tr.abs("lib/a"))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	aID, err := dirID(a)
	if err != nil {
		t.Fatal(err)
	}
	s, err := a.OpenRoot("s")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Room for s, and one spare: should the move's events be split across
	// reads, a's watch is dropped and b walked by the walker, which may
	// watch s itself, and the walk below then needs the spare to find s
	// watched (a watch is taken from the budget before the kernel says it
	// exists). The outcome is the same either way.
	e.b.give(2)
	// a moves; the reader moves its watch.
	if err := os.Rename(tr.abs("lib/a"), tr.abs("lib/b")); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for got := e.paths(); !slices.Contains(got, "b") || slices.Contains(got, "a"); got = e.paths() {
		if time.Now().After(deadline) {
			t.Fatalf("watched %q after a moved to b", got)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// The walk records s now.
	e.w.mu.Lock()
	epoch := e.w.epoch
	e.w.mu.Unlock()
	if !e.w.addDir(s, dirRef{0, "a/s"}, aID, 2, epoch) {
		t.Fatal("s not watched")
	}
	e.waitPaths(".", "b", "b/s")
	e.w.mu.Lock()
	sWd, bWd := e.w.byPath[dirRef{0, "b/s"}], e.w.byPath[dirRef{0, "b"}]
	parent := e.w.byWd[sWd].parent
	e.w.mu.Unlock()
	if parent != bWd {
		t.Fatalf("s recorded under watch %d, want b's %d", parent, bWd)
	}

	// And it follows b.
	if err := os.Rename(tr.abs("lib/b"), tr.abs("lib/c")); err != nil {
		t.Fatal(err)
	}
	e.waitPaths(".", "c", "c/s")
	if got := e.b.left.Load(); got != 1 {
		t.Fatalf("budget %d with three watches of four in use", got)
	}
}

// A directory deleted without its IN_DELETE_SELF and IN_IGNORED reaching
// the reader (overlayfs was seen to keep such a watch for ever) is dropped
// when its parent reports it deleted, its watch returned to the budget
// once: the late IN_IGNORED, if it comes, finds nothing.
func TestP6R3DeletedDirDroppedOnItsParentsDelete(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib/g")
	const maxDirs = 100
	var blocking atomic.Bool
	block := make(chan struct{})
	entered := make(chan struct{}, 10)
	events := make(chan struct{}, 100)
	b := &budget{}
	b.left.Store(maxDirs)
	wi, err := startInotify(nopLog(), tr.roots, []library.Folder{{Root: "m", Path: "lib"}}, b, func() {
		if blocking.Load() {
			entered <- struct{}{}
			<-block
		}
		select {
		case events <- struct{}{}:
		default:
		}
	})
	if err != nil {
		t.Fatalf("inotify: %v", err)
	}
	w := wi.(*inoWatch)
	t.Cleanup(w.close)
	// Run first (cleanups run last first): a failure while the reader is
	// held must not leave close waiting for it.
	var unblock sync.Once
	release := func() { unblock.Do(func() { blocking.Store(false); close(block) }) }
	t.Cleanup(release)
	e := &inoEnv{t: t, tr: tr, w: w, b: b, events: events}
	e.waitPaths(".", "g")

	// Hold the reader in its change report, so the kernel's events for the
	// deletion wait in the queue unread.
	w.mu.Lock()
	root := w.byPath[dirRef{0, "."}]
	w.mu.Unlock()
	blocking.Store(true)
	tr.put("lib/x.mkv", "x")
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("the reader reported no change")
	}
	if err := os.Remove(tr.abs("lib/g")); err != nil {
		t.Fatal(err)
	}

	// The parent's IN_DELETE alone drops g's watch, kernel side too.
	if !w.handle(root, syscall.IN_DELETE|syscall.IN_ISDIR, "g") {
		t.Fatal("a deleted directory is not a change")
	}
	if got := e.paths(); !equalStrings(got, []string{"."}) {
		t.Fatalf("watched %q after g was deleted", got)
	}
	balanced := func(when string) {
		t.Helper()
		w.mu.Lock()
		n := len(w.byWd)
		w.mu.Unlock()
		if got := b.left.Load(); n != 1 || got != maxDirs-1 {
			t.Fatalf("%s: %d watches recorded and a budget of %d, want 1 and %d", when, n, got, maxDirs-1)
		}
	}
	balanced("after the parent's IN_DELETE")

	// The queued IN_DELETE_SELF and IN_IGNORED (here the kernel sends them)
	// return nothing a second time.
	release()
	e.changed("a file after the deletion", func() { tr.put("lib/y.mkv", "y") })
	balanced("after the late IN_IGNORED")
}
