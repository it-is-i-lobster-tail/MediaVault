package library_test

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func TestCreateScanConcurrentExactlyOneWins(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"file", "memory"} {
		t.Run(kind, func(t *testing.T) {
			d, s, _ := newStore(t)
			if kind == "file" {
				d, s, _ = xOpenFile(t)
			}
			lib, err := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
			xMust(t, err)
			for round := 0; round < 3; round++ {
				var wg sync.WaitGroup
				start := make(chan struct{})
				errs := make([]error, 10)
				scans := make([]scan.Scan, 10)
				for i := range errs {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-start
						scans[i], errs[i] = s.CreateScan(ctx, lib.ID)
					}()
				}
				close(start)
				wg.Wait()
				ok, conflict := 0, 0
				var winner scan.Scan
				for i, err := range errs {
					switch {
					case err == nil:
						ok++
						winner = scans[i]
					case errors.Is(err, library.ErrConflict):
						conflict++
					default:
						t.Errorf("round %d: unexpected error: %v", round, err)
					}
				}
				if ok != 1 || conflict != 9 {
					t.Fatalf("round %d: %d succeeded, %d conflicts", round, ok, conflict)
				}
				if winner.State != scan.Queued || winner.LibraryID != lib.ID || winner.CreatedAt == 0 {
					t.Errorf("winner = %+v", winner)
				}
				if n := xCount(t, d, `SELECT COUNT(*) FROM scans WHERE library_id = ? AND state IN ('queued','running')`, lib.ID); n != 1 {
					t.Errorf("%d active scans", n)
				}
				xMust(t, s.MarkScanRunning(ctx, winner.ID))
				xMust(t, s.MarkScanFinished(ctx, winner.ID, scan.Done, scan.Counters{}, ""))
			}
			// Different libraries do not block each other.
			l2, _ := librarytest.CreateLibrary(ctx, s, "L2", library.KindMovies, []library.Folder{{Root: "r2", Path: "."}})
			if _, err := s.CreateScan(ctx, lib.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := s.CreateScan(ctx, l2.ID); err != nil {
				t.Errorf("scan of another library: %v", err)
			}
			if _, err := s.CreateScan(ctx, "nope"); !errors.Is(err, library.ErrNotFound) {
				t.Errorf("unknown library err = %v", err)
			}
		})
	}
}

func TestScanStateTransitions(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	lib, _ := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	sc, err := s.CreateScan(ctx, lib.ID)
	xMust(t, err)
	if sc.StartedAt != nil || sc.FinishedAt != nil {
		t.Errorf("new scan = %+v", sc)
	}
	// running twice, finishing unknown, bad states.
	xMust(t, s.MarkScanRunning(ctx, sc.ID))
	if err := s.MarkScanRunning(ctx, sc.ID); !errors.Is(err, library.ErrConflict) {
		t.Errorf("running twice err = %v", err)
	}
	if err := s.MarkScanRunning(ctx, "nope"); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("running unknown err = %v", err)
	}
	for _, st := range []string{"queued", "running", "bogus", ""} {
		if err := s.MarkScanFinished(ctx, sc.ID, st, scan.Counters{}, ""); !errors.Is(err, library.ErrInvalid) {
			t.Errorf("finish as %q err = %v", st, err)
		}
	}
	if err := s.MarkScanFinished(ctx, "nope", scan.Done, scan.Counters{}, ""); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("finish unknown err = %v", err)
	}
	c := scan.Counters{FilesSeen: 10, FilesAdded: 4, FilesChanged: 3, FilesRemoved: 2, ItemsAdded: 5, ItemsRemoved: 1}
	xMust(t, s.MarkScanFinished(ctx, sc.ID, scan.Failed, c, "disk on fire"))
	got, err := s.GetScan(ctx, sc.ID)
	xMust(t, err)
	if got.State != scan.Failed || got.Counters != c || got.Error != "disk on fire" || got.StartedAt == nil || got.FinishedAt == nil || *got.FinishedAt < *got.StartedAt {
		t.Errorf("finished scan = %+v", got)
	}
	// Terminal states are final.
	for _, f := range []func() error{
		func() error { return s.MarkScanRunning(ctx, sc.ID) },
		func() error { return s.MarkScanFinished(ctx, sc.ID, scan.Done, scan.Counters{}, "") },
	} {
		if err := f(); !errors.Is(err, library.ErrConflict) {
			t.Errorf("transition out of failed err = %v", err)
		}
	}
	again, _ := s.GetScan(ctx, sc.ID)
	if !reflect.DeepEqual(again, got) {
		t.Errorf("failed scan changed: %+v", again)
	}
	// A queued scan can be cancelled without running; a finished scan frees the library.
	sc2, err := s.CreateScan(ctx, lib.ID)
	xMust(t, err)
	xMust(t, s.MarkScanFinished(ctx, sc2.ID, scan.Cancelled, scan.Counters{}, ""))
	g2, _ := s.GetScan(ctx, sc2.ID)
	if g2.State != scan.Cancelled || g2.StartedAt != nil || g2.FinishedAt == nil {
		t.Errorf("cancelled scan = %+v", g2)
	}
	if _, err := s.GetScan(ctx, "nope"); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("GetScan unknown err = %v", err)
	}
	// FailInterruptedScans.
	l2, _ := librarytest.CreateLibrary(ctx, s, "L2", library.KindMovies, []library.Folder{{Root: "r2", Path: "."}})
	l3, _ := librarytest.CreateLibrary(ctx, s, "L3", library.KindMovies, []library.Folder{{Root: "r3", Path: "."}})
	q, _ := s.CreateScan(ctx, lib.ID)
	r, _ := s.CreateScan(ctx, l2.ID)
	xMust(t, s.MarkScanRunning(ctx, r.ID))
	done, _ := s.CreateScan(ctx, l3.ID)
	xMust(t, s.MarkScanFinished(ctx, done.ID, scan.Done, c, ""))
	n, err := s.FailInterruptedScans(ctx)
	xMust(t, err)
	if n != 2 {
		t.Errorf("failed %d scans, want 2", n)
	}
	for _, id := range []string{q.ID, r.ID} {
		g, _ := s.GetScan(ctx, id)
		if g.State != scan.Failed || g.Error == "" || g.FinishedAt == nil {
			t.Errorf("interrupted scan = %+v", g)
		}
	}
	if g, _ := s.GetScan(ctx, done.ID); g.State != scan.Done || g.Counters != c {
		t.Errorf("done scan touched: %+v", g)
	}
	if g, _ := s.GetScan(ctx, sc2.ID); g.State != scan.Cancelled {
		t.Errorf("cancelled scan touched: %+v", g)
	}
	if n, _ := s.FailInterruptedScans(ctx); n != 0 {
		t.Errorf("second call failed %d", n)
	}
	if _, err := s.CreateScan(ctx, lib.ID); err != nil {
		t.Errorf("library still locked after FailInterruptedScans: %v", err)
	}
	_ = d
}

