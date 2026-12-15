//go:build linux

package watch

import (
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// R9: a tree moved in from outside the library (an IN_MOVED_TO without its
// IN_MOVED_FROM) is walked by the walker, not by the reader: the reader
// reports the change while the tree is still unwatched, and the walker
// watches all of it afterwards and reports a change again, so what
// happened in the tree before its watches existed is not lost.
func TestP6MovedInTreeWalkedOffTheReader(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib")
	tr.put("lib/a.mkv", "a")
	outside := filepath.Join(tr.root, "outside")
	var want []string
	for i := range 40 {
		p := fmt.Sprintf("big/d%02d/e", i)
		if err := os.MkdirAll(filepath.Join(outside, filepath.FromSlash(p)), 0o755); err != nil {
			t.Fatal(err)
		}
		want = append(want, fmt.Sprintf("big/d%02d", i), p)
	}
	want = append(want, ".", "big")

	var blocking atomic.Bool
	var calls atomic.Int32
	gate := make(chan struct{})
	entered := make(chan struct{}, 100)
	events := make(chan struct{}, 10000)
	b := &budget{}
	b.left.Store(10000)
	wi, err := startInotify(slog.New(slog.DiscardHandler), tr.roots, []library.Folder{{Root: "m", Path: "lib"}}, b, func() {
		calls.Add(1)
		if blocking.Load() {
			entered <- struct{}{}
			select {
			case <-gate:
			case <-time.After(10 * time.Second):
			}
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
	e := &inoEnv{t: t, tr: tr, w: w, b: b, events: events}
	e.waitPaths(".")

	// Hold the walker: it watches "." (already watched) and then blocks
	// in its change report.
	blocking.Store(true)
	w.mu.Lock()
	epoch := w.epoch
	w.mu.Unlock()
	w.queueWalk(dirRef{0, "."}, epoch)
	waitEntered := func(what string) {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no change report", what)
		}
	}
	waitEntered("the walker")

	// Move the tree in. The reader handles the event and reports the
	// change without walking: the tree is not watched yet, its walk queued.
	if err := os.Rename(filepath.Join(outside, "big"), tr.abs("lib/big")); err != nil {
		t.Fatal(err)
	}
	waitEntered("the reader")
	if got := e.paths(); !equalStrings(got, []string{"."}) {
		t.Fatalf("the reader walked the moved-in tree itself: watched %q", got)
	}
	w.mu.Lock()
	queued := len(w.walks)
	w.mu.Unlock()
	if queued != 1 {
		t.Fatalf("%d walks queued, want the moved-in tree's", queued)
	}
	// A change inside the tree before it is watched.
	tr.put("lib/big/d07/e/new.mkv", "n")

	// Let both go: the walker watches the whole tree, then reports a
	// change again (a third report after the two held ones).
	if n := calls.Load(); n != 2 {
		t.Fatalf("%d change reports before the walk, want the two held ones", n)
	}
	blocking.Store(false)
	close(gate)
	e.waitPaths(want...)
	deadline := time.Now().Add(5 * time.Second)
	for calls.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatal("no change reported once the moved-in tree was watched")
		}
		time.Sleep(10 * time.Millisecond)
	}
	e.changed("file deep in the moved-in tree", func() { tr.put("lib/big/d39/e/later.mkv", "l") })
	if strings.Join(e.paths(), ",") == "" {
		t.Fatal("nothing watched")
	}
}
