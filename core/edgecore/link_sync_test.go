package edgecore

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// poll is one policy request: tag is If-None-Match ("" for none).
func (e *linkEnv) poll(cred, tag string, waitMS int) answer {
	e.t.Helper()
	req, _ := http.NewRequest("GET", e.ts.URL+"/edge/v1/policy?wait_ms="+strconv.Itoa(waitMS), nil)
	req.Header.Set("Authorization", "Bearer "+cred)
	if tag != "" {
		req.Header.Set("If-None-Match", tag)
	}
	resp, err := e.ts.Client().Do(req)
	if err != nil {
		e.t.Error(err)
		return answer{}
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return answer{resp.StatusCode, resp.Header, b}
}

type policyState struct {
	Policy         edge.Policy `json:"policy"`
	AccessRevision int64       `json:"access_revision"`
	CoreTime       int64       `json:"core_time"`
}

func (e *linkEnv) policyOf(a answer) policyState {
	e.t.Helper()
	var p policyState
	if a.status != 200 || json.Unmarshal(a.body, &p) != nil {
		e.t.Fatalf("policy: %d %s", a.status, a.body)
	}
	return p
}

// pollAsync starts a 30 s poll and returns its answer and how long it
// took.
func (e *linkEnv) pollAsync(cred, tag string) func() (answer, time.Duration) {
	ch := make(chan answer, 1)
	start := time.Now()
	go func() { ch <- e.poll(cred, tag, 30000) }()
	return func() (answer, time.Duration) {
		select {
		case a := <-ch:
			return a, time.Since(start)
		case <-time.After(40 * time.Second):
			e.t.Fatal("the poll did not end")
			return answer{}, 0
		}
	}
}

// TestPolicyLongPoll: wait 0 answers at once with the pair as ETag and
// the core's time in the body and a header; a poll naming the current
// pair answers 304, with the core's time, only after its wait; a policy
// PUT ends a waiting poll within a second with the new revision.
func TestPolicyLongPoll(t *testing.T) {
	e := newLinkEnv(t)
	ed, code := e.createEdge()
	r := e.enrol(code)

	a := e.poll(r.Credential, "", 0)
	p := e.policyOf(a)
	coreTime := strconv.FormatInt(e.now.UnixMilli(), 10)
	if a.header.Get("ETag") != `"0.7"` || p.AccessRevision != 7 || p.CoreTime != e.now.UnixMilli() ||
		a.header.Get("MediaVault-Core-Time") != coreTime || p.Policy.Available(edge.Video) {
		t.Fatalf("first answer: %v %+v", a.header, p)
	}
	if got := e.poll(r.Credential, `"9.7"`, 0); got.status != 200 {
		t.Fatalf("a stale tag: %d", got.status)
	}

	start := time.Now()
	nm := e.poll(r.Credential, `"0.7"`, 300)
	if nm.status != 304 || time.Since(start) < 300*time.Millisecond || nm.header.Get("MediaVault-Core-Time") != coreTime || nm.header.Get("ETag") != `"0.7"` {
		t.Fatalf("unchanged: %d after %v, %v", nm.status, time.Since(start), nm.header)
	}

	done := e.pollAsync(r.Credential, `"0.7"`)
	time.Sleep(200 * time.Millisecond)
	pol := edge.Default()
	pol.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	put := time.Now()
	if _, err := putPolicy(e, ed.ID, quoted(`"0"`), pol); err != nil {
		t.Fatal(err)
	}
	a, _ = done()
	if since := time.Since(put); since > time.Second {
		t.Errorf("the PUT reached the poll after %v", since)
	}
	if p := e.policyOf(a); p.Policy.Revision != 1 || !p.Policy.Available(edge.Video) || a.header.Get("ETag") != `"1.7"` {
		t.Fatalf("after the PUT: %v %+v", a.header, p)
	}
	e.problem(e.poll(r.Credential, "", 30001), 400, "invalid_request")
	e.problem(e.poll(r.Credential, "", -1), 400, "invalid_request")
}

// TestRevokedEdgeEndsItsPoll: deleting the edge, or a new enrolment
// code, ends a waiting poll with 401.
func TestRevokedEdgeEndsItsPoll(t *testing.T) {
	for _, how := range []string{"delete", "new code"} {
		t.Run(how, func(t *testing.T) {
			e := newLinkEnv(t)
			ed, code := e.createEdge()
			r := e.enrol(code)
			done := e.pollAsync(r.Credential, `"0.7"`)
			time.Sleep(200 * time.Millisecond)
			var err error
			if how == "delete" {
				_, err = e.svc.DeleteEdge(context.Background(), coregen.DeleteEdgeRequestObject{EdgeID: ed.ID})
			} else {
				_, err = e.svc.CreateEdgeEnrolmentCode(context.Background(), coregen.CreateEdgeEnrolmentCodeRequestObject{EdgeID: ed.ID})
			}
			if err != nil {
				t.Fatal(err)
			}
			a, took := done()
			e.problem(a, 401, "edge_revoked")
			if took > 2*time.Second {
				t.Errorf("the poll ended after %v", took)
			}
		})
	}
}

// accessEnv is a link on the real access revision, wired as the server
// wires it.
func accessEnv(t *testing.T) (*linkEnv, *access.Service) {
	t.Helper()
	var a *access.Service
	e := newLinkEnv(t, func(d *Deps) {
		a = access.New(d.DB, nil, nil)
		d.Access = a
	})
	a.OnChange(func(context.Context, access.Change) { e.svc.AccessChanged() })
	return e, a
}

func exec(t *testing.T, d *sql.DB, q string, args ...any) {
	t.Helper()
	if err := db.Tx(context.Background(), d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), q, args...)
		return err
	}); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// TestShareRevokedWakesThePoll: revoking a share ends a waiting poll
