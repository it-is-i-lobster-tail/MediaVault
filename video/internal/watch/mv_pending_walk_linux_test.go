//go:build linux

package watch

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// A directory created in a watched directory is walked by the walker,
// later than its IN_CREATE; when its parent moves within the library in
// between, the walk must happen at the new path. Many at once so some
// walks are still queued when their parent's move is handled.
func TestInotifyWalkQueuedBeforeParentMoveFollowsIt(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("lib")
	const n = 200
	for i := range n {
		tr.mkdir(fmt.Sprintf("lib/a%d", i))
	}
	e := startIno(t, tr, 100000)
	for i := range n {
		_ = os.Mkdir(tr.abs(fmt.Sprintf("lib/a%d/sub", i)), 0o755)
		_ = os.Rename(tr.abs(fmt.Sprintf("lib/a%d", i)), tr.abs(fmt.Sprintf("lib/b%d", i)))
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		want := tr.x6RealDirs("lib")
		got := e.paths()
		if equalStrings(got, want) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("unwatched: %v\nwatched-only: %v", x6Diff(want, got), x6Diff(got, want))
		}
		time.Sleep(50 * time.Millisecond)
	}
}
