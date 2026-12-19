package edgenode

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha512"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
)

// fakeInventory answers the inventory and object routes on the test
// core: the list pages two entries at a time, and an object's bytes can
// be made to differ from its entry.
type fakeInventory struct {
	mu      sync.Mutex
	items   map[string]edgegen.InventoryItem
	bytes   map[string][]byte
	corrupt map[string]bool
	// status, when set, answers every inventory and object request.
	status int

	pulls, fullPulls, fetches atomic.Int32
	inm                       []string // If-None-Match of each first page
}

func newFakeInventory(c *testCore) *fakeInventory {
	f := &fakeInventory{items: map[string]edgegen.InventoryItem{}, bytes: map[string][]byte{}, corrupt: map[string]bool{}}
	c.setHook(f.serve)
	return f
}

// add lists a new object of n random bytes in tier and returns its id.
func (f *fakeInventory) add(t *testing.T, svc edge.Service, tier string, n int, placement string) string {
	t.Helper()
	id := newID(t)
	b := make([]byte, n)
	_, _ = rand.Read(b)
	sum := sha512.Sum384(b)
	it := edgegen.InventoryItem{ObjectID: id, Service: edgegen.EdgeService(svc), Tier: edgegen.EdgeTier(tier), Size: int64(n), Digest: hex.EncodeToString(sum[:])}
	if placement != "" {
		it.PlacementID = &placement
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.items[id], f.bytes[id] = it, b
	return id
}

func (f *fakeInventory) withdraw(ids ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range ids {
		delete(f.items, id)
	}
}

func (f *fakeInventory) set(fn func(f *fakeInventory)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeInventory) tag() string {
	ids := slices.Sorted(func(yield func(string) bool) {
		for id := range f.items {
			if !yield(id) {
				return
			}
		}
	})
	h := sha512.New384()
	for _, id := range ids {
		b, _ := json.Marshal(f.items[id])
		h.Write(b)
	}
	return `"` + hex.EncodeToString(h.Sum(nil)[:8]) + `"`
}

func (f *fakeInventory) serve(w http.ResponseWriter, r *http.Request) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case r.URL.Path == "/edge/v1/inventory":
		if f.status != 0 {
			w.WriteHeader(f.status)
			return true
		}
		tag := f.tag()
		w.Header().Set("ETag", tag)
		after := r.URL.Query().Get("cursor")
		if after == "" {
			f.pulls.Add(1)
			f.inm = append(f.inm, r.Header.Get("If-None-Match"))
			if r.Header.Get("If-None-Match") == tag {
				w.WriteHeader(http.StatusNotModified)
				return true
			}
			f.fullPulls.Add(1)
		}
		var ids []string
		for id := range f.items {
			if id > after {
				ids = append(ids, id)
			}
		}
		slices.Sort(ids)
		page := edgegen.InventoryPage{Items: []edgegen.InventoryItem{}}
		for i, id := range ids {
			if i == 2 {
				next := page.Items[1].ObjectID
				page.NextCursor = &next
				break
			}
			page.Items = append(page.Items, f.items[id])
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(page)
		return true
	case strings.HasPrefix(r.URL.Path, "/edge/v1/inventory/objects/"):
		f.fetches.Add(1)
		if f.status != 0 {
			w.WriteHeader(f.status)
			return true
		}
		id := strings.TrimPrefix(r.URL.Path, "/edge/v1/inventory/objects/")
		it, ok := f.items[id]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return true
		}
		b := f.bytes[id]
		if f.corrupt[id] {
			b = slices.Clone(b)
			b[len(b)-1] ^= 1
		}
		w.Header().Set("X-MediaVault-Object-Size", strconv.FormatInt(it.Size, 10))
		w.Header().Set("X-MediaVault-Object-Digest", it.Digest)
		w.Header().Set("Content-Length", strconv.Itoa(len(b)))
		_, _ = w.Write(b)
		return true
	}
	return false
}

// invNode is a started edge with a serve policy for video and music.
func invNode(t *testing.T, hot, cold int64) (*testCore, *fakeInventory, edgeDirs, *node) {
	t.Helper()
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	f := newFakeInventory(core)
	applyPolicy(t, n, servePolicy(hot, cold))
	return core, f, d, n
}