// within a second, with the new access revision.
func TestShareRevokedWakesThePoll(t *testing.T) {
	e, a := accessEnv(t)
	ctx := context.Background()
	owner, viewer, lib := db.NewID(), db.NewID(), db.NewID()
	for _, u := range []string{owner, viewer} {
		exec(t, e.d, `INSERT INTO users (id, display_name, created_at, updated_at) VALUES (?, ?, 1, 1)`, u, "u")
	}
	exec(t, e.d, `INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id) VALUES (?, ?, 'movies', 1, 1, ?)`, lib, lib, owner)
	sh, err := a.Share(ctx, access.Actor{UserID: owner}, access.ShareInput{Kind: access.KindLibrary, ResourceID: lib, GranteeID: viewer, Action: access.View})
	if err != nil {
		t.Fatal(err)
	}
	_, code := e.createEdge()
	r := e.enrol(code)
	first := e.poll(r.Credential, "", 0)
	before := e.policyOf(first).AccessRevision

	done := e.pollAsync(r.Credential, first.header.Get("ETag"))
	time.Sleep(200 * time.Millisecond)
	revoked := time.Now()
	if err := a.Revoke(ctx, access.Actor{UserID: owner}, sh.ID); err != nil {
		t.Fatal(err)
	}
	ans, _ := done()
	if since := time.Since(revoked); since > time.Second {
		t.Errorf("the revocation reached the poll after %v", since)
	}
	if got := e.policyOf(ans).AccessRevision; got != before+1 || ans.header.Get("ETag") != fmt.Sprintf(`"0.%d"`, before+1) {
		t.Fatalf("after revoking: revision %d (before %d), ETag %s", got, before, ans.header.Get("ETag"))
	}
}

// TestUnhookedBumpEndsThePoll: a revision moved by a write that wakes
// nobody here (another process, core/auth disabling a user) still ends
// the wait at the next recheck: every answer reads the database.
func TestUnhookedBumpEndsThePoll(t *testing.T) {
	e, _ := accessEnv(t)
	_, code := e.createEdge()
	r := e.enrol(code)
	first := e.poll(r.Credential, "", 0)
	done := e.pollAsync(r.Credential, first.header.Get("ETag"))
	time.Sleep(200 * time.Millisecond)
	bumped := time.Now()
	if err := db.Tx(context.Background(), e.d, func(tx *sql.Tx) error { _, err := access.Bump(context.Background(), tx); return err }); err != nil {
		t.Fatal(err)
	}
	ans, _ := done()
	if since := time.Since(bumped); since > 2*policyRecheck {
		t.Errorf("the bump reached the poll after %v", since)
	}
	if got := e.policyOf(ans).AccessRevision; got != e.policyOf(first).AccessRevision+1 {
		t.Fatalf("after the bump: %d", got)
	}
}

