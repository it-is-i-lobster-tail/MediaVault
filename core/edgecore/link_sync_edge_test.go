package edgecore

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// syncRoutes are the three authenticated routes this item added.
func syncRoutes(e *linkEnv, cred string) map[string]answer {
	return map[string]answer{
		"policy":   e.do("GET", "/edge/v1/policy?wait_ms=0", cred, nil),
		"report":   e.do("POST", "/edge/v1/report", cred, validReport()),
		"sessions": e.do("POST", "/edge/v1/sessions/check", cred, map[string]any{"session_ids": []string{db.NewID()}}),
	}
}

// TestSyncRoutesNeedALiveEdge: no credential, a wrong one, a deleted
// edge's and a re-enrolled edge's old credential get a 401 on all three
// routes, and no answer carries a policy or a session verdict.
func TestSyncRoutesNeedALiveEdge(t *testing.T) {
	e := newLinkEnv(t)
	ed, code := e.createEdge()
	r := e.enrol(code)
	for route, a := range syncRoutes(e, r.Credential) {
		if a.status != 200 {
			t.Fatalf("%s with a live credential: %d %s", route, a.status, a.body)
		}
	}
	// A second enrolment code replaces the credential: the old one is dead.
	if _, err := e.svc.CreateEdgeEnrolmentCode(context.Background(), coregen.CreateEdgeEnrolmentCodeRequestObject{EdgeID: ed.ID}); err != nil {
		t.Fatal(err)
	}
	check := func(what, cred string) {
		for route, a := range syncRoutes(e, cred) {
			if a.status != 401 {
				t.Errorf("%s, %s: %d %s", what, route, a.status, a.body)
			}
			for _, leak := range []string{`"policy"`, `"ended"`, `"services"`} {
				if strings.Contains(string(a.body), leak) {
					t.Errorf("%s, %s: the refusal carries %s", what, route, leak)
				}
			}
		}
	}
	check("old credential after a new code", r.Credential)
	check("no credential", "")
	check("a credential of the right shape that nobody holds", strings.Repeat("A", 43))
	check("a credential of the wrong shape", "short")
	// The code made the edge pending again; delete it, and a credential
	// from before (never re-enrolled) is as dead.
	if _, err := e.svc.DeleteEdge(context.Background(), coregen.DeleteEdgeRequestObject{EdgeID: ed.ID}); err != nil {
		t.Logf("delete after a new code: %v", err)
	}
	e2 := newLinkEnv(t)
	ed2, code2 := e2.createEdge()
	r2 := e2.enrol(code2)
	if _, err := e2.svc.DeleteEdge(context.Background(), coregen.DeleteEdgeRequestObject{EdgeID: ed2.ID}); err != nil {
		t.Fatal(err)
	}
	for route, a := range syncRoutes(e2, r2.Credential) {
		if a.status != 401 {
			t.Errorf("deleted edge, %s: %d %s", route, a.status, a.body)
		}
	}
}

