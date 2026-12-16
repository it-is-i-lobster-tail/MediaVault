package watch

import (
	"slices"
	"time"
)

// debouncer is the per-library state machine that turns changes into scans.
// It is a pure value: every method takes the time it acts at, so tests
// drive it step by step.
//
// A library is idle, dirty (changes not yet covered by a scan start) or
// running (a scan started by this process is queued or running), or dirty
// and running at once: changes seen while a scan runs are the pending flag,
// and start another scan once that one has finished and the library has
// been quiet for the quiet period. A watch scan never starts while a scan
// of the library is running; when the scan service says one is (an admin's
// or another process's), the library stays dirty and tries again after
// retry.
//
// Changes that never stop (a download writing for hours, a sync tool
// touching files every few seconds) must not starve the library of its
// scan: once maxWait has passed since the first change not yet covered by
// a scan start, the scan is due even though changes continue. maxWait is
// maxWaitFor(quiet).
type debouncer struct {
	quiet   time.Duration
	retry   time.Duration
	maxWait time.Duration
	libs    map[string]*libState
}

type libState struct {
	dirty       bool
	firstChange time.Time // of the oldest change while dirty
	lastChange  time.Time // of the newest change while dirty
	running     bool
	retryAt     time.Time // zero, or the earliest next try after a refusal
}

// maxWaitFor is the longest a change waits for its scan while changes
// continue: ten quiet periods, at least five minutes.
func maxWaitFor(quiet time.Duration) time.Duration {
	return max(10*quiet, 5*time.Minute)
}

func newDebouncer(quiet, retry time.Duration) *debouncer {
	return &debouncer{quiet: quiet, retry: retry, maxWait: maxWaitFor(quiet), libs: map[string]*libState{}}
}

func (d *debouncer) state(lib string) *libState {
	st := d.libs[lib]
	if st == nil {
		st = &libState{}
		d.libs[lib] = st
	}
	return st
}

// change records a change in lib at t.
func (d *debouncer) change(lib string, t time.Time) {
	st := d.state(lib)
	if !st.dirty || t.After(st.lastChange) {
		st.lastChange = t
	}
	if !st.dirty || t.Before(st.firstChange) {
		st.firstChange = t
	}
	st.dirty = true
}

// dueAt is when a dirty library's scan may start: quiet after its newest
// change or maxWait after its oldest, whichever comes first, and not
// before a refusal's retry time.
func (d *debouncer) dueAt(st *libState) time.Time {
	at := st.lastChange.Add(d.quiet)
	if limit := st.firstChange.Add(d.maxWait); limit.Before(at) {
		at = limit
	}
	if st.retryAt.After(at) {
		at = st.retryAt
	}
	return at
}

// due returns the libraries whose watch scan should start at now, sorted.
// The caller reports each outcome with started, refused or forget.
func (d *debouncer) due(now time.Time) []string {
	var out []string
	for lib, st := range d.libs {
		if st.dirty && !st.running && !d.dueAt(st).After(now) {
			out = append(out, lib)
		}
	}
	slices.Sort(out)
	return out
}

// started records that a scan of lib started at now (by the watcher or the
// schedule): the changes so far are covered by it.
func (d *debouncer) started(lib string) {
	st := d.state(lib)
	st.dirty, st.running, st.retryAt = false, true, time.Time{}
}

// refused records that a watch scan of lib could not start at now (a scan
// of it is already running elsewhere, or the store failed): the library
// stays dirty and tries again after retry.
func (d *debouncer) refused(lib string, now time.Time) {
	st := d.state(lib)
	st.retryAt = now.Add(d.retry)
}

// finished records that the scan this process started for lib ended.
func (d *debouncer) finished(lib string) {
	if st := d.libs[lib]; st != nil {
		st.running = false
		if !st.dirty {
			delete(d.libs, lib)
		}
	}
}

// idle reports whether a scheduled scan of lib may start: no scan of it
// started here is queued or running. A library that is dirty but not
// running is idle: its watch scan may be held back by changes that do not
// stop, and the scheduled scan's start covers those changes (started
// clears dirty) instead of being skipped for them.
func (d *debouncer) idle(lib string) bool {
	st := d.libs[lib]
	return st == nil || !st.running
}

// forget drops a library that no longer exists.
func (d *debouncer) forget(lib string) { delete(d.libs, lib) }

// next is the earliest time a dirty library becomes due.
func (d *debouncer) next() (time.Time, bool) {
	var at time.Time
	ok := false
	for _, st := range d.libs {
		if !st.dirty || st.running {
			continue
		}
		if t := d.dueAt(st); !ok || t.Before(at) {
			at, ok = t, true
		}
	}
	return at, ok
}
