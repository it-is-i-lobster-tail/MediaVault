package scan

import (
	"context"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"testing"
	"time"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// graceEnv is a movie library of six films under a 24 h missing grace,
// scanned once by an admin, every film watched by a user.
type graceEnv struct {
	*ttEnv
	lib  library.Library
	user access.Set
	ids  map[string]string // film file -> item id
}

var graceFilms = []string{
	"films/Action/Heat (1995)/Heat (1995).mkv",
	"films/Action/Ronin (1998)/Ronin (1998).mkv",
	"films/Drama/Alien (1979)/Alien (1979).mkv",
	"films/Drama/Brazil (1985)/Brazil (1985).mkv",
	"films/Collection/Dune (1984).mkv",
	"films/Collection/Dune (2021).mkv",
}

func newGraceEnv(t *testing.T, grace time.Duration) *graceEnv {
	e := ttNew(t, func(o *ttOpts) { o.grace = grace })
	for _, f := range graceFilms {
		e.put(f, f)
	}
	g := &graceEnv{ttEnv: e, lib: e.mkLib("Films", library.KindMovies, "films"), user: e.user("al"), ids: map[string]string{}}
	g.scan(g.lib.ID)
	for i, f := range graceFilms {
		id := g.itemOfFile(f[len("films/"):])
		if id == "" {
			t.Fatalf("%s not recorded", f)
		}
		g.ids[f] = id
		g.setWatched(g.user, id, int64(1000+i))
	}
	return g
}

// scanAs runs a scan with a trigger (and force) that must end done.
func (g *graceEnv) scanAs(trigger string, force bool) scanfw.Scan {
	g.t.Helper()
	sc, err := g.svc.StartWith(context.Background(), g.lib.ID, scanfw.StartOptions{Trigger: trigger, Force: force})
	if err != nil {
		g.t.Fatalf("start: %v", err)
	}
	sc = g.waitScan(sc.ID)
	if sc.State != scanfw.Done {
		g.t.Fatalf("%s scan state %s: %s", trigger, sc.State, sc.Error)
	}
	return sc
}

func (g *graceEnv) files() int { return g.num(`SELECT count(*) FROM media_files`) }

func (g *graceEnv) missingCount() int {
	return g.num(`SELECT count(*) FROM media_files WHERE missing_since IS NOT NULL`)
}

// wantAllKept fails unless every film still has its item, and the user's
// state on it.
func (g *graceEnv) wantAllKept(what string) {
	g.t.Helper()
	if n := g.files(); n != len(graceFilms) {
		g.t.Fatalf("%s: %d media files, want %d", what, n, len(graceFilms))
	}
	for i, f := range graceFilms {
		if got := g.itemOfFile(f[len("films/"):]); got != g.ids[f] {
			g.t.Errorf("%s: %s belongs to %q, want %q", what, f, got, g.ids[f])
		}
		g.wantWatched(g.user, g.ids[f], int64(1000+i), what)
	}
}

// A folder moved out of the library and back within the grace keeps its
// items' ids and users' progress, however many watch and scheduled scans
// run meanwhile; each of them says why it kept the files.
func TestGraceMovedOutAndBackKeepsItems(t *testing.T) {
	g := newGraceEnv(t, 24*time.Hour)
	g.mv("films/Action", "stash/Action")
	for i := range 6 {
		trigger := []string{scanfw.TriggerWatch, scanfw.TriggerSchedule}[i%2]
		sc := g.scanAs(trigger, false)
		if sc.FilesRemoved != 0 || sc.ItemsRemoved != 0 {
			t.Fatalf("%s scan %d removed files or items within the grace: %+v", trigger, i, sc.Counters)
		}
		if g.missingCount() != 2 {
			t.Fatalf("scan %d: %d files missing, want 2", i, g.missingCount())
		}
		if i > 0 && !ttReportHas(g.entries(sc.ID), scanfw.CodeMissingGrace, "films/Action/Heat (1995)/Heat (1995).mkv") {
			t.Errorf("scan %d: no missing_grace entry:\n%s", i, ttCodes(g.entries(sc.ID)))
		}
		g.clock.Advance(3 * time.Hour) // 18 h in all: still within the grace
	}
	g.mv("stash/Action", "films/Action")
	g.scanAs(scanfw.TriggerWatch, false)
	if g.missingCount() != 0 {
		t.Errorf("%d files still missing after they returned", g.missingCount())
	}
	g.wantAllKept("moved back within the grace")
	g.integrity("after the grace round trip")
}

// Past the grace an unattended scan deletes what is still missing.
func TestGraceWatchScanDeletesAfterTheGrace(t *testing.T) {
	g := newGraceEnv(t, 24*time.Hour)
	g.mv("films/Action", "stash/Action")
	g.scanAs(scanfw.TriggerWatch, false)
	g.clock.Advance(23 * time.Hour)
	if sc := g.scanAs(scanfw.TriggerSchedule, false); sc.FilesRemoved != 0 {
		t.Fatalf("deleted 23 h into a 24 h grace: %+v", sc.Counters)
	}
	g.clock.Advance(2 * time.Hour)
	sc := g.scanAs(scanfw.TriggerWatch, false)
	if sc.FilesRemoved != 2 || g.files() != len(graceFilms)-2 {
		t.Fatalf("after the grace: removed %d, %d files left", sc.FilesRemoved, g.files())
	}
	if ttReportHas(g.entries(sc.ID), scanfw.CodeMissingGrace, "") {
		t.Errorf("missing_grace reported for files that were deleted")
	}
	g.integrity("after the grace")
}

// A manual scan keeps the rule an admin knows: the second scan that cannot
// find a file deletes it, grace or not; a forced scan too. A grace of 0
// makes unattended scans do the same.
func TestGraceManualForcedAndZero(t *testing.T) {
	for _, c := range []struct {
		name    string
		grace   time.Duration
		trigger string
		force   bool
	}{
		{"manual", 24 * time.Hour, scanfw.TriggerManual, false},
		{"forced watch", 24 * time.Hour, scanfw.TriggerWatch, true},
		{"grace 0", 0, scanfw.TriggerWatch, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := newGraceEnv(t, c.grace)
			g.mv("films/Action", "stash/Action")
			if sc := g.scanAs(c.trigger, c.force); sc.FilesRemoved != 0 {
				t.Fatalf("first scan removed %d", sc.FilesRemoved)
			}
			if sc := g.scanAs(c.trigger, c.force); sc.FilesRemoved != 2 {
				t.Fatalf("second scan removed %d, want 2: %+v", sc.FilesRemoved, sc.Counters)
			}
			g.integrity(c.name)
		})
	}
}