func validReport() map[string]any {
	return map[string]any{
		"applied_revision": 3, "clock_offset_ms": 4500, "version": "edge 1.2",
		"tiers":      []any{map[string]any{"service": "video", "tier": "hot", "bytes": 10, "objects": 1, "hits": 0, "misses": 0, "evictions": 0}},
		"placements": []any{}, "indexes": []any{},
		"errors": []any{map[string]any{"at": 5, "code": "policy_unavailable"}},
	}
}

// TestReportStoredAndShown: a report is stored on the edge's row and is
// the admin API's status, clock offset included; the answer carries the
// access revision. A report over the cap is 413 and one with text where
// codes go is 400; neither is stored.
func TestReportStoredAndShown(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ed, code := e.createEdge()
	r := e.enrol(code)
	e.now = e.now.Add(time.Minute)
	a := e.do("POST", "/edge/v1/report", r.Credential, validReport())
	var ans struct {
		AccessRevision int64 `json:"access_revision"`
	}
	if a.status != 200 || json.Unmarshal(a.body, &ans) != nil || ans.AccessRevision != 7 {
		t.Fatalf("report: %d %s", a.status, a.body)
	}
	got, err := e.svc.GetEdge(ctx, coregen.GetEdgeRequestObject{EdgeID: ed.ID})
	if err != nil {
		t.Fatal(err)
	}
	g := coregen.Edge(got.(coregen.GetEdge200JSONResponse))
	st := g.Status
	if st == nil || st.ReportedAt != e.now.UnixMilli() || st.ClockOffsetMs == nil || *st.ClockOffsetMs != 4500 ||
		len(st.Services) != 1 || st.Services[0].Bytes != 10 || len(st.Errors) != 1 || st.Errors[0].Code != "policy_unavailable" {
		t.Fatalf("status: %+v", st)
	}
	if g.AppliedRevision == nil || *g.AppliedRevision != 3 || g.Version == nil || *g.Version != "edge 1.2" || g.LastSeenAt == nil || *g.LastSeenAt != e.now.UnixMilli() {
		t.Fatalf("row: %+v", g)
	}

	big := validReport()
	ps := make([]any, edge.MaxPlacements)
	for i := range ps {
		ps[i] = map[string]any{"id": edgeA, "desired": 1, "held": 1, "failed": 1, "desired_bytes": 1, "held_bytes": 1}
	}
	big["placements"] = ps
	errs := make([]any, 20)
	for i := range errs {
		errs[i] = map[string]any{"at": 1, "code": strings.Repeat("x", 64)}
	}
	big["errors"] = errs
	big["version"] = strings.Repeat("v", 64)
	// Stays under the cap: the largest report the spec allows is stored.
	if a := e.do("POST", "/edge/v1/report", r.Credential, big); a.status != 200 {
		t.Fatalf("largest legal report: %d %s", a.status, a.body)
	}
	// More placements than the spec allows, past the cap: 413 before
	// anything is read further; a few more than allowed: 400.
	over := make([]any, 4000)
	for i := range over {
		over[i] = ps[0]
	}
	big["placements"] = over
	e.problem(e.do("POST", "/edge/v1/report", r.Credential, big), 413, "body_too_large")
	big["placements"] = over[:edge.MaxPlacements+1]
	e.problem(e.do("POST", "/edge/v1/report", r.Credential, big), 400, "invalid_request")

	for name, change := range map[string]func(m map[string]any){
		"error text": func(m map[string]any) { m["errors"] = []any{map[string]any{"at": 1, "code": "Film Title.mkv"}} },
		"service": func(m map[string]any) {
			m["tiers"] = []any{map[string]any{"service": "web", "tier": "hot", "bytes": 1, "objects": 0, "hits": 0, "misses": 0, "evictions": 0}}
		},
		"version": func(m map[string]any) { m["version"] = "a\nb" },
		"unknown": func(m map[string]any) { m["title"] = "x" },
	} {
		m := validReport()
		change(m)
		if a := e.do("POST", "/edge/v1/report", r.Credential, m); a.status != 400 {
			t.Errorf("%s: %d %s", name, a.status, a.body)
		}
	}
	got, _ = e.svc.GetEdge(ctx, coregen.GetEdgeRequestObject{EdgeID: ed.ID})
	if g := coregen.Edge(got.(coregen.GetEdge200JSONResponse)); len(g.Status.Placements) != edge.MaxPlacements {
		t.Fatalf("a refused report replaced the stored one: %d placements", len(g.Status.Placements))
	}
}

