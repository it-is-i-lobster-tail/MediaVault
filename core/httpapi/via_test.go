package httpapi

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

type noAuth struct{}

func (noAuth) Authenticate(context.Context, string) (auth.Principal, error) {
	return auth.Principal{}, auth.ErrUnauthenticated
}

const (
	frontDoor = "10.0.0.2:40000"
	stranger  = "203.0.113.9:40000"
)

// viaHost answers its one public route with what the host decided about
// the request: whether it came through the edge, and its rate-limit key.
func viaHost(t *testing.T, limits Limits, logs *bytes.Buffer) http.Handler {
	t.Helper()
	h, err := New(Options{
		Auth:           noAuth{},
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")},
		Limits:         limits,
		ProxyVariable:  "MEDIAVAULT_TRUSTED_PROXIES",
		Logger:         slog.New(slog.NewTextHandler(logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Handle("GET /probe", ClassPublic, func(w http.ResponseWriter, r *http.Request) {
		v := "core"
		if edge.Via(r.Context()) {
			v = "edge"
		}
		_, _ = w.Write([]byte(v + " " + IPKey(r.Context())))
	}); err != nil {
		t.Fatal(err)
	}
	return h.Handler()
}

func probe(t *testing.T, hd http.Handler, peer string, header map[string][]string) (int, string) {
	t.Helper()
	r := httptest.NewRequest("GET", "/probe", nil)
	r.RemoteAddr = peer
	for k, vs := range header {
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}
	w := httptest.NewRecorder()
	hd.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func TestViaEdgeOnlyFromTrustedProxies(t *testing.T) {
	var logs bytes.Buffer
	hd := viaHost(t, Limits{}, &logs)
	for _, c := range []struct {
		name   string
		peer   string
		header map[string][]string
		want   string
	}{
		{"trusted peer with the mark", frontDoor, map[string][]string{"X-MediaVault-Via": {"edge"}}, "edge"},
		{"trusted peer without it", frontDoor, nil, "core"},
		{"untrusted peer with the mark", stranger, map[string][]string{"X-MediaVault-Via": {"edge"}}, "core"},
		{"other case", frontDoor, map[string][]string{"X-MediaVault-Via": {"Edge"}}, "core"},
		{"trailing space kept by a raw header", frontDoor, map[string][]string{"X-MediaVault-Via": {"edge "}}, "core"},
		{"a list", frontDoor, map[string][]string{"X-MediaVault-Via": {"edge, edge"}}, "core"},
		{"twice", frontDoor, map[string][]string{"X-MediaVault-Via": {"edge", "edge"}}, "core"},
		{"empty", frontDoor, map[string][]string{"X-MediaVault-Via": {""}}, "core"},
		{"another value", frontDoor, map[string][]string{"X-MediaVault-Via": {"core"}}, "core"},
	} {
		code, body := probe(t, hd, c.peer, c.header)
		if code != http.StatusOK || !strings.HasPrefix(body, c.want+" ") {
			t.Errorf("%s: %d %q, want %s", c.name, code, body, c.want)
		}
	}
}

// The mark from an untrusted peer is ignored with the X-Forwarded-For
// warning: once an hour, naming the setting, never the header's value.
func TestViaFromUntrustedPeerWarnsOnceAnHour(t *testing.T) {
	var logs bytes.Buffer
	now := time.UnixMilli(1_800_000_000_000)
	h, err := New(Options{
		Auth:           noAuth{},
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")},
		ProxyVariable:  "MEDIAVAULT_TRUSTED_PROXIES",
		Now:            func() time.Time { return now },
		Logger:         slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn})),
	})
	if err != nil {
		t.Fatal(err)
	}
	hd := h.Handler()
	send := func() {
		r := httptest.NewRequest("GET", "/x", nil)
		r.RemoteAddr = stranger
		r.Header.Set("X-MediaVault-Via", "edge-secret-value")
		hd.ServeHTTP(httptest.NewRecorder(), r)
	}
	send()
	send()
	if n := strings.Count(logs.String(), "not a trusted proxy"); n != 1 {
		t.Fatalf("%d warnings in the first hour, want 1:\n%s", n, logs.String())
	}
	if !strings.Contains(logs.String(), "MEDIAVAULT_TRUSTED_PROXIES") || !strings.Contains(logs.String(), "X-MediaVault-Via") {
		t.Errorf("warning names neither the setting nor the header:\n%s", logs.String())
	}
	if strings.Contains(logs.String(), "edge-secret-value") {
		t.Errorf("warning logged the header's value:\n%s", logs.String())
	}
	now = now.Add(time.Hour)
	send()
	if n := strings.Count(logs.String(), "not a trusted proxy"); n != 2 {
		t.Errorf("%d warnings after an hour, want 2", n)
	}
}

// Requests through the edge arrive from the front door's address; their
// per-IP budget is the real client's, from the X-Forwarded-For the edge
// bind set from PROXY v2.
func TestViaEdgeRateLimitKeysOnTheClient(t *testing.T) {
	var logs bytes.Buffer
	hd := viaHost(t, Limits{Global: auth.NewLimiter(time.Hour, 1, 0, nil)}, &logs)
	via := func(client string) map[string][]string {
		return map[string][]string{"X-MediaVault-Via": {"edge"}, "X-Forwarded-For": {client}}
	}
	if code, body := probe(t, hd, frontDoor, via("198.51.100.7")); code != http.StatusOK || body != "edge ip:198.51.100.7" {
		t.Fatalf("first client: %d %q", code, body)
	}
	if code, body := probe(t, hd, frontDoor, via("2001:db8:1:2::5")); code != http.StatusOK || body != "edge ip:2001:db8:1:2::/64" {
		t.Fatalf("second client: %d %q", code, body)
	}
	if code, _ := probe(t, hd, frontDoor, via("198.51.100.7")); code != http.StatusTooManyRequests {
		t.Fatalf("first client again: %d, want 429", code)
	}
}

// The mark only narrows: through the edge every route class answers as it
// does without it. Admin routes are not yet refused for edge requests
// (a later item), so this pins today's behaviour, not that refusal.
func TestViaEdgeChangesNoRouteClassAnswer(t *testing.T) {
	var logs bytes.Buffer
	h, err := New(Options{
		Auth:           noAuth{},
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/24")},
		ProxyVariable:  "MEDIAVAULT_TRUSTED_PROXIES",
		Logger:         slog.New(slog.NewTextHandler(&logs, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	ok := func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }
	for pat, class := range map[string]Class{
		"GET /pub": ClassPublic, "GET /usr": ClassUser, "GET /adm": ClassAdmin,
		"GET /sig": ClassSigned, "GET /edg": ClassEdge,
	} {
		if err := h.Handle(pat, class, ok); err != nil {
			t.Fatal(err)
		}
	}
	hd := h.Handler()
	for _, path := range []string{"/pub", "/usr", "/adm", "/sig", "/edg", "/missing"} {
		var codes []int
		for _, header := range []map[string][]string{
			nil,
			{"X-MediaVault-Via": {"edge"}},
			{"X-MediaVault-Via": {"edge", "edge"}, "X-Forwarded-For": {"198.51.100.7"}},
		} {
			code, _ := probe2(hd, path, frontDoor, header)
			codes = append(codes, code)
		}
		if codes[0] != codes[1] || codes[0] != codes[2] {
			t.Errorf("%s: answers differ with the mark: %v", path, codes)
		}
	}
}

func probe2(hd http.Handler, path, peer string, header map[string][]string) (int, string) {
	r := httptest.NewRequest("GET", path, nil)
	r.RemoteAddr = peer
	for k, vs := range header {
		for _, v := range vs {
			r.Header.Add(k, v)
		}
	}
	w := httptest.NewRecorder()
	hd.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

// The access log line says whether the request came through the edge.
func TestAccessLogNamesTheEntryPoint(t *testing.T) {
	var logs bytes.Buffer
	hd := viaHost(t, Limits{}, &logs)
	probe(t, hd, frontDoor, map[string][]string{"X-MediaVault-Via": {"edge"}})
	probe(t, hd, stranger, map[string][]string{"X-MediaVault-Via": {"edge"}})
	lines := strings.Split(strings.TrimSpace(logs.String()), "\n")
	var got []string
	for _, l := range lines {
		if strings.Contains(l, "http request") {
			_, v, _ := strings.Cut(l, "via_edge=")
			got = append(got, v)
		}
	}
	if len(got) != 2 || got[0] != "true" || got[1] != "false" {
		t.Fatalf("via_edge %q:\n%s", got, logs.String())
	}
}