// applyPolicy saves and applies p, as the policy sync does.
func applyPolicy(t *testing.T, n *node, p edge.Policy) {
	t.Helper()
	b, _ := json.Marshal(p)
	if err := writeAtomic(n.root, policyFile, b); err != nil {
		t.Fatal(err)
	}
	n.apply(context.Background(), p)
}

func servePolicy(hot, cold int64) edge.Policy {
	p := edge.Default()
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeServe}
	p.Services.Music = &edge.ServicePolicy{Mode: edge.ModeServe}
	p.Hot.MaxBytes, p.Cold.MaxBytes = hot, cold
	return p
}

func pull(t *testing.T, n *node) bool {
	t.Helper()
	pending, err := n.pullInventory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return pending
}

// holding is what the edge holds, as "tier/service/id".
func holding(n *node) []string {
	var out []string
	for _, r := range n.tiers.hot.held() {
		out = append(out, "hot/"+string(r.svc)+"/"+r.id)
	}
	for _, r := range n.tiers.cold.held() {
		out = append(out, "cold/"+string(r.svc)+"/"+r.id)
	}
	slices.Sort(out)
	return out
}

func want(entries ...string) []string {
	slices.Sort(entries)
	return entries
}

// diskFiles lists the regular files under dir that are not the FS
// store's own.
func diskFiles(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	out := map[string][]byte{}
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if strings.HasPrefix(rel, ".") {
			return nil
		}
		b, err := os.ReadFile(p)
		out[rel] = b
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestInventoryFetchesAndVerifies: a pull fetches every listed object
// into the tier its entry names, the bytes as listed; an object whose
// bytes do not have the listed digest, or answered with another size, is
// kept nowhere and counted failed; the report counts by placement.
func TestInventoryFetchesAndVerifies(t *testing.T) {
	_, f, d, n := invNode(t, 1<<20, 1<<20)
	pl := newID(t)
	hot := f.add(t, edge.Video, edge.TierHot, 3000, pl)
	cold := f.add(t, edge.Music, edge.TierCold, 2000, pl)
	bad := f.add(t, edge.Video, edge.TierCold, 1000, pl)
	odd := f.add(t, edge.Video, edge.TierHot, 1000, pl)
	art := f.add(t, edge.Video, edge.TierCold, 10, "") // artwork: all
	f.set(func(f *fakeInventory) {
		f.corrupt[bad] = true
		it := f.items[odd]
		it.Size++ // the answer's size header is the entry's; the listing says otherwise
		f.items[odd] = it
	})
	if pull(t, n) {
		t.Fatal("a first pull with nothing held is pending")
	}
	if got := holding(n); !slices.Equal(got, want("hot/video/"+hot, "cold/music/"+cold, "cold/video/"+art)) {
		t.Fatalf("holding %v", got)
	}
	hotFiles, coldFiles := diskFiles(t, filepath.Join(d.base, "hot")), diskFiles(t, filepath.Join(d.base, "cold"))
	f.mu.Lock()
	if len(hotFiles) != 1 || !bytes.Equal(hotFiles["video/"+hot[:2]+"/"+hot], f.bytes[hot]) ||
		len(coldFiles) != 2 || !bytes.Equal(coldFiles["music/"+cold], f.bytes[cold]) {
		t.Fatalf("on disk: hot %d files, cold %d files", len(hotFiles), len(coldFiles))
	}
	f.mu.Unlock()
	if codes := strings.Join(n.errorCodes(), " "); !strings.Contains(codes, "object_not_verified") {
		t.Fatalf("errors %s", codes)
	}

	n.pmu.Lock()
	n.sy.policy.Placements = []edge.Placement{{ID: pl, Service: edge.Video, Scope: edge.ScopeLibrary, RefID: newID(t), Tier: edge.TierHot, Objects: edge.ObjectsOriginals}}
	n.pmu.Unlock()
	r := n.reportBody()
	if len(r.Placements) != 1 || r.Placements[0] != (edgegen.EdgePlacementReport{ID: pl, Desired: 4, Held: 2, Failed: 2, DesiredBytes: 7001, HeldBytes: 5000}) {
		t.Fatalf("placements %+v", r.Placements)
	}

	// Mended at the core, the next pull fetches them; nothing is fetched
	// twice.
	f.set(func(f *fakeInventory) {
		delete(f.corrupt, bad)
		it := f.items[odd]
		it.Size--
		f.items[odd] = it
	})
	before := f.fetches.Load()
	pull(t, n)
	if got := holding(n); len(got) != 5 || f.fetches.Load()-before != 2 {
		t.Fatalf("holding %v after %d fetches", got, f.fetches.Load()-before)
	}
	if r := n.reportBody(); r.Placements[0] != (edgegen.EdgePlacementReport{ID: pl, Desired: 4, Held: 4, DesiredBytes: 7000, HeldBytes: 7000}) {
		t.Fatalf("placements %+v", r.Placements)
	}
}

// TestInventoryTwoPullRule: a copy goes only once two complete pulls in
// a row leave it out; the confirming pull is a full one (no
// If-None-Match), and a copy listed again in between stays.
func TestInventoryTwoPullRule(t *testing.T) {
	_, f, _, n := invNode(t, 1<<20, 1<<20)
	a := f.add(t, edge.Video, edge.TierHot, 100, "")
	b := f.add(t, edge.Video, edge.TierCold, 100, "")
	c := f.add(t, edge.Video, edge.TierCold, 100, "")
	pull(t, n)
	if pull(t, n) || f.fullPulls.Load() != 1 {
		t.Fatalf("an unchanged list: %d full pulls", f.fullPulls.Load())
	}

	f.withdraw(a, b, c)
	if !pull(t, n) {
		t.Fatal("a withdrawal is not pending")
	}
	if got := holding(n); len(got) != 3 {
		t.Fatalf("one pull removed copies: %v", got)
	}
	// c comes back before the confirming pull.
	f.set(func(f *fakeInventory) {
		f.items[c] = edgegen.InventoryItem{ObjectID: c, Service: edgegen.EdgeServiceVideo, Tier: edgegen.EdgeTierCold, Size: 100,
			Digest: func() string { s := sha512.Sum384(f.bytes[c]); return hex.EncodeToString(s[:]) }()}
	})
	if pull(t, n) {
		t.Fatal("still pending after the confirming pull")
	}
	if got := holding(n); !slices.Equal(got, want("cold/video/"+c)) {
		t.Fatalf("after two pulls: %v", got)
	}
	f.mu.Lock()
	inm := slices.Clone(f.inm)
	f.mu.Unlock()
	if len(inm) != 4 || inm[0] != "" || inm[1] == "" || inm[2] == "" || inm[3] != "" {
		t.Fatalf("If-None-Match of the pulls: %q", inm)
	}
}

// TestInventoryServeOffEmptiesBothTiers: a service switched to off (its
// entries leave the list) holds nothing in either tier after two pulls;
// so does an emptied inventory.
func TestInventoryServeOffEmptiesBothTiers(t *testing.T) {
	_, f, d, n := invNode(t, 1<<20, 1<<20)
	v := []string{f.add(t, edge.Video, edge.TierHot, 100, ""), f.add(t, edge.Video, edge.TierCold, 100, "")}
	m := []string{f.add(t, edge.Music, edge.TierHot, 100, ""), f.add(t, edge.Music, edge.TierCold, 100, "")}
	pull(t, n)
	if len(holding(n)) != 4 {
		t.Fatalf("holding %v", holding(n))
	}
	p := servePolicy(1<<20, 1<<20)
	p.Services.Video = &edge.ServicePolicy{Mode: edge.ModeOff}
	applyPolicy(t, n, p)
	f.withdraw(v...)
	// Pinned until the withdrawal is confirmed, even with video off.
	pull(t, n)
	if len(holding(n)) != 4 {
		t.Fatalf("after one pull: %v", holding(n))
	}
	pull(t, n)
	if got := holding(n); !slices.Equal(got, want("hot/music/"+m[0], "cold/music/"+m[1])) {
		t.Fatalf("video off: %v", got)
	}

	f.withdraw(m...)
	pull(t, n)
	pull(t, n)
	if got := holding(n); len(got) != 0 {
		t.Fatalf("an empty inventory: %v", got)
	}
	if hf, cf := diskFiles(t, filepath.Join(d.base, "hot")), diskFiles(t, filepath.Join(d.base, "cold")); len(hf)+len(cf) != 0 {
		t.Fatalf("files left: %v %v", hf, cf)
	}
	if b := n.tiers.hot.Bytes(); b[edge.Video]+b[edge.Music] != 0 {
		t.Fatalf("hot bytes %v", b)
	}
}

// TestInventoryLimits: an object that does not fit its tier's limit is
// not kept and is reported, and once the tier is full it is not fetched
// again; the rest are held.
func TestInventoryLimits(t *testing.T) {
	_, f, _, n := invNode(t, 1000, 1000)
	// Only one of the two fits beside the other, pinned.
	f.add(t, edge.Video, edge.TierHot, 600, "")
	f.add(t, edge.Video, edge.TierHot, 600, "")
	f.add(t, edge.Video, edge.TierCold, 1000, "")
	f.add(t, edge.Video, edge.TierCold, 1, "")
	pull(t, n)
	// The first pull finds out by trying; the second fetches nothing.
	got := holding(n)
	if len(got) != 2 || !strings.HasPrefix(got[0], "cold/video/") || !strings.HasPrefix(got[1], "hot/video/") {
		t.Fatalf("holding %v", got)
	}
	before := f.fetches.Load()
	pull(t, n)
	if f.fetches.Load() != before {
		t.Fatalf("objects that do not fit were fetched again")
	}
	if codes := strings.Join(n.errorCodes(), " "); !strings.Contains(codes, "object_no_room") {
		t.Fatalf("errors %s", codes)
	}
	if h, c := n.tiers.hot.Bytes()[edge.Video], n.tiers.cold.Bytes()[edge.Video]; h > 1000 || c > 1000 {
		t.Fatalf("hot holds %d bytes, cold %d", h, c)
	}
}

// TestInventoryRestartResumes: after a restart what is held is not
// fetched again, and the first pull removes nothing (it has no pull to
// agree with); the second does.
func TestInventoryRestartResumes(t *testing.T) {
	core, f, d, n := invNode(t, 1<<20, 1<<20)
	keep := []string{f.add(t, edge.Video, edge.TierHot, 100, ""), f.add(t, edge.Video, edge.TierCold, 100, "")}
	gone := f.add(t, edge.Video, edge.TierCold, 100, "")
	pull(t, n)
	n.close()

	f.withdraw(gone)
	n2 := mustStart(t, d.environ(core), &logBuffer{})
	before := f.fetches.Load()
	if !pull(t, n2) {
		t.Fatal("the first pull after a restart is not pending")
	}
	if f.fetches.Load() != before || len(holding(n2)) != 3 {
		t.Fatalf("after a restart: %d fetches, holding %v", f.fetches.Load()-before, holding(n2))
	}
	pull(t, n2)
	if got := holding(n2); !slices.Equal(got, want("hot/video/"+keep[0], "cold/video/"+keep[1])) {
		t.Fatalf("holding %v", got)
	}
}

// TestInventorySyncStops: the loop ends on a refused credential (an
// object answered 401 included, which stops the other fetches) and on
// shutdown; a failed pull keeps what is held.
func TestInventorySyncStops(t *testing.T) {
	_, f, _, n := invNode(t, 1<<20, 1<<20)
	held := f.add(t, edge.Video, edge.TierCold, 100, "")
	pull(t, n)

	f.set(func(f *fakeInventory) { f.status = http.StatusServiceUnavailable })
	if _, err := n.pullInventory(context.Background()); err == nil {
		t.Fatal("a 503 pull did not fail")
	}
	if got := holding(n); !slices.Equal(got, want("cold/video/"+held)) {
		t.Fatalf("a failed pull changed what is held: %v", got)
	}

	// Shutdown.
	stop, done := run(t, n.syncInventory)
	time.Sleep(50 * time.Millisecond)
	stop()
	<-done

	// An object answered 401.
	f.set(func(f *fakeInventory) { f.status = 0 })
	for range 4 {
		f.add(t, edge.Video, edge.TierCold, 100, "")
	}
	n.objects = brokenObjects(t, http.StatusUnauthorized)
	if _, err := n.pullInventory(context.Background()); err != errRevoked {
		t.Fatalf("an object answered 401: %v", err)
	}

	// The loop stops on 401.
	f.set(func(f *fakeInventory) { f.status = http.StatusUnauthorized })
	_, done = run(t, n.syncInventory)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sync did not stop on 401")
	}
}

// brokenObjects is a link client for object bodies that answers status.
func brokenObjects(t *testing.T, status int) *edgegen.Client {
	t.Helper()
	c, err := edgegen.NewClient("http://objects.invalid", edgegen.WithHTTPClient(doer(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

type doer func(*http.Request) (*http.Response, error)

func (d doer) Do(r *http.Request) (*http.Response, error) { return d(r) }