// liveSessions is core/auth's SessionActive over a fixed set.
type liveSessions struct {
	mu   sync.Mutex
	live map[string]bool
	asks int
}

func (l *liveSessions) SessionActive(_ context.Context, id string) (bool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asks++
	return l.live[id], nil
}

// TestSessionsCheck: ended and never-existing sessions read ended, live
// ones not; at most 1000 ids, UUIDs only; the answer carries the access
// revision.
func TestSessionsCheck(t *testing.T) {
	live, out, never := db.NewID(), db.NewID(), db.NewID()
	ls := &liveSessions{live: map[string]bool{live: true}}
	e := newLinkEnv(t, func(d *Deps) { d.Sessions = ls })
	r := e.enrol(e.addEdge(edgeA))
	a := e.do("POST", "/edge/v1/sessions/check", r.Credential, map[string]any{"session_ids": []string{live, out, never, out}})
	var ans struct {
		Ended          []string `json:"ended"`
		AccessRevision int64    `json:"access_revision"`
	}
	if a.status != 200 || json.Unmarshal(a.body, &ans) != nil {
		t.Fatalf("check: %d %s", a.status, a.body)
	}
	if !slices.Equal(ans.Ended, []string{out, never}) || ans.AccessRevision != 7 {
		t.Fatalf("check: %+v", ans)
	}
	if a := e.do("POST", "/edge/v1/sessions/check", r.Credential, map[string]any{"session_ids": []string{}}); a.status != 200 || !strings.Contains(string(a.body), `"ended":[]`) {
		t.Fatalf("empty check: %d %s", a.status, a.body)
	}
	ids := make([]string, maxSessionCheck+1)
	for i := range ids {
		ids[i] = db.NewID()
	}
	e.problem(e.do("POST", "/edge/v1/sessions/check", r.Credential, map[string]any{"session_ids": ids}), 400, "invalid_request")
	e.problem(e.do("POST", "/edge/v1/sessions/check", r.Credential, map[string]any{"session_ids": []string{"not a session"}}), 400, "invalid_request")
	if a := e.do("POST", "/edge/v1/sessions/check", r.Credential, map[string]any{"session_ids": ids[:maxSessionCheck]}); a.status != 200 {
		t.Fatalf("1000 ids: %d", a.status)
	}

	// Without a session checker every session reads ended.
	e2 := newLinkEnv(t)
	r2 := e2.enrol(e2.addEdge(edgeA))
	if a := e2.do("POST", "/edge/v1/sessions/check", r2.Credential, map[string]any{"session_ids": []string{live}}); a.status != 200 || !strings.Contains(string(a.body), live) {
		t.Fatalf("no checker: %d %s", a.status, a.body)
	}
}

// TestEndWaits: at shutdown a waiting poll answers 304 at once, and a
// later one does not wait, so the listener's graceful stop is not held.
func TestEndWaits(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	done := e.pollAsync(r.Credential, `"0.7"`)
	time.Sleep(200 * time.Millisecond)
	e.svc.EndWaits()
	if a, took := done(); a.status != 304 || took > 2*time.Second {
		t.Fatalf("the waiting poll: %d after %v", a.status, took)
	}
	start := time.Now()
	if a := e.poll(r.Credential, `"0.7"`, 30000); a.status != 304 || time.Since(start) > time.Second {
		t.Fatalf("a later poll: %d after %v", a.status, time.Since(start))
	}
}

