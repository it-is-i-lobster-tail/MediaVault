package edgenode

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

func (n *node) applied() edge.Policy {
	n.pmu.Lock()
	defer n.pmu.Unlock()
	return n.sy.policy
}

// appliedRevision is the revision the edge counts applied: in effect and
// acted on, its purge counter saved.
func (n *node) appliedRevision() int64 {
	n.pmu.Lock()
	defer n.pmu.Unlock()
	return n.sy.applied
}

func (n *node) errorCodes() []string {
	n.pmu.Lock()
	defer n.pmu.Unlock()
	var out []string
	for _, e := range n.sy.errs {
		out = append(out, e.Code)
	}
	return out
}

// run starts f on n in the background until the test's cleanup, and
// returns a stop that waits for it.
func run(t *testing.T, f func(context.Context)) (stop func(), done <-chan struct{}) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan struct{})
	go func() { defer close(ch); f(ctx) }()
	stop = func() { cancel(); <-ch }
	t.Cleanup(stop)
	return stop, ch
}

// put stores p on the core as the edge's next policy.
func (c *testCore) put(t *testing.T, edgeID string, p edge.Policy) {
	t.Helper()
	ctx := context.Background()
	g, err := c.svc.GetEdgePolicyAdmin(ctx, coregen.GetEdgePolicyAdminRequestObject{EdgeID: edgeID})
	if err != nil {
		t.Fatal(err)
	}
	cur := g.(coregen.GetEdgePolicyAdmin200JSONResponse)
	p.Revision = cur.Body.Revision
	b, _ := json.Marshal(p)
	var body coregen.EdgePolicy
	if err := json.Unmarshal(b, &body); err != nil {
		t.Fatal(err)
	}
	if _, err := c.svc.PutEdgePolicy(ctx, coregen.PutEdgePolicyRequestObject{
		EdgeID: edgeID, Params: coregen.PutEdgePolicyParams{IfMatch: cur.Headers.ETag}, Body: &body,
	}); err != nil {
		t.Fatal(err)
	}
}

func (c *testCore) setHook(h func(http.ResponseWriter, *http.Request) bool) { c.hook.Store(&h) }

func waitFor(t *testing.T, d time.Duration, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(d); !ok(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within %v", what, d)
		}
	}
}

func (n *node) hotLimit() int64 {
	n.tiers.hot.mu.Lock()
	defer n.tiers.hot.mu.Unlock()
	return n.tiers.hot.global
}

func (n *node) coldLimit() int64 {
	n.tiers.cold.mu.Lock()
	defer n.tiers.cold.mu.Unlock()
	return n.tiers.cold.max
}