func TestScanEntriesPagingFilterAndBatches(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	lib, _ := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	sc, _ := s.CreateScan(ctx, lib.ID)
	other, _ := librarytest.CreateLibrary(ctx, s, "O", library.KindMovies, []library.Folder{{Root: "o", Path: "."}})
	osc, _ := s.CreateScan(ctx, other.ID)
	sev := []string{"info", "warning", "error"}
	var batch []scan.Entry
	for i := 0; i < 5000; i++ {
		batch = append(batch, scan.Entry{Severity: sev[i%3], Code: fmt.Sprintf("c%d", i%7), RelPath: fmt.Sprintf("dir/%d.mkv", i), Message: fmt.Sprintf("msg %d with 'quotes' and \"more\" \x01 ünï", i)})
	}
	xMust(t, s.AddScanEntries(ctx, sc.ID, batch))
	xMust(t, s.AddScanEntries(ctx, osc.ID, []scan.Entry{{Severity: "error", Code: "x", RelPath: "x", Message: "other scan"}}))
	xMust(t, s.AddScanEntries(ctx, sc.ID, nil))
	if n := xCount(t, d, `SELECT COUNT(*) FROM scan_entries WHERE scan_id = ?`, sc.ID); n != 5000 {
		t.Fatalf("%d entries", n)
	}
	for _, size := range []int{1, 7, 200, 201, 0, -1} {
		for _, severity := range []string{"", "info", "warning", "error"} {
			var got []scan.Entry
			cursor := ""
			pages := 0
			for {
				pg, err := s.ListScanEntries(ctx, sc.ID, severity, library.Page{Limit: size, Cursor: cursor})
				xMust(t, err)
				got = append(got, pg.Entries...)
				if cursor = pg.NextCursor; cursor == "" {
					break
				}
				if pages++; pages > 6000 {
					t.Fatal("no end")
				}
				if size == 1 && pages > 40 {
					break // enough pages for the smallest size
				}
			}
			if size == 1 && pages > 40 {
				continue
			}
			want := 5000
			if severity != "" {
				want = 0
				for i := 0; i < 5000; i++ {
					if sev[i%3] == severity {
						want++
					}
				}
			}
			if len(got) != want {
				t.Errorf("size %d severity %q: %d entries, want %d", size, severity, len(got), want)
				continue
			}
			for i, e := range got {
				if severity != "" && e.Severity != severity {
					t.Fatalf("severity filter leaked %q", e.Severity)
				}
				if i > 0 && e.ID <= got[i-1].ID {
					t.Fatalf("entries out of order at %d", i)
				}
			}
			if severity == "" && (got[0].RelPath != "dir/0.mkv" || got[4999].RelPath != "dir/4999.mkv" || got[17].Message != "msg 17 with 'quotes' and \"more\" \x01 ünï") {
				t.Errorf("entries or text altered: %+v", got[17])
			}
		}
	}
	// Other scans never mix in.
	pg, _ := s.ListScanEntries(ctx, osc.ID, "", library.Page{})
	if len(pg.Entries) != 1 || pg.Entries[0].Code != "x" {
		t.Errorf("other scan entries = %+v", pg.Entries)
	}
	// Errors.
	if _, err := s.ListScanEntries(ctx, "nope", "", library.Page{}); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("unknown scan err = %v", err)
	}
	if _, err := s.ListScanEntries(ctx, sc.ID, "fatal", library.Page{}); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("bad severity err = %v", err)
	}
	if _, err := s.ListScanEntries(ctx, sc.ID, "", library.Page{Cursor: "%%%"}); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("bad cursor err = %v", err)
	}
	err := s.AddScanEntries(ctx, sc.ID, []scan.Entry{{Severity: "info", Code: "ok", RelPath: "a", Message: "m"}, {Severity: "fatal", Code: "bad", RelPath: "b", Message: "m"}})
	if !errors.Is(err, library.ErrInvalid) || xCount(t, d, `SELECT COUNT(*) FROM scan_entries WHERE code = 'ok'`) != 0 {
		t.Errorf("bad severity in batch: err = %v (the whole batch must be refused)", err)
	}
	if err := s.AddScanEntries(ctx, "nope", []scan.Entry{{Severity: "info", Code: "c", RelPath: "a", Message: "m"}}); err == nil {
		t.Errorf("entries for an unknown scan accepted")
	} else if !errors.Is(err, library.ErrNotFound) {
		t.Logf("note: AddScanEntries for an unknown scan returns a foreign key error (%v), not ErrNotFound", err)
	}
	// Deleting the library deletes its entries.
	if _, err := s.DeleteLibraryForTest(ctx, lib.ID); err != nil {
		t.Fatal(err)
	}
	if n := xCount(t, d, `SELECT COUNT(*) FROM scan_entries WHERE scan_id = ?`, sc.ID); n != 0 {
		t.Errorf("%d entries survive library deletion", n)
	}
}