// TestReportNeedsItsRequiredMembers: the spec requires applied_revision,
// version, tiers, placements, indexes and errors; a body without them
// (null, {}), or one not sent as application/json, is refused and does
// not replace the stored report. The session check likewise needs its
// session_ids and JSON.
func TestReportNeedsItsRequiredMembers(t *testing.T) {
	e := newLinkEnv(t)
	ed, code := e.createEdge()
	r := e.enrol(code)
	e.do("POST", "/edge/v1/report", r.Credential, validReport())
	good, _ := json.Marshal(validReport())
	send := func(path, ctype, body string) int {
		req, _ := http.NewRequest("POST", e.ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+r.Credential)
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	for _, c := range [][2]string{
		{"application/json", `null`}, {"application/json", `{}`}, {"application/json", `{"version":"x"}`},
		{"text/plain", string(good)}, {"", string(good)}, {"application/jsonx", string(good)},
	} {
		status := send("/edge/v1/report", c[0], c[1])
		got, _ := e.svc.GetEdge(context.Background(), coregen.GetEdgeRequestObject{EdgeID: ed.ID})
		g := coregen.Edge(got.(coregen.GetEdge200JSONResponse))
		if status != 400 || g.Status == nil || len(g.Status.Errors) != 1 {
			t.Errorf("%q %s: %d, stored %+v", c[0], c[1], status, g.Status)
		}
	}
	if s := send("/edge/v1/report", "application/json; charset=utf-8", string(good)); s != 200 {
		t.Errorf("JSON with a charset: %d", s)
	}
	for _, c := range [][2]string{
		{"application/json", `{"session_ids":null}`}, {"application/json", `{}`}, {"text/plain", `{"session_ids":[]}`},
	} {
		if s := send("/edge/v1/sessions/check", c[0], c[1]); s != 400 {
			t.Errorf("session check %q %s: %d", c[0], c[1], s)
		}
	}
}

// TestWaitingPollsAreCapped: an edge has at most maxWaitingPolls polls
// waiting; one more that would wait is 429 with Retry-After, one that
// need not wait (a changed tag, wait 0) still answers, and a freed slot
// is taken again.
func TestWaitingPollsAreCapped(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	var waits []func() (answer, time.Duration)
	for range maxWaitingPolls {
		waits = append(waits, e.pollAsync(r.Credential, `"0.7"`))
	}
	time.Sleep(300 * time.Millisecond)
	a := e.poll(r.Credential, `"0.7"`, 30000)
	e.problem(a, 429, "rate_limited")
	if a.header.Get("Retry-After") == "" {
		t.Error("429 without Retry-After")
	}
	if a := e.poll(r.Credential, "", 30000); a.status != 200 {
		t.Errorf("a poll that need not wait: %d", a.status)
	}
	if a := e.poll(r.Credential, `"0.7"`, 0); a.status != 304 {
		t.Errorf("wait 0: %d", a.status)
	}
	e.svc.EndWaits()
	for _, w := range waits {
		if a, _ := w(); a.status != 304 {
			t.Errorf("a capped waiter: %d", a.status)
		}
	}
	e.svc.ending.Store(false)
	done := e.pollAsync(r.Credential, `"0.7"`)
	time.Sleep(200 * time.Millisecond)
	e.svc.EndWaits()
	if a, _ := done(); a.status != 304 {
		t.Errorf("after the slots were freed: %d", a.status)
	}
}

// TestReportErrorsAreCodesOnly: an error entry with anything beside at
// and code is refused whole, and what the admin API serves of errors is
// at and code alone.
func TestReportErrorsAreCodesOnly(t *testing.T) {
	e := newLinkEnv(t)
	ed, code := e.createEdge()
	r := e.enrol(code)
	m := validReport()
	m["errors"] = []any{map[string]any{"at": 1, "code": "policy_invalid", "message": "Film Title.mkv"}}
	e.problem(e.do("POST", "/edge/v1/report", r.Credential, m), 400, "invalid_request")
	m["errors"] = []any{map[string]any{"at": 1, "code": "policy_invalid", "object_id": edgeA}}
	e.problem(e.do("POST", "/edge/v1/report", r.Credential, m), 400, "invalid_request")
	if a := e.do("POST", "/edge/v1/report", r.Credential, validReport()); a.status != 200 {
		t.Fatalf("report: %d %s", a.status, a.body)
	}
	got, err := e.svc.GetEdge(context.Background(), coregen.GetEdgeRequestObject{EdgeID: ed.ID})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(coregen.Edge(got.(coregen.GetEdge200JSONResponse)).Status.Errors)
	var errs []map[string]any
	if json.Unmarshal(b, &errs) != nil || len(errs) != 1 || len(errs[0]) != 2 || errs[0]["code"] == nil || errs[0]["at"] == nil {
		t.Fatalf("served errors %s", b)
	}
}
