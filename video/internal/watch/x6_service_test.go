package watch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/scan"
)

// x6Scans accepts every start (never answers "conflict") so that the
// service itself is the only thing keeping two scans of a library apart;
// it records what it saw.
type x6Scans struct {
	mu       sync.Mutex
	n        int
	running  map[string]string
	release  map[string]chan struct{}
	double   []string
	forced   int
	starts   []x6Start
	failNext int // StartWith errors still to give (not conflicts)
	hold     time.Duration
	clock    Clock
}

type x6Start struct {
	lib, trigger string
	at           time.Time
}

func newX6Scans(clock Clock) *x6Scans {
	return &x6Scans{running: map[string]string{}, release: map[string]chan struct{}{}, clock: clock}
}

func (f *x6Scans) StartWith(_ context.Context, lib string, opts scan.StartOptions) (library.Scan, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.failNext > 0 {
		f.failNext--
		return library.Scan{}, errors.New("database is locked")
	}
	if opts.Force {
		f.forced++
	}
	if id, ok := f.running[lib]; ok {
		f.double = append(f.double, fmt.Sprintf("%s started while %s runs", lib, id))
	}
	f.n++
	id := fmt.Sprintf("s%d", f.n)
	f.running[lib] = id
	ch := make(chan struct{})
	f.release[id] = ch
	f.starts = append(f.starts, x6Start{lib, opts.Trigger, f.clock.Now()})
	if f.hold > 0 {
		hold := f.hold
		go func() {
			time.Sleep(time.Duration(rand.Int64N(int64(hold))))
			f.end(lib, id)
		}()
	}
	return library.Scan{ID: id, LibraryID: lib, Trigger: opts.Trigger}, nil
}

func (f *x6Scans) end(lib, id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.running[lib] == id {
		delete(f.running, lib)
	}
	if ch := f.release[id]; ch != nil {
		close(ch)
		delete(f.release, id)
	}
}

func (f *x6Scans) Wait(ctx context.Context, id string) error {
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

func (f *x6Scans) snapshot() ([]x6Start, []string, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.starts), slices.Clone(f.double), f.forced
}

func x6Run(t *testing.T, tr *tree, libs *fakeLibs, sc Scanner, o Options, clock Clock) (stop func()) {
	t.Helper()
	svc, err := New(Deps{Libraries: libs, Scans: sc, Roots: tr.roots, Options: o, Logger: slog.New(slog.DiscardHandler), Clock: clock})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = svc.Run(ctx)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Error("Run did not return after cancel")
			}
		})
	}
	t.Cleanup(stop)
	return stop
}

// Many changes to many libraries while scans take their time: never two
// scans of one library at once, never forced, and the last change is
// followed by a scan that started after it.
func TestX6ServiceStormNeverOverlapsAndCatchesUp(t *testing.T) {
	tr := newTree(t)
	var ids []string
	var ls []library.Library
	for i := range 4 {
		id := fmt.Sprintf("L%d", i)
		tr.mkdir(fmt.Sprintf("lib%d", i))
		ids = append(ids, id)
		ls = append(ls, lib(id, fmt.Sprintf("lib%d", i)))
	}
	libs := newFakeLibs(ls...)
	for _, id := range ids {
		libs.setLast(id, time.Now().Add(time.Hour).UnixMilli())
	}
	sc := newX6Scans(realClock{})
	sc.hold = 120 * time.Millisecond
	o := Options{Mode: config.WatchPoll, PollInterval: 10 * time.Millisecond, Quiet: 60 * time.Millisecond, Retry: 20 * time.Millisecond}
	x6Run(t, tr, libs, sc, o, nil)
	time.Sleep(100 * time.Millisecond) // baselines
	lastWrite := map[string]time.Time{}
	end := time.Now().Add(2 * time.Second)
	for i := 0; time.Now().Before(end); i++ {
		n := i % 4
		tr.put(fmt.Sprintf("lib%d/f%d.mkv", n, i%50), fmt.Sprint(i))
		lastWrite[ids[n]] = time.Now()
		time.Sleep(time.Duration(rand.IntN(30)) * time.Millisecond)
	}
	// Quiet, pending scans, scans end: usually well under a second, but a
	// loaded runner (the race detector, other packages' tests) can take
	// longer, so wait for the outcome rather than a fixed time.
	caughtUp := func(starts []x6Start) bool {
		for _, id := range ids {
			var last time.Time
			for _, s := range starts {
				if s.lib == id {
					last = s.at
				}
			}
			if last.Before(lastWrite[id]) {
				return false
			}
		}
		return true
	}
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
		if starts, _, _ := sc.snapshot(); caughtUp(starts) {
			break
		}
	}
	time.Sleep(300 * time.Millisecond) // a late extra scan would show as an overlap
	starts, double, forced := sc.snapshot()
	if len(double) > 0 {
		t.Fatalf("overlapping scans: %v", double)
	}
	if forced != 0 {
		t.Fatalf("%d forced scans", forced)
	}
	for _, id := range ids {
		var last time.Time
		n := 0
		for _, s := range starts {
			if s.lib == id {
				n++
				if s.trigger != library.TriggerWatch {
					t.Errorf("trigger %q", s.trigger)
				}
				last = s.at
			}
		}
		if n == 0 {
			t.Errorf("%s: never scanned", id)
			continue
		}
		if last.Before(lastWrite[id]) {
			t.Errorf("%s: last scan started %v before its last change", id, lastWrite[id].Sub(last))
		}
		// A storm of ~2 s with a 60 ms quiet period and 120 ms scans never
		// asks for more than a scan per quiet period.
		if n > 40 {
			t.Errorf("%s: %d scans for one storm", id, n)
		}
	}
}

