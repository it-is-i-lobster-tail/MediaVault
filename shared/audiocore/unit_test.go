package audiocore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

func TestRateLimiter(t *testing.T) {
	t0 := time.Unix(1000, 0)
	for _, tc := range []struct {
		name  string
		limit int
		max   int
		steps []struct {
			key string
			at  time.Duration
			ok  bool
		}
	}{
		{"limit then refuse", 3, 10, []struct {
			key string
			at  time.Duration
			ok  bool
		}{{"a", 0, true}, {"a", 1, true}, {"a", 2, true}, {"a", 3, false}, {"b", 3, true}}},
		{"window resets", 1, 10, []struct {
			key string
			at  time.Duration
			ok  bool
		}{{"a", 0, true}, {"a", time.Second, false}, {"a", time.Minute, true}, {"a", time.Minute + 1, false}}},
		{"full table refuses new keys until expiry", 5, 2, []struct {
			key string
			at  time.Duration
			ok  bool
		}{{"a", 0, true}, {"b", 0, true}, {"c", time.Second, false}, {"a", time.Second, true}, {"c", time.Minute, true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &rateLimiter{rates: map[string]rateEntry{}, limit: tc.limit, max: tc.max, window: time.Minute}
			for i, s := range tc.steps {
				if got := l.allow(s.key, t0.Add(s.at)); got != s.ok {
					t.Fatalf("step %d (%s at %v): allowed=%t want %t", i, s.key, s.at, got, s.ok)
				}
			}
		})
	}
	if l := newRateLimiter(); l.limit != 600 || l.max != 4096 || l.window != time.Minute {
		t.Fatal("production limits changed")
	}
}

func TestWriteError(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		code   string
	}{
		{sql.ErrNoRows, 404, "not_found"},
		{fmt.Errorf("wrapped: %w", sql.ErrNoRows), 404, "not_found"},
		{Problem{409, "media_unavailable"}, 409, "media_unavailable"},
		{fmt.Errorf("wrapped: %w", Problem{412, "stale_revision"}), 500, "internal_error"},
		{errors.Join(errors.New("detail"), Problem{403, "device_denied"}), 500, "internal_error"},
		{fmt.Errorf("wrapped: %w", errors.Join(sql.ErrNoRows, Problem{409, "x"})), 404, "not_found"},
		{ErrInvalid, 400, "invalid_request"},
		{errors.New("secret detail"), 500, "internal_error"},
	} {
		w := httptest.NewRecorder()
		w.Header().Set("X-Request-ID", "rid")
		WriteError(w, tc.err)
		want := fmt.Sprintf(`{"code":%q,"request_id":"rid"}`+"\n", tc.code)
		if w.Code != tc.status || w.Body.String() != want || w.Header().Get("Content-Type") != "application/json" {
			t.Fatalf("%v: %d %q", tc.err, w.Code, w.Body)
		}
	}
	for p, retry := range map[Problem]string{{429, "request_limit"}: "60", {429, "stream_limit"}: "5", ErrSearchPreparing: "5"} {
		code := p.Code
		w := httptest.NewRecorder()
		WriteError(w, p)
		if w.Header().Get("Retry-After") != retry {
			t.Fatalf("%s: Retry-After %q", code, w.Header().Get("Retry-After"))
		}
	}
}

func TestBookmarkMembers(t *testing.T) {
	for raw, ok := range map[string]bool{`{}`: true, `{"a":1,"b":{"a":1,"a":2}}`: true, `{"a":1,"A":2}`: false, `{"a":1,"a":1}`: false, `[]`: false, `{"a":1}x`: false, `"s"`: false} {
		if _, e := bookmarkMembers([]byte(raw)); (e == nil) != ok {
			t.Fatalf("%s: %v", raw, e)
		}
	}
	for raw, want := range map[string]bool{`""`: true, `null`: true, ` null `: true, `0`: false, `false`: false, `"x"`: false} {
		if absentJSON([]byte(raw)) != want {
			t.Fatalf("%s", raw)
		}
	}
}

func TestMetricsSnapshot(t *testing.T) {
	m := NewMetrics()
	m.observe("GET /v1/books", 200, 3*time.Millisecond)
	m.observe("GET /v1/books", 404, 30*time.Millisecond)
	m.observe("GET /v1/books", 500, time.Minute)
	m.Counter("podcast_imports").Add(2)
	m.Denied.Add(1)
	s := m.Snapshot()
	r := s["routes"].(map[string]any)["GET /v1/books"].(map[string]any)
	lat := r["latency_ms"].(map[string]any)
	b := lat["buckets"].(map[string]uint64)
	st := r["status"].(map[string]uint64)
	c := s["counters"].(map[string]uint64)
	if r["count"].(uint64) != 3 || st["2xx"] != 1 || st["4xx"] != 1 || st["5xx"] != 1 || b["le_5"] != 1 || b["le_100"] != 1 || b["le_inf"] != 1 || lat["max"].(float64) != 60000 {
		t.Fatalf("route stats %v", r)
	}
	if c["podcast_imports"] != 2 || c["denied_requests"] != 1 || c["handshake_refusals"] != 0 {
		t.Fatalf("counters %v", c)
	}
}

