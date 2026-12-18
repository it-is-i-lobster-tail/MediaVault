package api_test

import (
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// R3: a request with X-Forwarded-For from a peer that is not a trusted
// proxy logs one warning naming MEDIAVAULT_TRUSTED_PROXIES, at most once an
// hour, never with the header's value; from a trusted proxy, none.
func TestP6UntrustedProxyWarning(t *testing.T) {
	clk := &fakeClock{}
	clk.ns.Store(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixNano())
	logs := &lockedLog{}
	e := newAdvEnv(t, advOpts{logger: slog.New(slog.NewTextHandler(logs, nil)), now: clk.now})
	warnings := func() int { return strings.Count(logs.String(), "MEDIAVAULT_TRUSTED_PROXIES") }
	e.doHeaders("GET", "/api/v1/healthz", "", nil, nil)
	if warnings() != 0 {
		t.Fatalf("a warning without X-Forwarded-For:\n%s", logs)
	}
	for range 5 {
		e.doHeaders("GET", "/api/v1/healthz", "", nil, map[string]string{"X-Forwarded-For": "203.0.113.77"})
	}
	if warnings() != 1 {
		t.Fatalf("%d warnings for 5 forwarded requests, want 1:\n%s", warnings(), logs)
	}
	if strings.Contains(logs.String(), "203.0.113.77") {
		t.Fatalf("the header's value was logged:\n%s", logs)
	}
	clk.advance(time.Hour)
	e.doHeaders("GET", "/api/v1/healthz", "", nil, map[string]string{"X-Forwarded-For": "203.0.113.78"})
	if warnings() != 2 {
		t.Fatalf("%d warnings an hour later, want 2", warnings())
	}

	logs2 := &lockedLog{}
	e2 := newAdvEnv(t, advOpts{logger: slog.New(slog.NewTextHandler(logs2, nil)), trustedProxies: []string{"127.0.0.0/8", "::1/128"}})
	e2.doHeaders("GET", "/api/v1/healthz", "", nil, map[string]string{"X-Forwarded-For": "203.0.113.77"})
	if strings.Contains(logs2.String(), "MEDIAVAULT_TRUSTED_PROXIES") {
		t.Fatalf("a warning for a trusted proxy:\n%s", logs2)
	}
}

// lockedLog is a log destination safe for the server's goroutines.
type lockedLog struct {
	mu sync.Mutex
	b  strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
