package watch

import (
	"context"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// fakeLibs is an in-memory Libraries.
type fakeLibs struct {
	mu    sync.Mutex
	libs  []library.Library
	last  map[string]int64
	hooks []func()
	// baselined gets a library id each time its watch has taken its first
	// listing (it then reads the last scan times).
	baselined chan string
}

func newFakeLibs(libs ...library.Library) *fakeLibs {
	return &fakeLibs{libs: libs, last: map[string]int64{}, baselined: make(chan string, 100)}
}

func (f *fakeLibs) ListLibraries(_ context.Context, a access.Set) ([]library.Library, error) {
	if !a.Unrestricted() {
		panic("the watcher must list every library")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.libs), nil
}

func (f *fakeLibs) LastScanTimes(context.Context) (map[string]int64, error) {
	f.mu.Lock()
	out := map[string]int64{}
	for k, v := range f.last {
		out[k] = v
	}
	f.mu.Unlock()
	return out, nil
}

func (f *fakeLibs) OnLibrariesChanged(fn func()) {
	f.mu.Lock()
	f.hooks = append(f.hooks, fn)
	f.mu.Unlock()
}

func (f *fakeLibs) setLast(lib string, ms int64) {
	f.mu.Lock()
	f.last[lib] = ms
	f.mu.Unlock()
}

// set replaces the libraries and fires the hooks, as the store does.
func (f *fakeLibs) set(libs ...library.Library) {
	f.mu.Lock()
	f.libs = libs
	hooks := slices.Clone(f.hooks)
	f.mu.Unlock()
	for _, h := range hooks {
		h()
	}
}

// fakeScans is a Scanner whose scans run until released.
type fakeScans struct {
	mu        sync.Mutex
	libs      *fakeLibs
	clock     Clock
	n         int
	busy      map[string]string        // library -> running scan
	release   map[string]chan struct{} // scan -> closed when it ends
	conflicts map[string]int           // library -> refusals still to give
	starts    chan scan.Scan
}

func newFakeScans(libs *fakeLibs, clock Clock) *fakeScans {
	return &fakeScans{libs: libs, clock: clock, busy: map[string]string{}, release: map[string]chan struct{}{},
		conflicts: map[string]int{}, starts: make(chan scan.Scan, 100)}
}

func (f *fakeScans) StartWith(_ context.Context, lib string, opts scan.StartOptions) (scan.Scan, error) {
	if opts.Force {
		panic("the watcher forced a scan")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.conflicts[lib] > 0 {
		f.conflicts[lib]--
		return scan.Scan{}, library.ErrConflict
	}
	if _, ok := f.busy[lib]; ok {
		return scan.Scan{}, library.ErrConflict
	}
	f.n++
	sc := scan.Scan{ID: fmt.Sprintf("scan-%d", f.n), LibraryID: lib, Trigger: opts.Trigger, CreatedAt: f.clock.Now().UnixMilli()}
	f.busy[lib] = sc.ID
	f.release[sc.ID] = make(chan struct{})
	f.libs.setLast(lib, sc.CreatedAt)
	f.starts <- sc
	return sc, nil
}

func (f *fakeScans) Wait(ctx context.Context, id string) error {
	f.mu.Lock()
	ch := f.release[id]
	f.mu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (f *fakeScans) finish(sc scan.Scan) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.busy, sc.LibraryID)
	if ch := f.release[sc.ID]; ch != nil {
		close(ch)
		delete(f.release, sc.ID)
	}
}

func (f *fakeScans) next(t *testing.T, within time.Duration) scan.Scan {
	t.Helper()
	select {
	case sc := <-f.starts:
		return sc
	case <-time.After(within):
		t.Fatalf("no scan started within %v", within)
		return scan.Scan{}
	}
}

func (f *fakeScans) none(t *testing.T, during time.Duration, what string) {
	t.Helper()
	select {
	case sc := <-f.starts:
		t.Fatalf("%s: a scan started: %+v", what, sc)
	case <-time.After(during):
	}
}

func lib(id, path string) library.Library {
	return library.Library{ID: id, Name: id, Kind: library.KindMovies, Folders: []library.Folder{{ID: id + "-f", Root: "m", Path: path}}}
}

type svcEnv struct {
	t      *testing.T
	tr     *tree
	libs   *fakeLibs
	scans  *fakeScans
	svc    *Service
	cancel context.CancelFunc
	done   chan struct{}
}

func startSvc(t *testing.T, tr *tree, libs *fakeLibs, o Options, clock Clock) *svcEnv {
	t.Helper()
	if clock == nil {
		clock = realClock{}
	}
	e := &svcEnv{t: t, tr: tr, libs: libs, scans: newFakeScans(libs, clock), done: make(chan struct{})}
	hook := func(id string) { libs.baselined <- id }
	testBaselined.Store(&hook)
	t.Cleanup(func() { testBaselined.Store(nil) })
	svc, err := New(Deps{Libraries: libs, Scans: e.scans, Roots: tr.roots, Options: o, Logger: slog.New(slog.DiscardHandler), Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	e.svc = svc
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel = cancel
	go func() {
		defer close(e.done)
		if err := svc.Run(ctx); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(e.stop)
	return e
}

func (e *svcEnv) stop() {
	e.cancel()
	select {
	case <-e.done:
	case <-time.After(10 * time.Second):
		e.t.Fatal("Run did not return after its context ended")
	}
}

func (e *svcEnv) waitBaselined(ids ...string) {
	e.t.Helper()
	want := map[string]bool{}
	for _, id := range ids {
		want[id] = true
	}
	deadline := time.After(10 * time.Second)
	for len(want) > 0 {
		select {
		case id := <-e.libs.baselined:
			delete(want, id)
		case <-deadline:
			e.t.Fatalf("watches of %v never started", want)
		}
	}
}

// pollOpts polls fast with a short quiet period.
func pollOpts() Options {
	return Options{Mode: config.WatchPoll, PollInterval: 20 * time.Millisecond, Quiet: 150 * time.Millisecond, Retry: 50 * time.Millisecond}
}

func TestServiceNewFileStartsWatchScan(t *testing.T) {
	tr := newTree(t)
	tr.put("films/Old (1999).mkv", "x")
	libs := newFakeLibs(lib("L1", "films"))
	// Scanned after everything in the tree was written: no start-up scan.
	libs.setLast("L1", time.Now().Add(time.Hour).UnixMilli())
	o := pollOpts()
	e := startSvc(t, tr, libs, o, nil)
	e.waitBaselined("L1")
	e.scans.none(t, 300*time.Millisecond, "nothing changed")

	changedAt := time.Now()
	tr.put("films/New (2020).mkv", "new")
	sc := e.scans.next(t, 5*time.Second)
	if sc.LibraryID != "L1" || sc.Trigger != scan.TriggerWatch {
		t.Fatalf("scan = %+v", sc)
	}
	if d := time.Since(changedAt); d < o.Quiet {
		t.Fatalf("scan started %v after the change, before the quiet period %v", d, o.Quiet)
	}

	// Changes while the scan runs wait for it: the pending flag.
	tr.put("films/Another (2021).mkv", "a")
	e.scans.none(t, 400*time.Millisecond, "a scan of the library is running")
	e.scans.finish(sc)
	sc2 := e.scans.next(t, 5*time.Second)
	if sc2.Trigger != scan.TriggerWatch {
		t.Fatalf("pending scan = %+v", sc2)
	}
	e.scans.finish(sc2)
	e.scans.none(t, 400*time.Millisecond, "no change since the last scan")
}

func TestServiceKeepsQuietWhileChangesContinue(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("films")
	libs := newFakeLibs(lib("L1", "films"))
	libs.setLast("L1", time.Now().Add(time.Hour).UnixMilli())
	o := pollOpts()
	o.Quiet = 300 * time.Millisecond
	e := startSvc(t, tr, libs, o, nil)
	e.waitBaselined("L1")
	// A file growing like a copy in progress: no scan until it stops.
	start := time.Now()
	for i := range 12 {
		tr.put("films/Big (2020).mkv", string(make([]byte, 100*(i+1))))
		time.Sleep(60 * time.Millisecond)
	}
	stopped := time.Now()
	sc := e.scans.next(t, 5*time.Second)
	if since := time.Since(stopped); since < o.Quiet-100*time.Millisecond {
		t.Fatalf("scan started %v after the copy stopped (%v after it began); quiet is %v", since, time.Since(start), o.Quiet)
	}
	e.scans.finish(sc)
}

func TestServiceRetriesWhenAnotherScanRuns(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("films")
	libs := newFakeLibs(lib("L1", "films"))
	libs.setLast("L1", time.Now().Add(time.Hour).UnixMilli())
	e := startSvc(t, tr, libs, pollOpts(), nil)
	e.waitBaselined("L1")
	e.scans.mu.Lock()
	e.scans.conflicts["L1"] = 2 // an admin's scan is running
	e.scans.mu.Unlock()
	tr.put("films/New (2020).mkv", "n")
	sc := e.scans.next(t, 5*time.Second)
	if sc.Trigger != scan.TriggerWatch {
		t.Fatalf("scan = %+v", sc)
	}
	e.scans.mu.Lock()
	left := e.scans.conflicts["L1"]
	e.scans.mu.Unlock()
	if left != 0 {
		t.Fatalf("started with %d refusals left", left)
	}
	e.scans.finish(sc)
}

func TestServiceFollowsLibraryChanges(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("films")
	tr.mkdir("tv")
	tr.mkdir("other")
	future := time.Now().Add(time.Hour).UnixMilli()
	libs := newFakeLibs(lib("L1", "films"))
	libs.setLast("L1", future)
	libs.setLast("L2", future)
	e := startSvc(t, tr, libs, pollOpts(), nil)
	e.waitBaselined("L1")

	// A library created while the server runs is watched.
	libs.set(lib("L1", "films"), lib("L2", "tv"))
	e.waitBaselined("L2")
	tr.put("tv/Show/Show S01E01.mkv", "e")
	sc := e.scans.next(t, 5*time.Second)
	if sc.LibraryID != "L2" || sc.Trigger != scan.TriggerWatch {
		t.Fatalf("scan = %+v", sc)
	}
	e.scans.finish(sc)

	// A library whose folders changed watches the new ones only.
	libs.set(lib("L1", "other"), lib("L2", "tv"))
	e.waitBaselined("L1")
	tr.put("films/Gone (2000).mkv", "g")
	e.scans.none(t, 500*time.Millisecond, "a folder no longer in the library changed")
	tr.put("other/Here (2001).mkv", "h")
	sc = e.scans.next(t, 5*time.Second)
	if sc.LibraryID != "L1" {
		t.Fatalf("scan = %+v", sc)
	}
	e.scans.finish(sc)

	// A deleted library is no longer watched.
	libs.set(lib("L1", "other"))
	time.Sleep(100 * time.Millisecond)
	tr.put("tv/Show/Show S01E02.mkv", "e")
	e.scans.none(t, 500*time.Millisecond, "a deleted library's folder changed")
}

func TestServiceChangedWhileDown(t *testing.T) {
	tr := newTree(t)
	tr.put("films/A (2001).mkv", "a")
	tr.put("tv/S/S S01E01.mkv", "e")
	tr.put("yt/c/v.mkv", "v")
	libs := newFakeLibs(lib("old", "films"), lib("fresh", "tv"), lib("never", "yt"))
	libs.setLast("old", time.Now().Add(-time.Hour).UnixMilli())  // before the files were written
	libs.setLast("fresh", time.Now().Add(time.Hour).UnixMilli()) // after
	e := startSvc(t, tr, libs, pollOpts(), nil)
	sc := e.scans.next(t, 5*time.Second)
	if sc.LibraryID != "old" || sc.Trigger != scan.TriggerWatch {
		t.Fatalf("scan = %+v", sc)
	}
	e.scans.finish(sc)
	e.scans.none(t, 500*time.Millisecond, "libraries unchanged since their scan, or never scanned")
}

// TestStartupCountsChangeAtScanStart: a library whose newest time is the
// last scan's start, or a millisecond before it (coarse file times lag the
// clock the start was read from), is changed since that scan; one a second
// before it is not. watchLib runs alone, so nothing takes the change before
// it is read, and its first poll timer says the start-up check is done.
func TestStartupCountsChangeAtScanStart(t *testing.T) {
	const scanStart = int64(1_800_000_000_000)
	for _, c := range []struct {
		name    string
		mtime   int64
		changed bool
	}{
		{"at the scan's start", scanStart, true},
		{"a millisecond before", scanStart - 1, true},
		{"a second before", scanStart - 1000, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			tr := newTree(t)
			tr.mkdir("films")
			at := time.UnixMilli(c.mtime)
			if err := os.Chtimes(tr.abs("films"), at, at); err != nil {
				t.Fatal(err)
			}
			libs := newFakeLibs(lib("L1", "films"))
			libs.setLast("L1", scanStart)
			clock := newFakeClock(time.UnixMilli(scanStart).Add(time.Minute))
			svc, err := New(Deps{Libraries: libs, Scans: newFakeScans(libs, clock), Roots: tr.roots,
				Options: Options{Mode: config.WatchPoll}, Logger: slog.New(slog.DiscardHandler), Clock: clock})
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() { defer close(done); svc.watchLib(ctx, libs.libs[0]) }()
			clock.waitCreated(t, 0, "the watch never armed its poll timer")
			svc.chMu.Lock()
			_, got := svc.changes["L1"]
			svc.chMu.Unlock()
			cancel()
			<-done
			if got != c.changed {
				t.Errorf("newest %d ms against a scan started at %d: changed = %v, want %v", c.mtime, scanStart, got, c.changed)
			}
		})
	}
}

func TestServiceOffStillSchedules(t *testing.T) {
	clock := newFakeClock(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	tr := newTree(t)
	tr.mkdir("films")
	libs := newFakeLibs(lib("L1", "films"))
	const period = time.Hour
	e := startSvc(t, tr, libs, Options{Mode: config.WatchOff, ScanInterval: period}, clock)

	slot := nextSlot("L1", period, clock.Now())
	clock.advanceTo(t, slot)
	sc := e.scans.next(t, 5*time.Second)
	if sc.LibraryID != "L1" || sc.Trigger != scan.TriggerSchedule {
		t.Fatalf("scan = %+v", sc)
	}
	clock.afterRearm(t, func() { e.scans.finish(sc) })
	// The next slot runs again: the schedule's own scan a moment after the
	// last slot does not count against it.
	clock.advanceTo(t, slot.Add(period))
	sc = e.scans.next(t, 5*time.Second)
	clock.afterRearm(t, func() { e.scans.finish(sc) })
	// A scan within the period (an admin's, 10 minutes before the slot)
	// skips it.
	libs.setLast("L1", slot.Add(2*period-10*time.Minute).UnixMilli())
	clock.advanceTo(t, slot.Add(2*period))
	e.scans.none(t, 300*time.Millisecond, "a scan ran within the period")
	// A running scan skips the slot and is not disturbed.
	clock.advanceTo(t, slot.Add(3*period))
	sc = e.scans.next(t, 5*time.Second)
	clock.advanceTo(t, slot.Add(4*period))
	e.scans.none(t, 300*time.Millisecond, "a scan of the library is running")
	clock.afterRearm(t, func() { e.scans.finish(sc) })
}

func TestServiceScheduleSurvivesRestart(t *testing.T) {
	const period = time.Hour
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tr := newTree(t)
	tr.mkdir("films")
	libs := newFakeLibs(lib("L1", "films"))
	slot := nextSlot("L1", period, start)
	// The last server scanned it 20 minutes before this slot, then
	// restarted: the slot is skipped, the next one runs.
	libs.setLast("L1", slot.Add(-20*time.Minute).UnixMilli())
	clock := newFakeClock(start)
	e := startSvc(t, tr, libs, Options{Mode: config.WatchOff, ScanInterval: period}, clock)
	clock.advanceTo(t, slot)
	e.scans.none(t, 300*time.Millisecond, "scanned within the period before the restart")
	clock.advanceTo(t, slot.Add(period))
	if sc := e.scans.next(t, 5*time.Second); sc.Trigger != scan.TriggerSchedule {
		t.Fatalf("scan = %+v", sc)
	}
}

// A last scan time in the future (the clock was wrong when it was
// recorded) does not stop the schedule.
func TestServiceScheduleIgnoresFutureLastScan(t *testing.T) {
	const period = time.Hour
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tr := newTree(t)
	tr.mkdir("films")
	libs := newFakeLibs(lib("L1", "films"))
	libs.setLast("L1", start.Add(400*24*time.Hour).UnixMilli())
	clock := newFakeClock(start)
	e := startSvc(t, tr, libs, Options{Mode: config.WatchOff, ScanInterval: period}, clock)
	clock.advanceTo(t, nextSlot("L1", period, start))
	if sc := e.scans.next(t, 5*time.Second); sc.Trigger != scan.TriggerSchedule {
		t.Fatalf("scan = %+v", sc)
	}
}

// A library whose watch scan is held back (changes keep coming) is
// scanned at its slot all the same; the scheduled scan covers the changes.
func TestServiceScheduleRunsWhileDirty(t *testing.T) {
	const period = time.Hour
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	tr := newTree(t)
	tr.mkdir("films")
	libs := newFakeLibs(lib("L1", "films"))
	clock := newFakeClock(start)
	e := startSvc(t, tr, libs, Options{Mode: config.WatchOff, ScanInterval: period, Quiet: 3 * time.Hour}, clock)
	// The coordinator arms its first timer (L1's slot) once it knows L1, so
	// the change below is not dropped as one of an unknown library.
	clock.waitArmed(t)
	clock.afterRearm(t, func() { e.svc.changed("L1") })
	slot := nextSlot("L1", period, start)
	clock.advanceTo(t, slot)
	sc := e.scans.next(t, 5*time.Second)
	if sc.Trigger != scan.TriggerSchedule {
		t.Fatalf("scan = %+v", sc)
	}
	clock.afterRearm(t, func() { e.scans.finish(sc) })
	// Its start covered the change: the next scan is the next slot's, not
	// a watch scan (which would have been due at start+3h, after it).
	clock.advanceTo(t, slot.Add(period))
	if sc := e.scans.next(t, 5*time.Second); sc.Trigger != scan.TriggerSchedule {
		t.Fatalf("scan after the covered change = %+v", sc)
	}
}

func TestServiceStopsEveryGoroutine(t *testing.T) {
	before := runtime.NumGoroutine()
	tr := newTree(t)
	tr.put("films/A (2001).mkv", "a")
	tr.mkdir("tv")
	libs := newFakeLibs(lib("L1", "films"), lib("L2", "tv"))
	libs.setLast("L1", time.Now().Add(-time.Hour).UnixMilli()) // a scan starts at once
	o := pollOpts()
	o.Mode = config.WatchAuto // inotify where there is one
	o.MaxDirs = 1000
	o.ScanInterval = time.Hour
	e := startSvc(t, tr, libs, o, nil)
	e.scans.next(t, 5*time.Second) // left running: its waiter must stop too
	e.stop()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("%d goroutines before, %d after Run returned:\n%s", before, runtime.NumGoroutine(), buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestNewValidates(t *testing.T) {
	if _, err := New(Deps{}); err == nil {
		t.Fatal("no deps accepted")
	}
	libs := newFakeLibs()
	if _, err := New(Deps{Libraries: libs, Scans: newFakeScans(libs, realClock{}), Options: Options{Mode: "sometimes"}}); err == nil {
		t.Fatal("unknown mode accepted")
	}
	s, err := New(Deps{Libraries: libs, Scans: newFakeScans(libs, realClock{}), Options: FromConfig(config.Watch{Mode: config.WatchAuto, Quiet: 0, MaxDirs: 0})})
	if err != nil {
		t.Fatal(err)
	}
	// Zero quiet and zero watches are settings, not "use the default".
	if s.o.Quiet != 0 || s.o.MaxDirs != 0 || s.o.PollInterval != config.DefaultWatchPollInterval || s.o.NetInterval != 10*config.DefaultWatchPollInterval {
		t.Fatalf("options = %+v", s.o)
	}
}

// Libraries found changed when their watches are built do not all scan at
// the same instant: each has a stable place in the start-up spread.
func TestStartupSpread(t *testing.T) {
	for quiet, want := range map[time.Duration]time.Duration{0: 0, 150 * time.Millisecond: 1500 * time.Millisecond, 30 * time.Second: 5 * time.Minute, time.Hour: 5 * time.Minute} {
		if got := startupSpread(quiet); got != want {
			t.Errorf("spread for quiet %v = %v, want %v", quiet, got, want)
		}
	}
	if d := startupDelay("a", 0); d != 0 {
		t.Errorf("delay with quiet 0 = %v", d)
	}
	seen := map[time.Duration]bool{}
	for i := range 20 {
		id := fmt.Sprintf("lib-%d", i)
		d := startupDelay(id, 30*time.Second)
		if d < 0 || d >= 5*time.Minute || d != startupDelay(id, 30*time.Second) {
			t.Fatalf("delay of %s = %v", id, d)
		}
		seen[d] = true
	}
	if len(seen) < 15 {
		t.Errorf("20 libraries share %d start-up delays", len(seen))
	}
}