// TestPolicySyncAndRestart: without policy.json every service is off; an
// admin's PUT is applied within 2 s, saved first to a 0600 policy.json,
// with its purge counter in edge.json; a restart with the core down
// applies the saved policy and keeps it through failed polls; without
// the file a restart has every service off.
func TestPolicySyncAndRestart(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	logs := &logBuffer{}
	n := mustStart(t, d.environ(core), logs)
	if p := n.applied(); p.Revision != 0 || p.Available(edge.Video) || n.hotLimit() != 0 || n.coldLimit() != 0 {
		t.Fatalf("a new edge applies %+v", p)
	}
	stop, _ := run(t, n.syncPolicy)
	time.Sleep(300 * time.Millisecond) // the first poll has answered and waits

	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	p.Hot.MaxBytes, p.Cold.MaxBytes, p.PurgeSeq = 1000, 2000, 3
	put := time.Now()
	core.put(t, n.st.edgeID, p)
	// Applied, not just in effect: the purge counter is saved by then.
	waitFor(t, 2*time.Second, "the PUT applied", func() bool { return n.appliedRevision() == 1 })
	t.Logf("applied after %v", time.Since(put))
	if !n.applied().Available(edge.Video) || n.hotLimit() != 1000 || n.coldLimit() != 2000 {
		t.Fatalf("applied %+v, hot %d, cold %d", n.applied(), n.hotLimit(), n.coldLimit())
	}
	pf := filepath.Join(d.base, "data", policyFile)
	st, err := os.Stat(pf)
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("policy.json: %v %v", st, err)
	}
	if b, _ := os.ReadFile(pf); func() bool { q, err := edge.DecodePolicy(b); return err != nil || q.Revision != 1 }() {
		t.Fatalf("policy.json holds %s", b)
	}
	var disk struct {
		PurgeSeq int64 `json:"purge_seq"`
	}
	if b, _ := os.ReadFile(filepath.Join(d.base, "data", stateFile)); json.Unmarshal(b, &disk) != nil || disk.PurgeSeq != 3 {
		t.Fatalf("edge.json purge_seq %d", disk.PurgeSeq)
	}
	stop()
	n.close()

	core.ts.Close()
	n2 := mustStart(t, d.environ(core), logs)
	if p := n2.applied(); p.Revision != 1 || !p.Available(edge.Video) || n2.hotLimit() != 1000 {
		t.Fatalf("after a restart with the core down: %+v", p)
	}
	stop2, _ := run(t, n2.syncPolicy)
	waitFor(t, 3*time.Second, "a failed poll", func() bool { return strings.Contains(strings.Join(n2.errorCodes(), " "), "policy_unavailable") })
	stop2()
	if p := n2.applied(); p.Revision != 1 || !p.Available(edge.Video) {
		t.Fatalf("a failed poll changed the policy: %+v", p)
	}
	n2.close()

	if err := os.Remove(pf); err != nil {
		t.Fatal(err)
	}
	n3 := mustStart(t, d.environ(core), logs)
	if p := n3.applied(); p.Revision != 0 || p.Available(edge.Video) || n3.hotLimit() != 0 || n3.coldLimit() != 0 {
		t.Fatalf("without policy.json: %+v", p)
	}
}

