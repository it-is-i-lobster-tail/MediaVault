package watch

import (
	"sync"
	"testing"
	"time"
)

// fakeClock is a Clock that moves only when a test advances it.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	timers  []*fakeTimer
	created int
}

type fakeTimer struct {
	c       *fakeClock
	at      time.Time
	ch      chan time.Time
	stopped bool
	fired   bool
}

func newFakeClock(now time.Time) *fakeClock { return &fakeClock{now: now} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) NewTimer(d time.Duration) Timer {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.created++
	t := &fakeTimer{c: c, at: c.now.Add(d), ch: make(chan time.Time, 1)}
	if d <= 0 {
		t.fired = true
		t.ch <- c.now
	}
	c.timers = append(c.timers, t)
	return t
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) Stop() bool {
	t.c.mu.Lock()
	defer t.c.mu.Unlock()
	pending := !t.fired && !t.stopped
	t.stopped = true
	return pending
}

// advanceTo waits until some goroutine waits on a timer due by target (so
// the move is not lost on a goroutine that has not armed its timer yet),
// then moves the clock to target, fires every timer due, and waits until a
// new timer is armed: the coordinator re-arms after every event it handles,
// so what the fired timers started (a scan, its bookkeeping) is done when
// advanceTo returns, and a later afterRearm counts only its own event.
func (c *fakeClock) advanceTo(t *testing.T, target time.Time) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	c.mu.Lock()
	for !c.armedBy(target) {
		c.mu.Unlock()
		if time.Now().After(deadline) {
			t.Fatalf("no timer armed for %v", target)
		}
		time.Sleep(time.Millisecond)
		c.mu.Lock()
	}
	// Checked and fired under one hold of mu: the timer seen armed is the
	// one fired.
	if target.After(c.now) {
		c.now = target
	}
	n := c.created
	live := c.timers[:0]
	for _, tm := range c.timers {
		switch {
		case tm.fired || tm.stopped:
		case !tm.at.After(c.now):
			tm.fired = true
			tm.ch <- c.now
		default:
			live = append(live, tm)
		}
	}
	c.timers = live
	c.mu.Unlock()
	c.waitCreated(t, n, "no timer re-armed after advancing to "+target.String())
}

// armedBy reports whether a timer due by target is pending. Called with mu
// held.
func (c *fakeClock) armedBy(target time.Time) bool {
	for _, tm := range c.timers {
		if !tm.fired && !tm.stopped && !tm.at.After(target) {
			return true
		}
	}
	return false
}

// waitArmed waits until some goroutine has armed a timer, whenever due.
func (c *fakeClock) waitArmed(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		armed := c.armedBy(time.Unix(1<<40, 0))
		c.mu.Unlock()
		if armed {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no timer armed")
		}
		time.Sleep(time.Millisecond)
	}
}

// waitCreated waits until more than n timers have been created.
func (c *fakeClock) waitCreated(t *testing.T, n int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		c.mu.Lock()
		done := c.created > n
		c.mu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(time.Millisecond)
	}
}

// afterRearm runs fn, then waits until some goroutine has armed a new
// timer: the coordinator re-arms after every event it handles, so the
// event fn caused has been handled.
func (c *fakeClock) afterRearm(t *testing.T, fn func()) {
	t.Helper()
	c.mu.Lock()
	n := c.created
	c.mu.Unlock()
	fn()
	c.waitCreated(t, n, "no timer re-armed")
}
