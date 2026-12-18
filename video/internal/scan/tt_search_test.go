package scan

import (
	"context"
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// TestScanChangesReachSearch: items a scan adds, renames and removes are
// found, found under their new title and gone from the running search
// index, with no restart.
func TestScanChangesReachSearch(t *testing.T) {
	e := ttNew(t)
	e.put("films/Heat (1995)/Heat (1995).mkv", "heat")
	e.put("films/Alien (1979)/Alien (1979).mkv", "alien")
	lib := e.mkLib("Films", library.KindMovies, "films")
	al := e.user("al")
	find := func(q string) []string {
		t.Helper()
		librarytest.CatchUpSearch(t, e.st)
		res, err := e.st.Search(context.Background(), al, q, "", 20)
		if err != nil {
			t.Fatalf("Search(%q): %v", q, err)
		}
		var titles []string
		for _, it := range res.Items {
			titles = append(titles, it.Title)
		}
		return titles
	}

	e.scan(lib.ID)
	if got := find("heat"); !slices.Equal(got, []string{"Heat"}) {
		t.Errorf("after the first scan heat = %v", got)
	}
	if got := find("alein"); !slices.Equal(got, []string{"Alien"}) {
		t.Errorf("a typo of alien = %v", got)
	}

	// Added.
	e.put("films/Dune (2021)/Dune (2021).mkv", "dune")
	e.scan(lib.ID)
	if got := find("dun"); !slices.Equal(got, []string{"Dune"}) {
		t.Errorf("after adding dune: dun = %v", got)
	}

	// Renamed: the folder and file get a new title.
	e.mv("films/Alien (1979)/Alien (1979).mkv", "films/Aliens (1986)/Aliens (1986).mkv")
	e.rm("films/Alien (1979)")
	e.scan(lib.ID)
	e.scan(lib.ID) // a manual scan deletes what the one before marked missing
	// "alien" still matches "Aliens" as a prefix; the old title must not
	// be there beside it.
	if got := find("alien"); !slices.Equal(got, []string{"Aliens"}) {
		t.Errorf("after the rename: alien = %v", got)
	}

	// Removed.
	e.rm("films/Heat (1995)")
	e.scan(lib.ID)
	e.scan(lib.ID)
	if got := find("heat"); len(got) != 0 {
		t.Errorf("after removing heat: %v", got)
	}
	e.integrity("after the scans")
}
