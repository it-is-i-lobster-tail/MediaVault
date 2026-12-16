package watch

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"
)

// A random driver for the debounce state machine against a model of what
// the coordinator does: changes arrive (with a timestamp that may lag the
// moment they are delivered), time moves, due libraries are started or
// refused, scans end. The invariants are the design's: never two scans of
// one library at once, never a start inside the quiet period of the newest
// change, a refusal is honoured, and every change is eventually covered by
// a start made after it.
func TestX6DebouncePropertyRandom(t *testing.T) {
	const quiet, retry = 30 * time.Second, 5 * time.Second
	for seed := uint64(0); seed < 400; seed++ {
		rng := rand.New(rand.NewPCG(seed, seed*7919+1))
		d := newDebouncer(quiet, retry)
		now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		libs := []string{"a", "b", "c"}
		running := map[string]bool{}
		changes := map[string][]time.Time{}
		starts := map[string][]time.Time{}
		lastChange := map[string]time.Time{}
		// firstPending is the oldest change not covered by a start: after
		// maxWait the debouncer starts a scan even inside the quiet period
		// (W3 of phase 6), so the quiet invariant holds only before it.
		// Since such a start (and a scheduled one, which may now cover a
		// dirty library) can come before a change delivered late with an
		// older time, lastChange is the newest change not covered by a
		// start: it is reset at every start.
		firstPending := map[string]time.Time{}
		maxWait := maxWaitFor(quiet)
		lastRefusal := map[string]time.Time{}
		fail := func(f string, args ...any) {
			t.Helper()
			t.Fatalf("seed %d at %v: %s", seed, now, fmt.Sprintf(f, args...))
		}
		process := func() {
			for _, lib := range d.due(now) {
				if rng.IntN(5) == 0 { // the scan service says another scan runs
					d.refused(lib, now)
					lastRefusal[lib] = now
					continue
				}
				if running[lib] {
					fail("%s is due while a scan of it runs", lib)
				}
				if lc := lastChange[lib]; now.Sub(lc) < quiet && now.Sub(firstPending[lib]) < maxWait {
					fail("%s started %v after its newest change, quiet is %v", lib, now.Sub(lc), quiet)
				}
				if r, ok := lastRefusal[lib]; ok && now.Sub(r) < retry {
					fail("%s started %v after a refusal, retry is %v", lib, now.Sub(r), retry)
				}
				d.started(lib)
				delete(firstPending, lib)
				delete(lastChange, lib)
				running[lib] = true
				starts[lib] = append(starts[lib], now)
			}
			// A scheduled start only when the machine says the library is idle.
			if rng.IntN(7) == 0 {
				lib := libs[rng.IntN(len(libs))]
				if d.idle(lib) {
					if running[lib] {
						fail("%s is idle while running", lib)
					}
					d.started(lib)
					delete(firstPending, lib)
					delete(lastChange, lib)
					running[lib] = true
					starts[lib] = append(starts[lib], now)
				}
			}
		}
		for range 200 {
			switch rng.IntN(4) {
			case 0, 1:
				lib := libs[rng.IntN(len(libs))]
				at := now.Add(-time.Duration(rng.IntN(3)) * time.Second) // delivered late
				d.change(lib, at)
				changes[lib] = append(changes[lib], at)
				if fp, ok := firstPending[lib]; !ok || at.Before(fp) {
					firstPending[lib] = at
				}
				if at.After(lastChange[lib]) {
					lastChange[lib] = at
				}
			case 2:
				now = now.Add(time.Duration(rng.IntN(int(2*quiet/time.Second))) * time.Second)
			case 3:
				for _, lib := range libs {
					if running[lib] && rng.IntN(2) == 0 {
						running[lib] = false
						d.finished(lib)
					}
				}
			}
			process()
		}
		// Quiesce: scans end, time passes, until nothing is dirty.
		for i := 0; ; i++ {
			if i > 1000 {
				fail("never settled: %+v", d.libs)
			}
			for _, lib := range libs {
				if running[lib] {
					running[lib] = false
					d.finished(lib)
				}
			}
			next, ok := d.next()
			if !ok {
				break
			}
			if next.After(now) {
				now = next
			}
			process()
		}
		for _, lib := range libs {
			for _, c := range changes[lib] {
				covered := slices.ContainsFunc(starts[lib], func(s time.Time) bool { return !s.Before(c) })
				if !covered {
					fail("change of %s at %v never covered by a later start (starts %v)", lib, c, starts[lib])
				}
			}
		}
		if len(d.libs) != 0 && func() bool {
			for _, st := range d.libs {
				if st.dirty || st.running {
					return true
				}
			}
			return false
		}() {
			fail("state left behind: %+v", d.libs)
		}
	}
}

// Changes of a library that was forgotten do not resurrect it, and a
// finish for one the machine never saw is harmless.
func TestX6DebounceForgetAndStrayFinish(t *testing.T) {
	d := newDebouncer(time.Second, time.Second)
	now := time.Unix(1000, 0)
	d.finished("ghost")
	d.forget("ghost")
	d.change("a", now)
	d.forget("a")
	if got := d.due(now.Add(time.Hour)); len(got) != 0 {
		t.Fatalf("due after forget: %v", got)
	}
	if _, ok := d.next(); ok {
		t.Fatal("next after forget")
	}
	// A change delivered with a time older than the running scan's start is
	// still a change: dirty and running at once, restarted after the finish.
	d.change("b", now)
	d.started("b")
	d.change("b", now.Add(-time.Hour))
	d.finished("b")
	if got := d.due(now.Add(time.Hour)); len(got) != 1 {
		t.Fatalf("a change during a scan was lost: %v", got)
	}
}

// With quiet 0 a change starts a scan at once, and the "never while
// running" rule still holds.
func TestX6DebounceZeroQuiet(t *testing.T) {
	d := newDebouncer(0, time.Second)
	now := time.Unix(1000, 0)
	d.change("a", now)
	if got := d.due(now); len(got) != 1 {
		t.Fatalf("due %v", got)
	}
	d.started("a")
	d.change("a", now)
	if got := d.due(now.Add(time.Hour)); len(got) != 0 {
		t.Fatalf("due while running: %v", got)
	}
}