func TestX6ServiceRetriesAfterOrdinaryStartErrors(t *testing.T) {
	tr := newTree(t)
	tr.mkdir("films")
	libs := newFakeLibs(lib("L1", "films"))
	libs.setLast("L1", time.Now().Add(time.Hour).UnixMilli())
	sc := newX6Scans(realClock{})
	sc.failNext = 3
	o := Options{Mode: config.WatchPoll, PollInterval: 10 * time.Millisecond, Quiet: 30 * time.Millisecond, Retry: 30 * time.Millisecond}
	x6Run(t, tr, libs, sc, o, nil)
	time.Sleep(100 * time.Millisecond)
	tr.put("films/New (2020).mkv", "n")
	deadline := time.Now().Add(5 * time.Second)
	for {
		if s, _, _ := sc.snapshot(); len(s) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a library whose scan could not start (store error) is never retried")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestX6ServiceShutdownMidStorm(t *testing.T) {
	before := runtime.NumGoroutine()
	tr := newTree(t)
	tr.mkdir("lib")
	libs := newFakeLibs(lib("L1", "lib"), lib("L2", "lib"))
	for _, id := range []string{"L1", "L2"} {
		libs.setLast(id, time.Now().Add(time.Hour).UnixMilli())
	}
	sc := newX6Scans(realClock{})
	o := Options{Mode: config.WatchAuto, MaxDirs: 1000, PollInterval: 5 * time.Millisecond, Quiet: 20 * time.Millisecond, ScanInterval: time.Minute}
	stop := x6Run(t, tr, libs, sc, o, nil)
	stormDone := make(chan struct{})
	var stopStorm atomic.Bool
	go func() {
		defer close(stormDone)
		for i := 0; !stopStorm.Load(); i++ {
			tr.put(fmt.Sprintf("lib/a%d/f%d.mkv", i%5, i%40), "x")
			if i%7 == 0 {
				tr.rm(fmt.Sprintf("lib/a%d", i%5))
			}
		}
	}()
	time.Sleep(400 * time.Millisecond)
	start := time.Now()
	stop()
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("shutdown took %v", d)
	}
	stopStorm.Store(true)
	<-stormDone
	// Scans that were still "running" are not waited for: no goroutine
	// outlives Run.
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before+1 {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<20)
			t.Fatalf("goroutines %d -> %d after shutdown:\n%s", before, runtime.NumGoroutine(), buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Libraries do not all start together: with a period, each library's slot
// is its own, and exactly that library starts at its slot.
func TestX6ServiceSlotsStartOneLibraryAtATime(t *testing.T) {
	const period = time.Hour
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	tr := newTree(t)
	var ls []library.Library
	for i := range 10 {
		tr.mkdir(fmt.Sprintf("d%d", i))
		ls = append(ls, lib(fmt.Sprintf("0b8e6f4e-%04x-4c5d-9a1b-0123456789ab", i), fmt.Sprintf("d%d", i)))
	}
	libs := newFakeLibs(ls...)
	sc := newX6Scans(clock)
	x6Run(t, tr, libs, sc, Options{Mode: config.WatchOff, ScanInterval: period}, clock)
	type slot struct {
		id string
		at time.Time
	}
	var slots []slot
	for _, l := range ls {
		slots = append(slots, slot{l.ID, nextSlot(l.ID, period, start)})
	}
	sort.Slice(slots, func(i, j int) bool { return slots[i].at.Before(slots[j].at) })
	distinct := map[time.Time]bool{}
	for _, s := range slots {
		distinct[s.at] = true
	}
	if len(distinct) != len(slots) {
		t.Fatalf("libraries share a slot: %v", slots)
	}
	for i, s := range slots {
		clock.advanceTo(t, s.at)
		deadline := time.Now().Add(5 * time.Second)
		for {
			st, _, _ := sc.snapshot()
			if len(st) > i {
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("slot %d (%s at %v): no start", i, s.id, s.at)
			}
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		st, _, _ := sc.snapshot()
		if len(st) != i+1 || st[i].lib != s.id || st[i].trigger != library.TriggerSchedule {
			t.Fatalf("slot %d: starts %+v, want only %s", i, st, s.id)
		}
		sc.mu.Lock()
		id := sc.running[s.id]
		sc.mu.Unlock()
		clock.afterRearm(t, func() { sc.end(s.id, id) })
	}
}

// A schedule never starts a scan of a library whose watch scan is pending
// or running, and a library deleted from the store stops being scheduled.
func TestX6ServiceDeletedLibraryIsNotScheduled(t *testing.T) {
	const period = time.Hour
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	tr := newTree(t)
	tr.mkdir("d")
	libs := newFakeLibs(lib("gone", "d"))
	sc := newX6Scans(clock)
	x6Run(t, tr, libs, sc, Options{Mode: config.WatchOff, ScanInterval: period}, clock)
	time.Sleep(100 * time.Millisecond)
	libs.set()
	time.Sleep(100 * time.Millisecond)
	clock.mu.Lock()
	for _, tm := range clock.timers {
		if !tm.fired && !tm.stopped {
			t.Errorf("a timer is still armed for %v after the only library was deleted", tm.at)
		}
	}
	clock.mu.Unlock()
	if st, _, _ := sc.snapshot(); len(st) != 0 {
		t.Fatalf("a deleted library was scanned: %+v", st)
	}
}