// TestEdgesAreIsolated: an edge reads only its own policy and its report
// lands on its own row, whatever the body names; an edge id in a report
// is not a member, so it is refused.
func TestEdgesAreIsolated(t *testing.T) {
	e := newLinkEnv(t)
	ctx := context.Background()
	ra := e.enrol(e.addEdge(edgeA))
	// Only one edge may be live at a time: revoke the first, so the second
	// can exist, then check the first's credential reaches nothing of it.
	if _, err := e.svc.q.RevokeEdge(ctx, edgeA); err != nil {
		t.Fatal(err)
	}
	rb := e.enrol(e.addEdge(edgeB))
	for route, a := range syncRoutes(e, ra.Credential) {
		if a.status != 401 {
			t.Errorf("a revoked edge's credential on %s: %d", route, a.status)
		}
	}
	m := validReport()
	m["edge_id"] = edgeA
	e.problem(e.do("POST", "/edge/v1/report", rb.Credential, m), 400, "invalid_request")
	if a := e.do("POST", "/edge/v1/report", rb.Credential, validReport()); a.status != 200 {
		t.Fatalf("report: %d %s", a.status, a.body)
	}
	var reportedA, reportedB int64
	for id, into := range map[string]*int64{edgeA: &reportedA, edgeB: &reportedB} {
		row, err := e.svc.q.GetEdge(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if row.Report.Valid {
			*into = 1
		}
	}
	if reportedA != 0 || reportedB != 1 {
		t.Fatalf("report stored on A=%d B=%d", reportedA, reportedB)
	}
}

// TestSyncBodiesStrict: malformed, mistyped and oversized bodies are
// refused (4xx, never 5xx), and none of them replaces the stored report.
func TestSyncBodiesStrict(t *testing.T) {
	e := newLinkEnv(t)
	ed, code := e.createEdge()
	r := e.enrol(code)
	raw := func(path, ctype, body string) answer {
		req, _ := http.NewRequest("POST", e.ts.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+r.Credential)
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		resp, err := e.ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var b bytes.Buffer
		_, _ = b.ReadFrom(resp.Body)
		return answer{resp.StatusCode, resp.Header, b.Bytes()}
	}
	good, _ := json.Marshal(validReport())
	if a := raw("/edge/v1/report", "application/json", string(good)); a.status != 200 {
		t.Fatalf("baseline: %d %s", a.status, a.body)
	}
	huge := `{"applied_revision":0,"version":"` + strings.Repeat("v", 2<<20) + `"}`
	for name, c := range map[string][3]string{
		"report not json":       {"/edge/v1/report", "application/json", "{"},
		"report array":          {"/edge/v1/report", "application/json", "[]"},
		"report empty":          {"/edge/v1/report", "application/json", ""},
		"report trailing":       {"/edge/v1/report", "application/json", string(good) + `{}`},
		"report string numbers": {"/edge/v1/report", "application/json", `{"applied_revision":"1","version":"x","tiers":[],"placements":[],"indexes":[],"errors":[]}`},
		"report over the host":  {"/edge/v1/report", "application/json", huge},
		"sessions not json":     {"/edge/v1/sessions/check", "application/json", "{"},
		"sessions extra member": {"/edge/v1/sessions/check", "application/json", `{"session_ids":[],"user":"x"}`},
		"sessions number id":    {"/edge/v1/sessions/check", "application/json", `{"session_ids":[1]}`},
		"sessions upper case":   {"/edge/v1/sessions/check", "application/json", `{"session_ids":["` + strings.ToUpper(db.NewID()) + `"]}`},
		"sessions no body":      {"/edge/v1/sessions/check", "application/json", ""},
	} {
		a := raw(c[0], c[1], c[2])
		if a.status < 400 || a.status >= 500 {
			t.Errorf("%s: %d %.200s", name, a.status, a.body)
		}
	}
	got, err := e.svc.GetEdge(context.Background(), coregen.GetEdgeRequestObject{EdgeID: ed.ID})
	if err != nil {
		t.Fatal(err)
	}
	if st := coregen.Edge(got.(coregen.GetEdge200JSONResponse)).Status; st == nil || len(st.Errors) != 1 || st.Errors[0].Code != "policy_unavailable" {
		t.Fatalf("a refused body changed the stored report: %+v", st)
	}
}

// TestSyncNeverPrintsSecrets: the core's log after enrolment, polls,
// reports, session checks and refusals holds neither the credential nor
// the ticket key, and a refused body's bytes (fabricated, >= 0x80) are
// echoed neither in the answer nor in the log.
func TestSyncNeverPrintsSecrets(t *testing.T) {
	e := newLinkEnv(t)
	ed, code := e.createEdge()
	r := e.enrol(code)
	needle := []byte("\x80\xfe\x81\xfdneedle\x90\x91")
	for route, a := range syncRoutes(e, r.Credential) {
		if a.status != 200 {
			t.Fatalf("%s: %d", route, a.status)
		}
	}
	m := validReport()
	m["version"] = string(needle)
	a1 := e.do("POST", "/edge/v1/report", r.Credential, m)
	m = validReport()
	m["errors"] = []any{map[string]any{"at": 1, "code": string(needle)}}
	a2 := e.do("POST", "/edge/v1/report", r.Credential, m)
	a3 := e.do("POST", "/edge/v1/sessions/check", r.Credential, map[string]any{"session_ids": []string{string(needle)}})
	e.do("GET", "/edge/v1/policy?wait_ms=0", string(needle), nil)
	if _, err := e.svc.DeleteEdge(context.Background(), coregen.DeleteEdgeRequestObject{EdgeID: ed.ID}); err != nil {
		t.Fatal(err)
	}
	e.do("GET", "/edge/v1/policy?wait_ms=0", r.Credential, nil)

	cred, _ := base64.RawURLEncoding.DecodeString(r.Credential)
	key, _ := base64.RawURLEncoding.DecodeString(r.TicketKey)
	needles := [][]byte{cred, key, []byte(r.Credential), []byte(r.TicketKey)}
	secrettest.NeverPrinted(t, "core log", e.logs.String(), needles...)
	for _, a := range []answer{a1, a2, a3} {
		if a.status != 400 {
			t.Errorf("a body with text where codes go: %d", a.status)
		}
		secrettest.NeverPrinted(t, "answer", string(a.body), append(needles, needle)...)
	}
	secrettest.NeverPrinted(t, "core log", e.logs.String(), needle)
}

// TestPollsNeverMissAChange: while an edge follows its ETag in a loop,
// every policy revision an admin writes in a burst is seen at the end
// (a change between a poll's reads and its wait still wakes it).
func TestPollsNeverMissAChange(t *testing.T) {
	e := newLinkEnv(t)
	ed, code := e.createEdge()
	r := e.enrol(code)
	const last = 25
	seen := make(chan int64, 1)
	go func() {
		tag := `"0.7"`
		for {
			a := e.poll(r.Credential, tag, 30000)
			if a.status == 200 {
				var p policyState
				if json.Unmarshal(a.body, &p) != nil {
					seen <- -1
					return
				}
				tag = a.header.Get("ETag")
				if p.Policy.Revision == last {
					seen <- last
					return
				}
			} else if a.status != 304 {
				seen <- -2
				return
			}
		}
	}()
	time.Sleep(100 * time.Millisecond)
	for i := 0; i < last; i++ {
		pol := edge.Default()
		pol.Revision = int64(i)
		pol.Hot.MaxBytes = int64(i + 1)
		if _, err := putPolicy(e, ed.ID, quoted(strconv.Quote(strconv.Itoa(i))), pol); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case got := <-seen:
		if got != last {
			t.Fatalf("the follower ended on %d", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the follower never saw the last revision (a wake-up was missed)")
	}
}

// TestManyWaitingPollsLeaveNothing: of 150 polls from one edge at most
// maxWaitingPolls wait (and end with the wake-up), the rest are 429, with
// clients that give up besides; afterwards the goroutines are back where
// they began.
func TestManyWaitingPollsLeaveNothing(t *testing.T) {
	e := newLinkEnv(t)
	ed, code := e.createEdge()
	r := e.enrol(code)
	e.ts.Client().CloseIdleConnections()
	time.Sleep(100 * time.Millisecond)
	before := runtime.NumGoroutine()

	const n = 150
	var wg sync.WaitGroup
	statuses := make(chan int, 2*n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); statuses <- e.poll(r.Credential, `"0.7"`, 30000).status }()
	}
	// Half as many give up: the client's context ends the wait.
	for i := 0; i < n/2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
			defer cancel()
			req, _ := http.NewRequestWithContext(ctx, "GET", e.ts.URL+"/edge/v1/policy?wait_ms=30000", nil)
			req.Header.Set("Authorization", "Bearer "+r.Credential)
			req.Header.Set("If-None-Match", `"0.7"`)
			if resp, err := e.ts.Client().Do(req); err == nil {
				resp.Body.Close()
			}
		}()
	}
	time.Sleep(time.Second)
	pol := edge.Default()
	pol.Hot.MaxBytes = 5
	start := time.Now()
	if _, err := putPolicy(e, ed.ID, quoted(`"0"`), pol); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	close(statuses)
	woken := 0
	for s := range statuses {
		switch s {
		case 200:
			woken++
		case 429: // over maxWaitingPolls
		default:
			t.Fatalf("a poll answered %d", s)
		}
	}
	if woken > maxWaitingPolls {
		t.Fatalf("%d polls waited, the cap is %d", woken, maxWaitingPolls)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("150 polls took %v to end", took)
	}
	e.ts.Client().CloseIdleConnections()
	for i := 0; ; i++ {
		runtime.GC()
		if now := runtime.NumGoroutine(); now <= before+5 {
			break
		} else if i > 100 {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines: %d before, %d after\n%s", before, now, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestEndWaitsReleasesEveryPoll: at shutdown every waiting poll (as many
// as the cap lets wait) answers at once. EndWaits comes only once the
// cap's polls hold their slots and every other poll has had its 429: a
// poll sent after EndWaits answers 304 without waiting, so one that was
// merely slow to start would count as released.
func TestEndWaitsReleasesEveryPoll(t *testing.T) {
	e := newLinkEnv(t)
	r := e.enrol(e.addEdge(edgeA))
	const n = 100
	var wg sync.WaitGroup
	var released, refused atomic.Int32
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			switch a := e.poll(r.Credential, `"0.7"`, 30000); a.status {
			case 304:
				released.Add(1)
			case 429: // over maxWaitingPolls
				refused.Add(1)
			default:
				t.Errorf("a poll ended with %d", a.status)
			}
		}()
	}
	for deadline := time.Now().Add(20 * time.Second); e.svc.waitingPolls() != maxWaitingPolls || refused.Load() != n-maxWaitingPolls; {
		if time.Now().After(deadline) {
			t.Fatalf("%d polls waiting and %d refused, want %d and %d", e.svc.waitingPolls(), refused.Load(), maxWaitingPolls, n-maxWaitingPolls)
		}
		runtime.Gosched()
		time.Sleep(time.Millisecond)
	}
	if got := released.Load(); got != 0 {
		t.Fatalf("%d polls answered before EndWaits", got)
	}
	start := time.Now()
	e.svc.EndWaits()
	wg.Wait()
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("%d polls took %v to end", n, took)
	}
	if got, no := released.Load(), refused.Load(); got != maxWaitingPolls || no != n-maxWaitingPolls {
		t.Fatalf("%d waiting polls released and %d refused, want %d and %d", got, no, maxWaitingPolls, n-maxWaitingPolls)
	}
}

// waitingPolls is how many policy polls hold a waiting slot, every edge
// together.
func (s *Service) waitingPolls() int {
	s.pollMu.Lock()
	defer s.pollMu.Unlock()
	total := 0
	for _, c := range s.polling {
		total += c
	}
	return total
}
