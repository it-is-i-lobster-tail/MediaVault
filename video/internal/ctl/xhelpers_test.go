package ctl

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// Helpers of the adversarial x*_test.go files. They sit in front of the
// playback fake (playback_test.go) and change what it answers, so that a
// well-behaved server becomes a broken or hostile one in one place.

// interpose puts f in front of the fake's HTTP handler. Call it before any
// request is made.
func interpose(p *playFake, f func(w http.ResponseWriter, r *http.Request, next http.Handler)) {
	orig := p.srv.Config.Handler
	p.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { f(w, r, orig) })
}

// rewrite lets edit change the response of every request match accepts: it
// sees the recorded response (status, headers, body) and may change them.
func rewrite(p *playFake, match func(r *http.Request) bool, edit func(r *http.Request, rec *httptest.ResponseRecorder)) {
	interpose(p, func(w http.ResponseWriter, r *http.Request, next http.Handler) {
		if !match(r) {
			next.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		next.ServeHTTP(rec, r)
		edit(r, rec)
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		if r.Method != "HEAD" {
			w.Header().Del("Content-Length")
		}
		w.WriteHeader(rec.Code)
		w.Write(rec.Body.Bytes())
	})
}

func pathHas(parts ...string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		for _, s := range parts {
			if !strings.Contains(r.URL.Path, s) {
				return false
			}
		}
		return true
	}
}

func pathEnds(suffix string) func(*http.Request) bool {
	return func(r *http.Request) bool { return strings.HasSuffix(r.URL.Path, suffix) }
}

func replaceBody(rec *httptest.ResponseRecorder, old, new string) {
	b := strings.Replace(rec.Body.String(), old, new, -1)
	rec.Body = bytes.NewBufferString(b)
}

func setBody(rec *httptest.ResponseRecorder, s string) { rec.Body = bytes.NewBufferString(s) }

// lineFilter is a ResponseWriter that drops whole writes (the fake writes
// one event frame per Write) for which drop returns true, and may rewrite
// the others.
type lineFilter struct {
	http.ResponseWriter
	drop func(frame string) bool
	edit func(frame string) string
}

func (l *lineFilter) Write(b []byte) (int, error) {
	s := string(b)
	if l.drop != nil && l.drop(s) {
		return len(b), nil
	}
	if l.edit != nil {
		s = l.edit(s)
	}
	_, err := io.WriteString(l.ResponseWriter, s)
	return len(b), err
}

func (l *lineFilter) Flush() {
	if f, ok := l.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// counter counts requests, safely.
type counter struct {
	mu sync.Mutex
	n  int
}

func (c *counter) inc() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n++
	return c.n
}

func (c *counter) get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.n
}

// failLines are the FAIL lines of a check's output.
func failLines(out string) []string {
	var fails []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "FAIL") {
			fails = append(fails, l)
		}
	}
	return fails
}

// mustFail asserts that a check run failed with a FAIL line mentioning want
// (any FAIL line when want is empty). A check that stays green here cannot
// fail for this misbehaviour.
func mustFail(t *testing.T, r result, want string) {
	t.Helper()
	fails := failLines(r.stdout)
	if r.code == ExitOK && len(fails) == 0 {
		t.Errorf("the check PASSED against a misbehaving server (it cannot fail for this):\n%s", tailStr(r.stdout, 1500))
		return
	}
	if r.code != ExitFailure {
		t.Errorf("exit %d, want %d\n%s\n%s", r.code, ExitFailure, tailStr(r.stdout, 1500), r.stderr)
	}
	if want == "" {
		return
	}
	for _, l := range fails {
		if strings.Contains(l, want) {
			return
		}
	}
	t.Errorf("no FAIL line mentions %q; FAIL lines:\n%s\nstderr: %s", want, strings.Join(fails, "\n"), r.stderr)
}

func tailStr(s string, n int) string {
	if len(s) > n {
		return "..." + s[len(s)-n:]
	}
	return s
}

func syscallUmask(m int) int { return syscall.Umask(m) }
