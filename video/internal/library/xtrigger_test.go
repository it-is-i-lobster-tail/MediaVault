package library_test

import (
	"context"
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

func TestScanTriggerRecorded(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	lib, err := s.CreateLibrary(ctx, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	xMust(t, err)
	for _, trig := range []string{library.TriggerManual, library.TriggerWatch, library.TriggerSchedule} {
		sc, err := s.CreateScanWith(ctx, lib.ID, trig)
		xMust(t, err)
		if sc.Trigger != trig {
			t.Fatalf("created with %q, reads %q", trig, sc.Trigger)
		}
		xMust(t, s.MarkScanFinished(ctx, sc.ID, library.ScanDone, library.ScanCounters{}, ""))
		page, err := s.ListScans(ctx, lib.ID, library.Page{Limit: 1})
		xMust(t, err)
		if got := page.Scans[0]; got.ID != sc.ID || got.Trigger != trig {
			t.Fatalf("listed %+v, want trigger %q", got, trig)
		}
	}
	sc, err := s.CreateScan(ctx, lib.ID)
	xMust(t, err)
	if sc.Trigger != library.TriggerManual {
		t.Fatalf("CreateScan trigger = %q", sc.Trigger)
	}
	xMust(t, s.MarkScanFinished(ctx, sc.ID, library.ScanDone, library.ScanCounters{}, ""))
	if _, err := s.CreateScanWith(ctx, lib.ID, "cron"); !errors.Is(err, library.ErrInvalid) {
		t.Fatalf("unknown trigger: %v", err)
	}
}

func TestLastScanTimes(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	mk := func(name string) library.Library {
		lib, err := s.CreateLibrary(ctx, name, library.KindMovies, []library.Folder{{Root: name, Path: "."}})
		xMust(t, err)
		return lib
	}
	done, failed, running, never := mk("done"), mk("failed"), mk("running"), mk("never")
	scan := func(lib library.Library, state string) library.Scan {
		sc, err := s.CreateScanWith(ctx, lib.ID, library.TriggerSchedule)
		xMust(t, err)
		if state != "" {
			xMust(t, s.MarkScanFinished(ctx, sc.ID, state, library.ScanCounters{}, ""))
		}
		return sc
	}
	d1 := scan(done, library.ScanDone)
	scan(failed, library.ScanDone)
	f2 := scan(failed, library.ScanFailed)
	scan(failed, library.ScanCancelled)
	r := scan(running, "")

	last, err := s.LastScanTimes(ctx)
	xMust(t, err)
	if last[done.ID] != d1.CreatedAt {
		t.Errorf("done: %d, want %d", last[done.ID], d1.CreatedAt)
	}
	// Failed and cancelled scans do not count as having run.
	if got := last[failed.ID]; got == 0 || got >= f2.CreatedAt {
		t.Errorf("failed: %d, want the done scan's time before %d", got, f2.CreatedAt)
	}
	if last[running.ID] != r.CreatedAt {
		t.Errorf("running: %d, want %d", last[running.ID], r.CreatedAt)
	}
	if _, ok := last[never.ID]; ok {
		t.Errorf("a library never scanned has a time")
	}
}

func TestOnLibrariesChanged(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	n := 0
	s.OnLibrariesChanged(func() { n++ })
	lib, err := s.CreateLibrary(ctx, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "a"}})
	xMust(t, err)
	if n != 1 {
		t.Fatalf("after create: %d calls", n)
	}
	_, _, err = s.UpdateLibrary(ctx, lib.ID, "L", []library.Folder{{Root: "r", Path: "b"}})
	xMust(t, err)
	if n != 2 {
		t.Fatalf("after update: %d calls", n)
	}
	// A refused change is no change.
	if _, err := s.CreateLibrary(ctx, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "c"}}); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if n != 2 {
		t.Fatalf("after a refused create: %d calls", n)
	}
	_, err = s.DeleteLibrary(ctx, lib.ID)
	xMust(t, err)
	if n != 3 {
		t.Fatalf("after delete: %d calls", n)
	}
	if _, err := s.DeleteLibrary(ctx, lib.ID); !errors.Is(err, library.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
	if n != 3 {
		t.Fatalf("after a delete of nothing: %d calls", n)
	}
}