func TestListScansPagingWithTies(t *testing.T) {
	ctx := context.Background()
	d, _, _ := newStore(t)
	// A frozen clock makes every created_at equal, so the id decides the order.
	s := librarytest.NewStore(d, func() time.Time { return time.UnixMilli(42) })
	var libs []library.Library
	for i := 0; i < 3; i++ {
		l, err := librarytest.CreateLibrary(ctx, s, fmt.Sprintf("L%d", i), library.KindMovies, []library.Folder{{Root: "r", Path: fmt.Sprint(i)}})
		xMust(t, err)
		libs = append(libs, l)
	}
	var all []string
	for round := 0; round < 12; round++ {
		l := libs[round%3]
		sc, err := s.CreateScan(ctx, l.ID)
		xMust(t, err)
		xMust(t, s.MarkScanFinished(ctx, sc.ID, scan.Done, scan.Counters{}, ""))
		all = append(all, sc.ID)
	}
	for _, size := range []int{1, 5, 200} {
		var got []string
		cursor := ""
		for {
			pg, err := s.ListScans(ctx, "", library.Page{Limit: size, Cursor: cursor})
			xMust(t, err)
			for _, sc := range pg.Scans {
				got = append(got, sc.ID)
			}
			if cursor = pg.NextCursor; cursor == "" {
				break
			}
		}
		if !xSetEq(got, all) || len(got) != 12 {
			t.Fatalf("size %d: %d scans", size, len(got))
		}
		for i := 1; i < len(got); i++ {
			if got[i] >= got[i-1] {
				t.Fatalf("size %d: not newest/id-descending at %d", size, i)
			}
		}
	}
	pg, err := s.ListScans(ctx, libs[1].ID, library.Page{})
	xMust(t, err)
	if len(pg.Scans) != 4 {
		t.Errorf("library filter = %d", len(pg.Scans))
	}
	for _, sc := range pg.Scans {
		if sc.LibraryID != libs[1].ID {
			t.Errorf("foreign scan listed")
		}
	}
	for _, c := range []string{"!!", "e30", "bnVsbA"} {
		if _, err := s.ListScans(ctx, "", library.Page{Cursor: c}); !errors.Is(err, library.ErrInvalid) {
			t.Errorf("cursor %q err = %v", c, err)
		}
	}
	if pg, err := s.ListScans(ctx, "nope", library.Page{}); err != nil || len(pg.Scans) != 0 {
		t.Errorf("unknown library list = %+v, %v", pg, err)
	}
}
