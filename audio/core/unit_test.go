package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	for code, retry := range map[string]string{"request_limit": "60", "stream_limit": "5"} {
		w := httptest.NewRecorder()
		WriteError(w, Problem{429, code})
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

func rawDB(t *testing.T) *sql.DB {
	t.Helper()
	db, e := sql.Open("sqlite", DSN(filepath.Join(t.TempDir(), "t.db"), "rwc"))
	if e != nil {
		t.Fatal(e)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}
func userVersion(t *testing.T, db *sql.DB) (v int) {
	t.Helper()
	if e := db.QueryRow("PRAGMA user_version").Scan(&v); e != nil {
		t.Fatal(e)
	}
	return
}
func hasTable(t *testing.T, db *sql.DB, name string) bool {
	t.Helper()
	var n int
	if e := db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name=?", name).Scan(&n); e != nil {
		t.Fatal(e)
	}
	return n == 1
}

func TestMigrate(t *testing.T) {
	ctx := context.Background()
	base := []MigrationSet{
		{"core", []Migration{{Version: 1, Name: "a", Legacy: 1, SQL: "CREATE TABLE a(x)"}, {Version: 2, Name: "a2", SQL: "ALTER TABLE a ADD COLUMN y DEFAULT 'k'"}}},
		{"mod", []Migration{{Version: 1, Name: "b", Legacy: 2, SQL: "CREATE TABLE b(x)"}, {Version: 2, Name: "fill", Func: func(ctx context.Context, tx *sql.Tx) error {
			_, e := tx.ExecContext(ctx, "INSERT INTO b VALUES(1)")
			return e
		}}}},
	}
	for _, tc := range []struct {
		name    string
		setup   string
		sets    []MigrationSet
		applied int
		version int
		err     string
	}{
		{name: "fresh", sets: base, applied: 4, version: 4},
		{name: "legacy v1 runs v2 steps", setup: "CREATE TABLE a(x); PRAGMA user_version=1", sets: base, applied: 3, version: 4},
		{name: "legacy v2 adopts both baselines", setup: "CREATE TABLE a(x); CREATE TABLE b(x); PRAGMA user_version=2", sets: base, applied: 2, version: 4},
		{name: "unknown user_version", setup: "CREATE TABLE a(x); PRAGMA user_version=3", sets: base, err: "incompatible"},
		{name: "unversioned non-empty", setup: "CREATE TABLE z(x)", sets: base, err: "incompatible"},
		{name: "newer database", setup: migrationTable + "; INSERT INTO schema_migrations VALUES('mod',9,'x',0)", sets: base, err: "unknown to this binary"},
		{name: "gap", sets: []MigrationSet{{"core", []Migration{{Version: 2, SQL: "SELECT 1"}}}}, err: "out of order"},
		{name: "empty step", sets: []MigrationSet{{"core", []Migration{{Version: 1}}}}, err: "out of order"},
		{name: "duplicate owner", sets: []MigrationSet{{"core", nil}, {"core", nil}}, err: "duplicate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawDB(t)
			if tc.setup != "" {
				if _, e := db.Exec(tc.setup); e != nil {
					t.Fatal(e)
				}
			}
			n, e := Migrate(ctx, db, tc.sets, nil)
			if tc.err != "" {
				if e == nil || !strings.Contains(e.Error(), tc.err) {
					t.Fatalf("err=%v want %q", e, tc.err)
				}
				return
			}
			if e != nil || n != tc.applied || userVersion(t, db) != tc.version {
				t.Fatalf("applied=%d version=%d err=%v", n, userVersion(t, db), e)
			}
			var y, b int
			if e = db.QueryRow("SELECT (SELECT count(*) FROM pragma_table_info('a') WHERE name='y'),(SELECT count(*) FROM b)").Scan(&y, &b); e != nil || y != 1 || b != 1 {
				t.Fatalf("schema not complete: %d %d %v", y, b, e)
			}
			if n, e = Migrate(ctx, db, tc.sets, nil); e != nil || n != 0 {
				t.Fatalf("rerun applied %d %v", n, e)
			}
		})
	}
}

func TestMigrationFailureRollsBack(t *testing.T) {
	failing := func() []MigrationSet {
		return []MigrationSet{
			{"core", []Migration{{Version: 1, Legacy: 1, SQL: "CREATE TABLE a(x)"}, {Version: 2, SQL: "CREATE TABLE half(x)"}}},
			{"mod", []Migration{{Version: 1, SQL: "INSERT INTO missing VALUES(1)"}}},
		}
	}
	for _, tc := range []struct {
		name, setup string
		version     int
	}{
		{"fresh", "", 0},
		// An adopted legacy database must not keep a user_version (1 or 2) that
		// older binaries accept while its schema is partly migrated.
		{"legacy v1", "CREATE TABLE a(x); PRAGMA user_version=1", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := rawDB(t)
			if tc.setup != "" {
				if _, e := db.Exec(tc.setup); e != nil {
					t.Fatal(e)
				}
			}
			if _, e := Migrate(context.Background(), db, failing(), nil); e == nil || !strings.Contains(e.Error(), "mod migration 1") {
				t.Fatalf("err=%v", e)
			}
			if hasTable(t, db, "schema_migrations") || hasTable(t, db, "half") || userVersion(t, db) != tc.version || hasTable(t, db, "a") != (tc.setup != "") {
				t.Fatalf("partial migration persisted: version=%d", userVersion(t, db))
			}
			sets := failing()
			sets[1].Migrations[0].SQL = "CREATE TABLE b(x)"
			want := 3
			if tc.setup != "" {
				want = 2
			}
			if n, e := Migrate(context.Background(), db, sets, nil); e != nil || n != want || !hasTable(t, db, "half") || userVersion(t, db) != 3 {
				t.Fatalf("retry applied %d version %d %v", n, userVersion(t, db), e)
			}
		})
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
