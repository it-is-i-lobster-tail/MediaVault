package edgenode

import (
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
)

// TestPurgeAppliedOnlyWhenDone: a purge counts as applied, in the
// reports, only once the hot tier is empty. As an ordinary user the
// blob's delete is made to fail first: the policy is in effect at once,
// but reports keep the previous revision, with hot_evict_failed, until a
// retry has deleted it.
func TestPurgeAppliedOnlyWhenDone(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	ctx := context.Background()

	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	p.Hot.MaxBytes = 1 << 20
	core.put(t, n.st.edgeID, p)
	run(t, n.syncPolicy)
	waitFor(t, 3*time.Second, "revision 1 applied", func() bool { return n.appliedRev() == 1 })

	id := "ab345678-0000-4000-8000-000000000001"
	blob := []byte("ciphertext of something held")
	sum := sha512.Sum384(blob)
	if err := n.tiers.hot.Fill(ctx, edge.Video, id, bytes.NewReader(blob), int64(len(blob)), sum[:]); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(d.base, "hot", "video", id[:2], id)
	if _, err := os.Stat(file); err != nil {
		t.Fatal(err)
	}

	// Every report the core receives: its applied revision and whether the
	// hot tier was empty at that moment.
	type seen struct {
		applied int64
		empty   bool
	}
	var mu sync.Mutex
	var reports []seen
	core.setHook(func(_ http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/edge/v1/report" {
			b, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(b))
			var rep struct {
				AppliedRevision int64 `json:"applied_revision"`
			}
			_ = json.Unmarshal(b, &rep)
			_, statErr := os.Stat(file)
			mu.Lock()
			reports = append(reports, seen{rep.AppliedRevision, n.tiers.hot.Bytes()[edge.Video] == 0 && os.IsNotExist(statErr)})
			mu.Unlock()
		}
		return false
	})
	n.reportEvery = 50 * time.Millisecond
	run(t, n.sendReports)

	shard := filepath.Dir(file)
	blocked := os.Geteuid() != 0
	if blocked {
		if err := os.Chmod(shard, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(shard, 0o700) })
	}
	if _, err := core.svc.PurgeEdge(ctx, coregen.PurgeEdgeRequestObject{EdgeID: n.st.edgeID}); err != nil {
		t.Fatal(err)
	}
	if blocked {
		waitFor(t, 3*time.Second, "the purge in effect", func() bool { return n.applied().PurgeSeq == 1 })
		time.Sleep(300 * time.Millisecond)
		if n.appliedRev() != 1 || !slices.Contains(n.errorCodes(), "hot_evict_failed") {
			t.Fatalf("a purge that failed: applied %d, errors %v", n.appliedRev(), n.errorCodes())
		}
		if err := os.Chmod(shard, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, 5*time.Second, "the purge reported applied", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(reports) > 0 && reports[len(reports)-1].applied == 2
	})
	mu.Lock()
	defer mu.Unlock()
	for _, r := range reports {
		if r.applied >= 2 && !r.empty {
			t.Fatalf("a report said the purge was applied while the hot tier held its blob: %+v", reports)
		}
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the purged blob is still on disk: %v", err)
	}
	var disk struct {
		PurgeSeq int64 `json:"purge_seq"`
	}
	if b, _ := os.ReadFile(filepath.Join(d.base, "data", stateFile)); json.Unmarshal(b, &disk) != nil || disk.PurgeSeq != 1 {
		t.Fatalf("edge.json purge_seq %d", disk.PurgeSeq)
	}
}

func (n *node) appliedRev() int64 {
	n.pmu.Lock()
	defer n.pmu.Unlock()
	return n.sy.applied
}

// TestErrorCodesAreTheSpecs: the codes the edge can report are exactly
// the ones both specs list for an edge error, and each is a code (no
// room for text).
func TestErrorCodesAreTheSpecs(t *testing.T) {
	var ours []string
	for _, c := range errorCodes {
		if !regexp.MustCompile(`^[a-z][a-z0-9_]{0,63}$`).MatchString(c.s) {
			t.Errorf("%q is not a code", c.s)
		}
		ours = append(ours, c.s)
	}
	slices.Sort(ours)
	for file, schema := range map[string]string{"../api/edge.yaml": "EdgeErrorReport", "../api/core.yaml": "EdgeErrorStatus"} {
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		s := string(b)
		i := strings.Index(s, "\n    "+schema+":\n")
		if i < 0 {
			t.Fatalf("%s: no %s", file, schema)
		}
		block := s[i+1:]
		if j := regexp.MustCompile(`\n    [A-Za-z]+:\n`).FindStringIndex(block[1:]); j != nil {
			block = block[:j[0]+1]
		}
		var listed []string
		for _, m := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(block, -1) {
			listed = append(listed, m[1])
		}
		slices.Sort(listed)
		listed = slices.Compact(listed)
		if !slices.Equal(listed, ours) {
			t.Errorf("%s %s lists %v; the edge emits %v", file, schema, listed, ours)
		}
		var props []string
		for _, m := range regexp.MustCompile(`\n        ([a-z_]+):\n`).FindAllStringSubmatch(block, -1) {
			props = append(props, m[1])
		}
		if !slices.Equal(props, []string{"at", "code"}) {
			t.Errorf("%s %s has members %v, want at and code only", file, schema, props)
		}
	}
}

// TestLoweredPurgeCounterNeverSilencesAPurge: an admin's PUT may set
// purge_seq back; the purge after it reaches the same value an earlier
// purge had, and still empties the hot tier.
func TestLoweredPurgeCounterNeverSilencesAPurge(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	ctx := context.Background()
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	p.Hot.MaxBytes = 1 << 20
	core.put(t, n.st.edgeID, p) // revision 1
	run(t, n.syncPolicy)
	purge := func() {
		t.Helper()
		if _, err := core.svc.PurgeEdge(ctx, coregen.PurgeEdgeRequestObject{EdgeID: n.st.edgeID}); err != nil {
			t.Fatal(err)
		}
	}
	purge() // revision 2, purge_seq 1
	waitFor(t, 5*time.Second, "the first purge", func() bool { return n.appliedRev() == 2 })
	core.put(t, n.st.edgeID, p) // revision 3, purge_seq back to 0
	waitFor(t, 5*time.Second, "the lowered counter", func() bool { return n.appliedRev() == 3 })

	id := "cd345678-0000-4000-8000-000000000002"
	blob := []byte("ciphertext held after the counter went back")
	sum := sha512.Sum384(blob)
	if err := n.tiers.hot.Fill(ctx, edge.Video, id, bytes.NewReader(blob), int64(len(blob)), sum[:]); err != nil {
		t.Fatal(err)
	}
	purge() // revision 4, purge_seq 1 again
	waitFor(t, 5*time.Second, "the second purge", func() bool { return n.appliedRev() == 4 })
	if n.tiers.hot.Bytes()[edge.Video] != 0 {
		t.Fatal("the purge after a lowered counter left the hot tier holding its blob")
	}
	if _, err := os.Stat(filepath.Join(d.base, "hot", "video", id[:2], id)); !os.IsNotExist(err) {
		t.Fatalf("the blob is still on disk: %v", err)
	}
}
