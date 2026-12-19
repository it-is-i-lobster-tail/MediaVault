package library_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// LastScanTimes feeds the schedule's "ran within the period" rule: a scan
// that failed or was cancelled did not run, a queued, running or done one
// did, the newest wins, and a library never scanned has no entry.
func TestX6LastScanTimesByState(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	mk := func(name string) library.Library {
		l, err := librarytest.CreateLibrary(ctx, s, name, library.KindMovies, []library.Folder{{Root: "r", Path: name}})
		xMust(t, err)
		return l
	}
	never, failed, cancelled, done, queued, running, mixed := mk("never"), mk("failed"), mk("cancelled"), mk("done"), mk("queued"), mk("running"), mk("mixed")
	startScan := func(l library.Library, end string) scan.Scan {
		sc, err := s.CreateScanWith(ctx, l.ID, scan.TriggerSchedule)
		xMust(t, err)
		switch end {
		case "":
		case "running":
			xMust(t, s.MarkScanRunning(ctx, sc.ID))
		default:
			xMust(t, s.MarkScanFinished(ctx, sc.ID, end, scan.Counters{}, "boom"))
		}
		return sc
	}
	startScan(failed, scan.Failed)
	startScan(cancelled, scan.Cancelled)
	dn := startScan(done, scan.Done)
	qd := startScan(queued, "")
	rn := startScan(running, "running")
	d1 := startScan(mixed, scan.Done)
	startScan(mixed, scan.Failed) // newer, but did not run
	last, err := s.LastScanTimes(ctx)
	xMust(t, err)
	for _, l := range []library.Library{never, failed, cancelled} {
		if _, ok := last[l.ID]; ok {
			t.Errorf("%s has a last scan time; its scans did not run", l.Name)
		}
	}
	for l, sc := range map[string]scan.Scan{done.ID: dn, queued.ID: qd, running.ID: rn, mixed.ID: d1} {
		if got, ok := last[l]; !ok || got != sc.CreatedAt {
			t.Errorf("library %s: last %d (%v), want %d", l, got, ok, sc.CreatedAt)
		}
	}
	// A deleted library leaves no entry.
	if _, err := s.DeleteLibraryForTest(ctx, done.ID); err != nil {
		t.Fatal(err)
	}
	last, err = s.LastScanTimes(ctx)
	xMust(t, err)
	if _, ok := last[done.ID]; ok {
		t.Error("deleted library still has a last scan time")
	}
}

// Two starts of one library racing (the watcher and an admin, or two
// processes) never leave two live scans.
func TestX6OneLiveScanPerLibraryUnderRace(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	l, err := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	xMust(t, err)
	var ok, conflict atomic.Int32
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			trig := []string{scan.TriggerManual, scan.TriggerWatch, scan.TriggerSchedule}[i%3]
			_, err := s.CreateScanWith(ctx, l.ID, trig)
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, library.ErrConflict):
				conflict.Add(1)
			default:
				t.Errorf("unexpected: %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 || conflict.Load() != 15 {
		t.Fatalf("%d scans created, %d conflicts", ok.Load(), conflict.Load())
	}
	if _, err := s.CreateScanWith(ctx, l.ID, "cron"); err == nil {
		t.Fatal("unknown trigger accepted")
	}
}
