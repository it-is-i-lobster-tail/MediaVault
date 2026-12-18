package scan

import (
	"maps"
	"strings"
	"testing"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
)

// TestNativeLibraryScanChangesNothing: a library row whose source_mode is
// native fails the scan before anything is written, even with files gone
// and a forced scan: no item, file or artwork row changes.
func TestNativeLibraryScanChangesNothing(t *testing.T) {
	e := ttNew(t)
	e.put("Heat (1995).mkv", "v")
	e.put("Alien (1979).mkv", "v")
	lib := e.mkLib("films", "movies", ".")
	e.scan(lib.ID)
	before := e.snapshot()

	if _, err := e.d.Exec(`UPDATE libraries SET source_mode='native' WHERE id=?`, lib.ID); err != nil {
		t.Fatal(err)
	}
	before["libraries"] = e.snapshot()["libraries"]
	e.rm("Heat (1995).mkv")
	for range 2 {
		sc := e.startWait(lib.ID)
		if sc.State != scanfw.Failed || !strings.Contains(sc.Error, "native") {
			t.Fatalf("native scan %s %q, want failed", sc.State, sc.Error)
		}
	}
	after := e.snapshot()
	if !maps.Equal(before, after) {
		for k := range before {
			if before[k] != after[k] {
				t.Errorf("table %s changed by a failed native scan", k)
			}
		}
	}
}
