package edgenode

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// policyJSON is a stored policy with the video service on.
func policyJSON(t *testing.T, rev int64, hot int64) []byte {
	t.Helper()
	p := edge.Default()
	p.Revision = rev
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	p.Hot.MaxBytes = hot
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// TestPolicyFileAfterACrash: a policy.json written just before a crash
// (applied or not) is what a restart applies; a core that holds another
// revision (restored from a backup) wins at the next answer, rewritten
// 0600; a file that does not read is every service off, never echoed, and
// is replaced by the core's policy.
func TestPolicyFileAfterACrash(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	logs := &logBuffer{}
	mustStart(t, d.environ(core), logs).close()
	pf := filepath.Join(d.base, "data", policyFile)

	// A newer policy than the core's, saved and never applied.
	if err := os.WriteFile(pf, policyJSON(t, 9, 777), 0o644); err != nil {
		t.Fatal(err)
	}
	n := mustStart(t, d.environ(core), logs)
	if p := n.applied(); p.Revision != 9 || !p.Available(edge.Video) || n.hotLimit() != 777 {
		t.Fatalf("the saved policy was not applied at start: %+v hot %d", p, n.hotLimit())
	}
	stop, _ := run(t, n.syncPolicy)
	waitFor(t, 3*time.Second, "the core's revision applied", func() bool { return n.applied().Revision == 0 })
	stop()
	if st, err := os.Stat(pf); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("policy.json after the core's answer: %v %v", st, err)
	}
	if b, _ := os.ReadFile(pf); func() bool { q, err := edge.DecodePolicy(b); return err != nil || q.Revision != 0 }() {
		t.Fatalf("policy.json holds %s", b)
	}
	n.close()

	// The same revision already on disk is not written again.
	if err := os.Chtimes(pf, time.Unix(1000, 0), time.Unix(1000, 0)); err != nil {
		t.Fatal(err)
	}
	n = mustStart(t, d.environ(core), logs)
	stop, _ = run(t, n.syncPolicy)
	time.Sleep(300 * time.Millisecond)
	stop()
	if st, _ := os.Stat(pf); st.ModTime().Unix() != 1000 {
		t.Error("policy.json was rewritten for the revision it already held")
	}
	n.close()

	// Junk: every service off, content not logged, then the core's policy.
	junk := "\x80\xfe\x81\x90\x91\xfd\xfc{"
	if err := os.WriteFile(pf, []byte(junk), 0o600); err != nil {
		t.Fatal(err)
	}
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	core.put(t, readDisk(t, d).EdgeID, p)
	n = mustStart(t, d.environ(core), logs)
	if q := n.applied(); q.Available(edge.Video) || q.Revision != 0 {
		t.Fatalf("a policy.json that does not read applied %+v", q)
	}
	stop, _ = run(t, n.syncPolicy)
	waitFor(t, 3*time.Second, "the core's policy over junk", func() bool { return n.applied().Revision == 1 })
	stop()
	secrettest.NeverPrinted(t, "log", logs.String(), []byte(junk))
}

