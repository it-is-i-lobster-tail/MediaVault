package watch

import (
	"slices"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

func at(sec float64) time.Time { return t0.Add(time.Duration(sec * float64(time.Second))) }

func wantDue(t *testing.T, d *debouncer, now time.Time, want ...string) {
	t.Helper()
	if got := d.due(now); !slices.Equal(got, want) && !(len(got) == 0 && len(want) == 0) {
		t.Fatalf("due at %v = %v, want %v", now.Sub(t0), got, want)
	}
}

func wantNext(t *testing.T, d *debouncer, want time.Time, ok bool) {
	t.Helper()
	got, gotOK := d.next()
	if gotOK != ok || (ok && !got.Equal(want)) {
		t.Fatalf("next = %v %v, want %v %v", got.Sub(t0), gotOK, want.Sub(t0), ok)
	}
}

func TestDebounceQuietPeriod(t *testing.T) {
	d := newDebouncer(30*time.Second, 30*time.Second)
	wantNext(t, d, time.Time{}, false)
	d.change("a", at(0))
	wantNext(t, d, at(30), true)
	wantDue(t, d, at(29))
	// Every change restarts the quiet period.
	d.change("a", at(20))
	wantDue(t, d, at(30))
	wantNext(t, d, at(50), true)
	// A change reported late (an older time) does not move it back.
	d.change("a", at(10))
	wantNext(t, d, at(50), true)
	wantDue(t, d, at(49.999))
	wantDue(t, d, at(50), "a")
}

func TestDebounceOneScanAtATimeWithPending(t *testing.T) {
	d := newDebouncer(30*time.Second, 30*time.Second)
	d.change("a", at(0))
	wantDue(t, d, at(30), "a")
	d.started("a")
	wantDue(t, d, at(31))
	wantNext(t, d, time.Time{}, false)
	// Changes during the scan are the pending flag: nothing starts while it
	// runs, however long ago they were.
	d.change("a", at(40))
	wantDue(t, d, at(100))
	wantNext(t, d, time.Time{}, false)
	if d.idle("a") {
		t.Fatal("a running library is idle")
	}
	// Once it ends, the pending changes start the next scan at once when
	// the library has already been quiet long enough...
	d.finished("a")
	wantDue(t, d, at(100), "a")
	d.started("a")
	// ...and after the quiet period when not.
	d.change("a", at(110))
	d.finished("a")
	wantDue(t, d, at(120))
	wantNext(t, d, at(140), true)
	wantDue(t, d, at(140), "a")
}

func TestDebounceFinishedWithoutChangesIsIdle(t *testing.T) {
	d := newDebouncer(time.Second, time.Second)
	d.change("a", at(0))
	d.started("a")
	d.finished("a")
	if !d.idle("a") {
		t.Fatal("not idle after its scan")
	}
	wantDue(t, d, at(1000))
	if len(d.libs) != 0 {
		t.Fatalf("state kept for an idle library: %v", d.libs)
	}
}

func TestDebounceRefusedRetries(t *testing.T) {
	d := newDebouncer(30*time.Second, 10*time.Second)
	d.change("a", at(0))
	wantDue(t, d, at(30), "a")
	// Another scan of the library runs (an admin's): try again later, and
	// not before retry even though the library is quiet.
	d.refused("a", at(30))
	wantDue(t, d, at(39))
	wantNext(t, d, at(40), true)
	wantDue(t, d, at(40), "a")
	// A change meanwhile still needs its quiet period.
	d.refused("a", at(40))
	d.change("a", at(45))
	wantDue(t, d, at(50))
	wantNext(t, d, at(75), true)
	d.started("a")
	if st := d.libs["a"]; !st.retryAt.IsZero() {
		t.Fatalf("retry kept after a start: %v", st.retryAt)
	}
}

func TestDebounceLibrariesAreIndependent(t *testing.T) {
	d := newDebouncer(10*time.Second, 10*time.Second)
	d.change("b", at(0))
	d.change("a", at(5))
	wantNext(t, d, at(10), true)
	wantDue(t, d, at(10), "b")
	d.started("b")
	wantNext(t, d, at(15), true)
	wantDue(t, d, at(20), "a")
	d.started("a")
	d.change("a", at(21))
	d.forget("a")
	wantNext(t, d, time.Time{}, false)
	if !d.idle("a") {
		t.Fatal("a forgotten library is not idle")
	}
	// Two libraries due together come sorted.
	d.change("z", at(30))
	d.change("c", at(30))
	wantDue(t, d, at(40), "c", "z")
}

func TestDebounceZeroQuiet(t *testing.T) {
	d := newDebouncer(0, time.Second)
	d.change("a", at(0))
	wantDue(t, d, at(0), "a")
}

func TestDebounceScheduleIdle(t *testing.T) {
	d := newDebouncer(10*time.Second, 10*time.Second)
	if !d.idle("a") {
		t.Fatal("unknown library not idle")
	}
	// A library waiting for its watch scan may be scanned by its slot (the
	// watch scan may be held back by changes that do not stop); the
	// scheduled scan's start covers the changes like a watch scan's.
	d.change("a", at(0))
	if !d.idle("a") {
		t.Fatal("a dirty library that is not running is not idle")
	}
	d.started("a")
	if d.idle("a") {
		t.Fatal("a running library is idle")
	}
	wantDue(t, d, at(100))
	d.finished("a")
	if !d.idle("a") {
		t.Fatal("not idle after the scan")
	}
	wantDue(t, d, at(100))
}

// Changes that never stop do not starve a library: maxWait after the first
// change not covered by a start, the scan is due all the same.
func TestDebounceMaxWait(t *testing.T) {
	if got := maxWaitFor(30 * time.Second); got != 5*time.Minute {
		t.Fatalf("maxWait for 30s quiet = %v, want 5m", got)
	}
	if got := maxWaitFor(time.Minute); got != 10*time.Minute {
		t.Fatalf("maxWait for 1m quiet = %v, want 10m", got)
	}
	if got := maxWaitFor(0); got != 5*time.Minute {
		t.Fatalf("maxWait for 0 quiet = %v, want 5m", got)
	}
	d := newDebouncer(30*time.Second, 10*time.Second)
	// A change every 20 s: never quiet for 30 s.
	var tm float64
	for ; tm < 300; tm += 20 {
		d.change("a", at(tm))
		wantDue(t, d, at(tm))
	}
	wantNext(t, d, at(300), true)
	wantDue(t, d, at(300), "a")
	d.started("a")
	// Changes during the scan and after it: maxWait counts from the first
	// of them, not from the first change before the start.
	for tm = 310; tm < 400; tm += 20 {
		d.change("a", at(tm))
	}
	d.finished("a")
	wantDue(t, d, at(400))
	for ; tm < 610; tm += 20 {
		d.change("a", at(tm))
		wantDue(t, d, at(tm))
	}
	wantDue(t, d, at(610), "a")
	// A refusal is still honoured past maxWait.
	d.refused("a", at(610))
	wantDue(t, d, at(615))
	wantDue(t, d, at(620), "a")
	// A change delivered late (an older timestamp) moves the first change
	// back, never forward.
	d2 := newDebouncer(30*time.Second, time.Second)
	d2.change("b", at(100))
	d2.change("b", at(50))
	d2.change("b", at(340))
	wantDue(t, d2, at(349))
	wantDue(t, d2, at(350), "b")
}
