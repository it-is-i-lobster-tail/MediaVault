//go:build neptone_system

package harness

import (
	"fmt"
	"runtime"
	"strings"
	"sync"
	"testing"
)

// KnownRecord is one known-failure check of the run.
type KnownRecord struct {
	Scenario   string
	ID         string
	Note       string
	Reproduced bool
	Observed   string
}

// recorder is a testing.TB that collects failures instead of failing the
// scenario. FailNow ends only the check's goroutine.
type recorder struct {
	testing.TB
	mu     sync.Mutex
	msgs   []string
	failed bool
}

func (r *recorder) Helper() {}
func (r *recorder) Log(a ...any) {
	r.TB.Log(a...)
}
func (r *recorder) Logf(f string, a ...any) { r.TB.Logf(f, a...) }
func (r *recorder) Error(a ...any)          { r.add(fmt.Sprint(a...)) }
func (r *recorder) Errorf(f string, a ...any) {
	r.add(fmt.Sprintf(f, a...))
}
func (r *recorder) Fatal(a ...any)            { r.add(fmt.Sprint(a...)); runtime.Goexit() }
func (r *recorder) Fatalf(f string, a ...any) { r.add(fmt.Sprintf(f, a...)); runtime.Goexit() }
func (r *recorder) Fail()                     { r.add("Fail") }
func (r *recorder) FailNow()                  { r.add("FailNow"); runtime.Goexit() }
func (r *recorder) Failed() bool              { r.mu.Lock(); defer r.mu.Unlock(); return r.failed }
func (r *recorder) Skip(a ...any)             { r.add("skip: " + fmt.Sprint(a...)); runtime.Goexit() }
func (r *recorder) Skipf(f string, a ...any) {
	r.add("skip: " + fmt.Sprintf(f, a...))
	runtime.Goexit()
}
func (r *recorder) SkipNow() { runtime.Goexit() }
func (r *recorder) add(m string) {
	r.mu.Lock()
	r.msgs = append(r.msgs, m)
	r.failed = true
	r.mu.Unlock()
}

// KnownFailure runs check, which asserts the documented (correct)
// behaviour that a known backend defect currently breaks. A failing check
// is logged as "E2E-KNOWN-FAILURE" and does not fail the scenario; a
// passing check fails the scenario so the marker gets removed once the
// defect is fixed. id names the defect in the report (e.g. "D03"), note
// says what is wrong and where.
func (h *H) KnownFailure(id, note string, check func(t testing.TB)) {
	h.T.Helper()
	r := &recorder{TB: h.T}
	done := make(chan struct{})
	go func() {
		defer close(done)
		check(r)
	}()
	<-done
	rec := KnownRecord{Scenario: h.ID, ID: id, Note: note, Reproduced: r.Failed(), Observed: strings.Join(r.msgs, " | ")}
	h.knownMu.Lock()
	h.known = append(h.known, rec)
	h.knownMu.Unlock()
	if rec.Reproduced {
		h.T.Logf("E2E-KNOWN-FAILURE %s %s: %s\n    observed: %s", h.ID, id, note, clipString(rec.Observed, 1500))
		return
	}
	h.T.Errorf("known failure %s no longer reproduces (%s): remove the KnownFailure marker", id, note)
}

// NotImplemented skips the scenario (or part) with a reason recorded in
// the report.
func (h *H) NotImplemented(reason string) {
	h.T.Helper()
	h.T.Skipf("E2E-NOT-IMPLEMENTED %s: %s", h.ID, reason)
}

// Known returns the run's known-failure records.
func (s *Suite) Known() []KnownRecord {
	s.knownMu.Lock()
	defer s.knownMu.Unlock()
	return append([]KnownRecord(nil), s.known...)
}

func clipString(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}