// TestSyncNeverPrintsSecrets: the log, policy.json and the report hold
// neither the credential nor the ticket key (edge.json alone does).
func TestSyncNeverPrintsSecrets(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	logs := &logBuffer{}
	n := mustStart(t, d.environ(core), logs)
	var mu sync.Mutex
	var reports [][]byte
	core.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/edge/v1/report" {
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			reports = append(reports, b)
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"access_revision":1}`)
			return true
		}
		return false
	})
	stop, _ := run(t, n.syncPolicy)
	time.Sleep(200 * time.Millisecond)
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	core.put(t, n.st.edgeID, p)
	waitFor(t, 2*time.Second, "applied", func() bool { return n.applied().Revision == 1 })
	stop() // a rotation waits for a waiting poll, up to its 25 s
	n.fail(codePolicyUnavailable)
	if err := n.report(context.Background()); err != nil {
		t.Fatal(err)
	}
	// A rotation as well: its log lines must hold no credential either.
	if err := n.rotate(context.Background()); err != nil {
		t.Fatal(err)
	}
	o := readDisk(t, d)
	cred, _ := base64.RawURLEncoding.DecodeString(o.Credential)
	key, _ := base64.RawURLEncoding.DecodeString(o.TicketKey)
	needles := [][]byte{cred, key, []byte(o.Credential), []byte(o.TicketKey)}
	pol, err := os.ReadFile(filepath.Join(d.base, "data", policyFile))
	if err != nil {
		t.Fatal(err)
	}
	secrettest.NeverPrinted(t, "log", logs.String(), needles...)
	secrettest.NeverPrinted(t, "policy.json", string(pol), needles...)
	mu.Lock()
	defer mu.Unlock()
	if len(reports) == 0 {
		t.Fatal("no report was sent")
	}
	for _, r := range reports {
		secrettest.NeverPrinted(t, "report", string(r), needles...)
	}
}

// TestRotationsDuringSync: rotating the credential over and over while
// the poll and the reports run never hands the core a credential it
// refuses: both loops keep going, no sync error is recorded and the core
// never has to be asked to re-enrol.
func TestRotationsDuringSync(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	logs := &logBuffer{}
	n := mustStart(t, d.environ(core), logs)
	n.reportEvery = 20 * time.Millisecond
	// A poll that waits 150 ms, so rotations meet waiting polls.
	core.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/edge/v1/policy" && r.Header.Get("If-None-Match") != "" && r.URL.Query().Get("wait_ms") != "0" {
			time.Sleep(150 * time.Millisecond)
			r.URL.RawQuery = "wait_ms=0" // the real core answers now: changed or not
		}
		return false
	})
	_, polled := run(t, n.syncPolicy)
	_, reported := run(t, n.sendReports)
	time.Sleep(200 * time.Millisecond)
	for i := 0; i < 6; i++ {
		if err := n.rotate(context.Background()); err != nil {
			t.Fatalf("rotation %d: %v", i, err)
		}
		p := edge.Default()
		p.Hot.MaxBytes = int64(i + 1)
		core.put(t, n.st.edgeID, p)
	}
	waitFor(t, 3*time.Second, "the last policy applied", func() bool { return n.applied().Revision == 6 })
	for name, ch := range map[string]<-chan struct{}{"poll": polled, "reports": reported} {
		select {
		case <-ch:
			t.Fatalf("the %s loop ended: %s", name, logs)
		default:
		}
	}
	if codes := n.errorCodes(); len(codes) != 0 {
		t.Fatalf("sync errors during rotations: %v\n%s", codes, logs)
	}
	if strings.Contains(logs.String(), "must be re-enrolled") {
		t.Fatalf("the core refused the credential:\n%s", logs)
	}
}

// TestSyncLeavesNoGoroutines: many polls and reports, then stop: the
// loops end and the goroutines return to where they began.
func TestSyncLeavesNoGoroutines(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	var polls atomic.Int32
	core.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/edge/v1/policy" {
			polls.Add(1)
			time.Sleep(5 * time.Millisecond)
			w.Header().Set("ETag", `"0.1"`)
			w.WriteHeader(http.StatusNotModified)
			return true
		}
		return false
	})
	runtime.GC()
	before := runtime.NumGoroutine()
	n.reportEvery = 5 * time.Millisecond
	stop1, _ := run(t, n.syncPolicy)
	stop2, _ := run(t, n.sendReports)
	// Polls are at least a second apart (pollGap); reports are not.
	waitFor(t, 5*time.Second, "3 polls", func() bool { return polls.Load() >= 3 })
	stop1()
	stop2()
	n.close()
	core.ts.CloseClientConnections()
	for i := 0; ; i++ {
		runtime.GC()
		if now := runtime.NumGoroutine(); now <= before+3 {
			return
		} else if i > 100 {
			buf := make([]byte, 1<<16)
			t.Fatalf("goroutines: %d before, %d after\n%s", before, now, buf[:runtime.Stack(buf, true)])
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestServeToOffOnTheEdge: after the policy moves a service from serve to
// off, the hot cache holds none of its bytes. The cold tier is measured
// and logged, not asserted: emptying it waits for the held-object sync.
func TestServeToOffOnTheEdge(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	ctx := context.Background()
	body := []byte("not a real film")
	sum := sha512.Sum384(body)
	id := "00000000-0000-4000-8000-0000000000aa"

	on := edge.Default()
	on.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	on.Hot.MaxBytes, on.Cold.MaxBytes = 1<<20, 1<<20
	on.Revision = 1
	n.apply(ctx, on)
	if err := n.tiers.hot.Fill(ctx, edge.Video, id, bytes.NewReader(body), int64(len(body)), sum[:]); err != nil {
		t.Fatal(err)
	}
	if err := n.tiers.cold.Put(ctx, edge.Video, id, bytes.NewReader(body), int64(len(body)), sum[:]); err != nil {
		t.Fatal(err)
	}
	if n.tiers.hot.Bytes()[edge.Video] == 0 || n.tiers.cold.Bytes()[edge.Video] == 0 {
		t.Fatal("the fixtures were not stored")
	}
	off := edge.Default()
	off.Revision = 2
	off.Hot.MaxBytes, off.Cold.MaxBytes = 1<<20, 1<<20
	n.apply(ctx, off)
	if got := n.tiers.hot.Bytes()[edge.Video]; got != 0 {
		t.Errorf("hot still holds %d bytes of a service that is off", got)
	}
	t.Logf("cold holds %d bytes of a service that is off", n.tiers.cold.Bytes()[edge.Video])
}