// The brakes still come first: an emptied folder is folder_unavailable for
// a watch scan, past the grace or not, and nothing in it changes.
func TestGraceEmptiedFolderUntouchedByWatchScans(t *testing.T) {
	g := newGraceEnv(t, time.Hour)
	g.mv("films", "stash")
	g.mkdirFilms()
	for range 3 {
		sc := g.startWatchAny()
		if !ttReportHas(g.entries(sc.ID), scanfw.CodeFolderUnavailable, "films") {
			t.Fatalf("no folder_unavailable:\n%s", ttCodes(g.entries(sc.ID)))
		}
		if g.missingCount() != 0 {
			t.Fatalf("%d files marked missing in an emptied folder", g.missingCount())
		}
		g.clock.Advance(2 * time.Hour)
	}
	g.rm("films")
	g.mv("stash", "films")
	g.scanAs(scanfw.TriggerWatch, false)
	g.wantAllKept("emptied and refilled")
}

func (g *graceEnv) mkdirFilms() {
	g.t.Helper()
	g.put("films/.keep", "")
	g.rm("films/.keep")
}

// startWatchAny runs a watch scan whatever state it ends in (a folder-level
// problem ends it done with an error message).
func (g *graceEnv) startWatchAny() scanfw.Scan {
	g.t.Helper()
	sc, err := g.svc.StartWith(context.Background(), g.lib.ID, scanfw.StartOptions{Trigger: scanfw.TriggerWatch})
	if err != nil {
		g.t.Fatalf("start: %v", err)
	}
	return g.waitScan(sc.ID)
}