func TestMediaCacheRacyWindow(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	for _, tc := range []struct {
		changed time.Time
		ok      bool
	}{
		{time.Time{}, false}, // no stamp: never cached
		{now, false},         // changed in the same tick as verification
		{now.Add(-mediaRacyWindow + 1), false},
		{now.Add(time.Second), false}, // clock skew: changed "after" verification
		{now.Add(-mediaRacyWindow), true},
		{now.Add(-time.Hour), true},
	} {
		if got := cacheable(tc.changed, now); got != tc.ok {
			t.Fatalf("changed %v: cacheable=%t", tc.changed, got)
		}
	}
}

// rangeUnsatisfiable must agree with http.ServeContent on which single ranges
// it answers with 416, so no plain-text 416 escapes ServeAudio; it also
// refuses a zero-length suffix, which ServeContent would answer with an
// empty 206.
func TestRangeUnsatisfiableMatchesServeContent(t *testing.T) {
	for _, size := range []int64{0, 10} {
		for _, h := range []string{"", "bytes=", "bytes= ", "items=0-1", "bytes=0-", "bytes=9-", "bytes=10-", "bytes=30-40",
			"bytes=-2", "bytes=-0", "bytes=-20", "bytes=--1", "bytes=-", "bytes=4-2", "bytes=2-4", "bytes=2-x", "bytes=x-",
			"bytes=-1-", "bytes=5", "bytes= 3 - 4 ", "bytes=0-99", "bytes=-1"} {
			r := httptest.NewRequest("GET", "/", nil)
			if h != "" {
				r.Header.Set("Range", h)
			}
			w := httptest.NewRecorder()
			http.ServeContent(w, r, "a", time.Time{}, strings.NewReader(strings.Repeat("x", int(size))))
			want := w.Code == 416 || h == "bytes=-0"
			if got := rangeUnsatisfiable(h, size); got != want {
				t.Errorf("size %d %q: rangeUnsatisfiable=%t, ServeContent %d", size, h, got, w.Code)
			}
		}
	}
	for _, tc := range []struct {
		list string
		weak bool
		ok   bool
	}{{`"a"`, false, true}, {`"b", "a"`, false, true}, {`*`, false, true}, {`W/"a"`, false, false}, {`W/"a"`, true, true}, {`"b"`, true, false}} {
		if etagListMatch(tc.list, `"a"`, tc.weak) != tc.ok {
			t.Errorf("%s weak=%t", tc.list, tc.weak)
		}
	}
}

// scoped is a searcher named as the module of its scope's product.
type scoped struct{ name, scope string }

func (m scoped) Name() string          { return m.name }
func (m scoped) Open(*App) error       { return nil }
func (m scoped) Register(*Router)      {}
func (m scoped) SearchScope() string   { return m.scope }
func (m scoped) SearchKinds() []string { return []string{m.scope} }
func (m scoped) Search(ctx context.Context, p Principal, q SearchQuery) ([]SearchHit, error) {
	return []SearchHit{{Kind: m.scope, ID: m.scope, Score: 0.5, Item: Wrap(m.scope, m.scope, m.scope)}}, nil
}

// TestSearchScopesThroughTheEdge: a search over several scopes answers,
// through the edge, only the scopes whose service is on there with its
// search at the core; directly, every scope.
func TestSearchScopesThroughTheEdge(t *testing.T) {
	a := &App{modules: []Module{scoped{KindMusic, ScopeMusic}, scoped{KindAudiobook, ScopeAudiobooks}, scoped{KindPodcast, ScopePodcasts}}}
	sp := func(mode, search string) *edge.ServicePolicy { return &edge.ServicePolicy{Mode: mode, Search: search} }
	through := func(s edge.ServicePolicies) context.Context {
		return edge.WithEntry(edge.WithVia(context.Background()), edge.Entry{Policy: edge.Policy{Services: s}})
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"direct", context.Background(), "audiobooks,music,podcasts"},
		{"every search at the core", through(edge.ServicePolicies{Music: sp(edge.ModeServe, edge.SearchCore), Audiobooks: sp(edge.ModePass, edge.SearchCore), Podcasts: sp(edge.ModeServe, edge.SearchCore)}), "audiobooks,music,podcasts"},
		{"search at the edge or off", through(edge.ServicePolicies{Music: sp(edge.ModeServe, edge.SearchCore), Audiobooks: sp(edge.ModeServe, edge.SearchEdge), Podcasts: sp(edge.ModeServe, edge.SearchOff)}), "music"},
		{"a service off", through(edge.ServicePolicies{Audiobooks: sp(edge.ModeServe, edge.SearchCore)}), "audiobooks"},
		{"through the edge without an entry", edge.WithVia(context.Background()), ""},
	} {
		got, e := a.searchScopes(tc.ctx, Principal{}, searchScopes, SearchQuery{Text: "x", Limit: 10})
		if e != nil {
			t.Fatal(e)
		}
		var names []string
		for _, h := range got {
			names = append(names, h.item.(map[string]any)["kind"].(string))
		}
		slices.Sort(names)
		if s := strings.Join(names, ","); s != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, s, tc.want)
		}
	}
}
