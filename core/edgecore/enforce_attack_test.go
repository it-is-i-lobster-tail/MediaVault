package edgecore

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// realClock makes the service read the time for real, so staleness is
// measured, not stepped.
func newRealGate(t *testing.T) (*gateEnv, string) {
	t.Helper()
	// The fixtures' fake clock until the edge is set up, then the real one.
	var real atomic.Bool
	clock := func(d *Deps) {
		d.Now = func() time.Time {
			if real.Load() {
				return time.Now()
			}
			return time.UnixMilli(1_000_000)
		}
	}
	g := &gateEnv{linkEnv: newLinkEnv(t, clock)}
	// Not recording g.reached: requests run in parallel here.
	g.gate = Enforce(g.svc, testProxies, nil, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	ed, code := g.createEdge()
	g.enrol(code)
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	if _, err := putPolicy(g.linkEnv, ed.ID, quoted(`"0"`), p); err != nil {
		t.Fatal(err)
	}
	real.Store(true)
	if c := hit(g, "/api/v1/items"); c != http.StatusOK {
		t.Fatalf("set up: %d", c)
	}
	return g, ed.ID
}

// elsewhere runs one statement as another process would: straight on the
// database, so the service is not told.
func elsewhere(t *testing.T, g *gateEnv, query string, args ...any) {
	t.Helper()
	err := db.Tx(context.Background(), g.d, func(tx *sql.Tx) error {
		_, err := tx.Exec(query, args...)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// untilRefused polls through the edge until /api/v1/items is refused and
// returns how long that took.
func untilRefused(t *testing.T, g *gateEnv) time.Duration {
	t.Helper()
	start := time.Now()
	for time.Since(start) < 5*time.Second {
		if hit(g, "/api/v1/items") == http.StatusNotFound {
			return time.Since(start)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("still allowed after 5 s")
	return 0
}

// TestEnforceStalenessBound: a change made in another process (policy
// switched off, edge revoked, policy row corrupted, edge row gone) is
// seen within the recheck, measured on the real clock.
func TestEnforceStalenessBound(t *testing.T) {
	const slack = 300 * time.Millisecond
	off, _ := json.Marshal(edge.Default())
	for name, change := range map[string]func(t *testing.T, g *gateEnv, id string){
		"policy off": func(t *testing.T, g *gateEnv, id string) {
			elsewhere(t, g, "UPDATE edges SET policy = ? WHERE id = ?", string(off), id)
		},
		"revoked": func(t *testing.T, g *gateEnv, id string) {
			elsewhere(t, g, "UPDATE edges SET state = 'revoked' WHERE id = ?", id)
		},
		"corrupt policy": func(t *testing.T, g *gateEnv, id string) {
			elsewhere(t, g, "UPDATE edges SET policy = ? WHERE id = ?", `{"services":{"video":{"mode":"bogus"}}`, id)
		},
		"empty policy": func(t *testing.T, g *gateEnv, id string) {
			elsewhere(t, g, "UPDATE edges SET policy = ? WHERE id = ?", ``, id)
		},
		"unknown member": func(t *testing.T, g *gateEnv, id string) {
			elsewhere(t, g, "UPDATE edges SET policy = ? WHERE id = ?", `{"revision":0,"services":{"video":{"mode":"serve"}},"extra":1}`, id)
		},
	} {
		t.Run(name, func(t *testing.T) {
			g, id := newRealGate(t)
			change(t, g, id)
			took := untilRefused(t, g)
			t.Logf("%s: refused after %v", name, took)
			if took > entryRecheck+slack {
				t.Errorf("%s: refused only after %v", name, took)
			}
		})
	}
}

// TestEnforceAsksTheDatabaseOnlyOncePerRecheck: with the entry cached, a
// closed database changes nothing within the recheck, however many
// requests come (no query per request), and fails closed after it.
func TestEnforceAsksTheDatabaseOnlyOncePerRecheck(t *testing.T) {
	g, _ := newRealGate(t)
	if err := g.d.Close(); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(entryRecheck / 2)
	n := 0
	for time.Now().Before(until) {
		if hit(g, "/api/v1/items") != http.StatusOK {
			t.Fatalf("refused after %d requests, within the recheck, with the entry cached", n)
		}
		n++
	}
	if n < 100 {
		t.Errorf("only %d requests in %v", n, entryRecheck/2)
	}
	untilRefused(t, g)
}

// TestEnforceConcurrentChanges runs requests while the policy flips (under
// -race): no request is let through that the final state refuses, and
// once the flips end and the last PUT returned, every request agrees.
func TestEnforceConcurrentChanges(t *testing.T) {
	g, id := newRealGate(t)
	on := edge.Default()
	on.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	offP := edge.Default()
	var stop atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				r := newReq("GET", "/api/v1/items")
				w := &discard{}
				g.gate.ServeHTTP(w, r)
				if w.code != 0 && w.code != 200 && w.code != 404 {
					t.Errorf("status %d", w.code)
					return
				}
			}
		}()
	}
	for i := range 20 {
		var rev int64
		if err := g.d.QueryRow("SELECT policy_revision FROM edges WHERE id = ?", id).Scan(&rev); err != nil {
			t.Fatal(err)
		}
		p := offP
		if i%2 == 0 {
			p = on
		}
		p.Revision = rev
		if _, err := putPolicy(g.linkEnv, id, quoted(`"`+itoa(rev)+`"`), p); err != nil {
			t.Fatalf("flip %d at revision %d: %v", i, rev, err)
		}
		// The PUT has returned: the very next request sees it.
		want := http.StatusNotFound
		if i%2 == 0 {
			want = http.StatusOK
		}
		if got := hit(g, "/api/v1/items"); got != want {
			t.Fatalf("flip %d: %d, want %d right after the PUT", i, got, want)
		}
	}
	stop.Store(true)
	wg.Wait()
}

type discard struct {
	h    http.Header
	code int
}

func (d *discard) Header() http.Header {
	if d.h == nil {
		d.h = http.Header{}
	}
	return d.h
}
func (d *discard) Write(b []byte) (int, error) { return len(b), nil }
func (d *discard) WriteHeader(c int)           { d.code = c }

func newReq(method, path string) *http.Request {
	r, _ := http.NewRequest(method, path, nil)
	r.RemoteAddr = "127.0.0.1:4000"
	r.Header.Set("X-MediaVault-Via", "edge")
	return r
}

func itoa(n int64) string { b, _ := json.Marshal(n); return string(b) }

func hit(g *gateEnv, path string) int {
	w := &discard{}
	g.gate.ServeHTTP(w, newReq("GET", path))
	if w.code == 0 {
		return http.StatusOK
	}
	return w.code
}