// TestInvalidPolicyNotApplied: a policy that does not validate is not
// applied or saved; it is reported as an error, the poll then waits on
// its tag, and the clock offset comes from the core's time.
func TestInvalidPolicyNotApplied(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	var polls, reports atomic.Int32
	var mu sync.Mutex
	var report []byte
	core.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		ahead := strconv.FormatInt(time.Now().UnixMilli()-5000, 10) // the core's clock 5 s behind
		switch r.URL.Path {
		case "/edge/v1/policy":
			polls.Add(1)
			w.Header().Set("MediaVault-Core-Time", ahead)
			w.Header().Set("ETag", `"5.1"`)
			if r.Header.Get("If-None-Match") == `"5.1"` {
				time.Sleep(50 * time.Millisecond)
				w.WriteHeader(http.StatusNotModified)
				return true
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"policy":{"revision":5,"services":{"video":{"mode":"sometimes"}},"hot":{"max_bytes":1},"cold":{"max_bytes":1},"placements":[],"purge_seq":0},"access_revision":1,"core_time":`+ahead+`}`)
			return true
		case "/edge/v1/report":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			report = b
			mu.Unlock()
			reports.Add(1)
			r.Body = io.NopCloser(bytes.NewReader(b))
		}
		return false
	})
	stop, _ := run(t, n.syncPolicy)
	waitFor(t, 4*time.Second, "polls after the invalid one", func() bool { return polls.Load() >= 3 })
	stop()
	if p := n.applied(); p.Revision != 0 || p.Available(edge.Video) {
		t.Fatalf("an invalid policy was applied: %+v", p)
	}
	if codes := n.errorCodes(); len(codes) != 1 || codes[0] != "policy_invalid" {
		t.Fatalf("errors %v", codes)
	}
	if _, err := os.Stat(filepath.Join(d.base, "data", policyFile)); !os.IsNotExist(err) {
		t.Fatalf("an invalid policy was saved: %v", err)
	}
	if err := n.report(context.Background()); err != nil {
		t.Fatal(err)
	}
	var got struct {
		AppliedRevision int64  `json:"applied_revision"`
		ClockOffsetMs   *int64 `json:"clock_offset_ms"`
		Errors          []struct {
			Code string `json:"code"`
		} `json:"errors"`
	}
	mu.Lock()
	if err := json.Unmarshal(report, &got); err != nil {
		t.Fatal(err)
	}
	mu.Unlock()
	if got.AppliedRevision != 0 || got.ClockOffsetMs == nil || *got.ClockOffsetMs < 4000 || *got.ClockOffsetMs > 6000 ||
		len(got.Errors) != 1 || got.Errors[0].Code != "policy_invalid" {
		t.Fatalf("report %s", report)
	}
	e, err := core.svc.GetEdge(context.Background(), coregen.GetEdgeRequestObject{EdgeID: n.st.edgeID})
	if err != nil {
		t.Fatal(err)
	}
	if st := coregen.Edge(e.(coregen.GetEdge200JSONResponse)).Status; st == nil || st.ClockOffsetMs == nil || len(st.Errors) != 1 {
		t.Fatalf("the core shows %+v", st)
	}
}

// TestReportsEveryInterval: reports go out at the interval (shortened
// here) and soon after a policy is applied, and the core shows the
// applied revision.
func TestReportsEveryInterval(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	var reports atomic.Int32
	core.setHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/edge/v1/report" {
			reports.Add(1)
		}
		return false
	})
	n.reportEvery = 100 * time.Millisecond
	stop, _ := run(t, n.sendReports)
	waitFor(t, 2*time.Second, "three reports", func() bool { return reports.Load() >= 3 })
	stop()

	n.reportEvery = time.Hour // only the one after the policy
	run(t, n.sendReports)
	run(t, n.syncPolicy)
	time.Sleep(300 * time.Millisecond)
	p := edge.Default()
	p.Services.Music = &edge.ServicePolicy{Mode: edge.ModePass}
	core.put(t, n.st.edgeID, p)
	waitFor(t, 2*time.Second, "the applied revision shown", func() bool {
		e, err := core.svc.GetEdge(context.Background(), coregen.GetEdgeRequestObject{EdgeID: n.st.edgeID})
		if err != nil {
			t.Fatal(err)
		}
		g := coregen.Edge(e.(coregen.GetEdge200JSONResponse))
		return g.AppliedRevision != nil && *g.AppliedRevision == 1 && g.Status != nil && g.Version != nil && *g.Version == "test"
	})
}

// TestRefusedCredentialStopsSync: once the core refuses the credential
// both loops stop, and the log says once, without the credential, that
// the edge must be re-enrolled.
func TestRefusedCredentialStopsSync(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	logs := &logBuffer{}
	n := mustStart(t, d.environ(core), logs)
	if _, err := core.svc.DeleteEdge(context.Background(), coregen.DeleteEdgeRequestObject{EdgeID: n.st.edgeID}); err != nil {
		t.Fatal(err)
	}
	n.reportEvery = 20 * time.Millisecond
	_, polled := run(t, n.syncPolicy)
	_, reported := run(t, n.sendReports)
	for _, ch := range []<-chan struct{}{polled, reported} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatal("a loop kept going after the credential was refused")
		}
	}
	if c := strings.Count(logs.String(), "must be re-enrolled"); c != 1 {
		t.Fatalf("logged %d times:\n%s", c, logs)
	}
	if cred := readDisk(t, d).Credential; strings.Contains(logs.String(), cred) {
		t.Fatal("the credential is in the log")
	}
}

// TestInstantAnswersDoNotSpinTheEdge: a core (or proxy) that answers a
// poll at once with 304, as the core does at shutdown, must not make the
// edge ask hundreds of times a second.
func TestInstantAnswersDoNotSpinTheEdge(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	var polls atomic.Int32
	core.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/edge/v1/policy" {
			polls.Add(1)
			w.Header().Set("ETag", `"0.1"`)
			w.WriteHeader(http.StatusNotModified)
			return true
		}
		return false
	})
	stop, _ := run(t, n.syncPolicy)
	time.Sleep(time.Second)
	stop()
	if got := polls.Load(); got > 20 {
		t.Fatalf("%d polls in a second against a core that answers at once", got)
	}
}
