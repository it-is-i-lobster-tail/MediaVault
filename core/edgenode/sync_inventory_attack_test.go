package edgenode

import (
	"context"
	"crypto/tls"
	"io/fs"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/edge"
	"github.com/it-is-i-lobster-tail/mediavault/core/edgecore/edgegen"
)

// attackNode is invNode with the log kept and a per-object hook in front
// of the fake core: the hook answers an object request itself, or leaves
// it to the fake.
func attackNode(t *testing.T, hot, cold int64) (*fakeInventory, edgeDirs, *node, *logBuffer, map[string]func(http.ResponseWriter, *http.Request)) {
	t.Helper()
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	logs := &logBuffer{}
	n := mustStart(t, d.environ(core), logs)
	f := newFakeInventory(core)
	custom := map[string]func(http.ResponseWriter, *http.Request){}
	core.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if id, ok := strings.CutPrefix(r.URL.Path, "/edge/v1/inventory/objects/"); ok {
			f.mu.Lock()
			h := custom[id]
			f.mu.Unlock()
			if h != nil {
				h(w, r)
				return true
			}
		}
		return f.serve(w, r)
	})
	applyPolicy(t, n, servePolicy(hot, cold))
	return f, d, n, logs, custom
}

// everyFile lists every entry under dir, the stores' work directories
// included: a partial object left in one is a leak.
func everyFile(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Type().IsRegular() {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestInventoryBrokenBodies: whatever way an object's bytes go wrong
// (cut short, reset mid-way, longer than listed, wrong bytes of the right
// size, a wrong digest or size header, a failure status), nothing of it is
// visible or left on disk in either tier, and the failure is a code.
func TestInventoryBrokenBodies(t *testing.T) {
	f, d, n, logs, custom := attackNode(t, 1<<20, 1<<20)
	type kase struct {
		name, tier string
		handler    func(id string) func(http.ResponseWriter, *http.Request)
	}
	headers := func(w http.ResponseWriter, f *fakeInventory, id string, size, digest string) {
		f.mu.Lock()
		it := f.items[id]
		f.mu.Unlock()
		if size == "" {
			size = itoa(it.Size)
		}
		if digest == "" {
			digest = it.Digest
		}
		w.Header().Set("X-MediaVault-Object-Size", size)
		w.Header().Set("X-MediaVault-Object-Digest", digest)
	}
	bytesOf := func(id string) []byte {
		f.mu.Lock()
		defer f.mu.Unlock()
		return slices.Clone(f.bytes[id])
	}
	cases := []kase{
		{"short", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				b := bytesOf(id)
				headers(w, f, id, "", "")
				w.Header().Set("Content-Length", itoa(int64(len(b))))
				_, _ = w.Write(b[:len(b)/2]) // the handler returns: the server closes the connection
			}
		}},
		{"reset", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				b := bytesOf(id)
				headers(w, f, id, "", "")
				w.Header().Set("Content-Length", itoa(int64(len(b))))
				_, _ = w.Write(b[:len(b)/2])
				w.(http.Flusher).Flush()
				panic(http.ErrAbortHandler)
			}
		}},
		{"long", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				headers(w, f, id, "", "")
				_, _ = w.Write(append(bytesOf(id), "extra bytes"...)) // chunked: no Content-Length to stop it
			}
		}},
		{"wrong bytes, right size", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				b := bytesOf(id)
				b[0] ^= 0xff
				headers(w, f, id, "", "")
				_, _ = w.Write(b)
			}
		}},
		{"wrong digest header", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				headers(w, f, id, "", strings.Repeat("0", 96))
				_, _ = w.Write(bytesOf(id))
			}
		}},
		{"wrong size header", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				headers(w, f, id, "1", "")
				_, _ = w.Write(bytesOf(id))
			}
		}},
		{"no headers", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(bytesOf(id)) }
		}},
		{"500", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) }
		}},
		{"206", "", func(id string) func(http.ResponseWriter, *http.Request) {
			return func(w http.ResponseWriter, r *http.Request) {
				headers(w, f, id, "", "")
				w.WriteHeader(206)
				_, _ = w.Write(bytesOf(id))
			}
		}},
	}
	var ids []string
	for _, c := range cases {
		for _, tier := range []string{edge.TierHot, edge.TierCold} {
			id := f.add(t, edge.Video, tier, 4096, "")
			f.mu.Lock()
			custom[id] = c.handler(id)
			f.mu.Unlock()
			ids = append(ids, id)
		}
	}
	pull(t, n)
	if got := holding(n); len(got) != 0 {
		t.Fatalf("broken bodies became visible: %v", got)
	}
	for _, dir := range []string{"hot", "cold"} {
		if files := everyFile(t, filepath.Join(d.base, dir)); len(files) != 0 {
			t.Fatalf("%s left files: %v", dir, files)
		}
	}
	if b := n.tiers.hot.Bytes()[edge.Video]; b != 0 {
		t.Fatalf("hot accounts %d bytes of nothing", b)
	}
	codes := strings.Join(n.errorCodes(), " ")
	if !strings.Contains(codes, "object_not_verified") || !strings.Contains(codes, "object_fetch_failed") {
		t.Fatalf("codes %q", codes)
	}
	// What the edge logs of it names no object, URL or address.
	for _, id := range ids {
		if strings.Contains(logs.String(), id) {
			t.Fatalf("the log names object %s:\n%s", id, logs.String())
		}
	}
	for _, bad := range []string{"https://", "http://", "127.0.0.1", "/edge/v1"} {
		if strings.Contains(logs.String(), bad) {
			t.Fatalf("the log holds %q:\n%s", bad, logs.String())
		}
	}

	// Once the core is well again the same objects are held, whole.
	f.mu.Lock()
	clear(custom)
	f.mu.Unlock()
	pull(t, n)
	if got := holding(n); len(got) != len(ids) {
		t.Fatalf("after mending: %d of %d held", len(got), len(ids))
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// TestInventoryNoDeletionFromDoubtfulPulls: a pull that is not a whole,
// agreeing list never deletes: a page of another list, a failure, a 304,
// and a pull that lists the copy again resets the count.
func TestInventoryNoDeletionFromDoubtfulPulls(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	f := newFakeInventory(core)
	applyPolicy(t, n, servePolicy(1<<20, 1<<20))
	var raceETag atomic.Bool
	core.setHook(func(w http.ResponseWriter, r *http.Request) bool {
		if raceETag.Load() && r.URL.Path == "/edge/v1/inventory" && r.URL.Query().Get("cursor") != "" {
			// The list changed between pages: a later page carries another tag.
			return f.serve(&tagKeeper{ResponseWriter: w}, r)
		}
		return f.serve(w, r)
	})
	var all []string
	saved := map[string]edgegen.InventoryItem{}
	for i := range 5 { // three pages of two
		tier := edge.TierCold
		if i%2 == 0 {
			tier = edge.TierHot
		}
		id := f.add(t, edge.Video, tier, 50, "")
		all = append(all, id)
		saved[id] = f.items[id]
	}
	relist := func(ids ...string) {
		f.set(func(f *fakeInventory) {
			for _, id := range ids {
				f.items[id] = saved[id]
			}
		})
	}
	pull(t, n)
	if len(holding(n)) != 5 {
		t.Fatalf("holding %v", holding(n))
	}

	// An empty list: the first complete pull of it removes nothing, and
	// failing pulls in between are no second pull.
	f.withdraw(all...)
	pull(t, n)
	if len(holding(n)) != 5 {
		t.Fatalf("one empty pull removed copies: %v", holding(n))
	}
	f.set(func(f *fakeInventory) { f.status = 503 })
	for range 3 {
		if _, err := n.pullInventory(context.Background()); err == nil {
			t.Fatal("a 503 pull succeeded")
		}
	}
	f.set(func(f *fakeInventory) { f.status = 0 })
	if len(holding(n)) != 5 {
		t.Fatalf("503 pulls removed copies: %v", holding(n))
	}

	// Listed again, the count starts over.
	relist(all...)
	pull(t, n)
	f.withdraw(all[3:]...)
	raceETag.Store(true)
	for range 3 {
		if _, err := n.pullInventory(context.Background()); err == nil {
			t.Fatal("a pull whose pages disagree succeeded")
		}
	}
	raceETag.Store(false)
	if len(holding(n)) != 5 {
		t.Fatalf("racing pulls removed copies: %v", holding(n))
	}
	pull(t, n) // complete: two of five are not listed
	if len(holding(n)) != 5 {
		t.Fatalf("one complete pull removed copies: %v", holding(n))
	}
	pull(t, n)
	if got := holding(n); len(got) != 3 {
		t.Fatalf("two agreeing pulls left %v", got)
	}
}

// tagKeeper answers with another ETag than the fake set, as a list that
// changed between two pages would.
type tagKeeper struct{ http.ResponseWriter }

func (k *tagKeeper) WriteHeader(code int) {
	k.Header().Set("ETag", `"another"`)
	k.ResponseWriter.WriteHeader(code)
}

func (k *tagKeeper) Write(b []byte) (int, error) {
	k.Header().Set("ETag", `"another"`)
	return k.ResponseWriter.Write(b)
}

// TestInventoryStalledBodyStopsWithTheLoop: a body that sends half its
// bytes and stalls holds nothing back at shutdown: the loop ends, no
// goroutine of the fetch outlives it, and nothing partial is kept. At
// most `fetchers` objects are in flight at once.
func TestInventoryStalledBodyStopsWithTheLoop(t *testing.T) {
	f, d, n, _, custom := attackNode(t, 1<<20, 1<<20)
	var inflight, peak atomic.Int32
	started := make(chan struct{}, 16)
	for range 6 {
		id := f.add(t, edge.Video, edge.TierCold, 4096, "")
		custom[id] = func(w http.ResponseWriter, r *http.Request) {
			c := inflight.Add(1)
			defer inflight.Add(-1)
			for p := peak.Load(); c > p && !peak.CompareAndSwap(p, c); p = peak.Load() {
			}
			f.mu.Lock()
			it, b := f.items[id], f.bytes[id]
			f.mu.Unlock()
			w.Header().Set("X-MediaVault-Object-Size", itoa(it.Size))
			w.Header().Set("X-MediaVault-Object-Digest", it.Digest)
			w.Header().Set("Content-Length", itoa(it.Size))
			_, _ = w.Write(b[:len(b)/2])
			w.(http.Flusher).Flush()
			started <- struct{}{}
			<-r.Context().Done() // the edge hangs up, or never
		}
	}
	base := runtime.NumGoroutine()
	stop, done := run(t, n.syncInventory)
	for range 2 {
		select {
		case <-started:
		case <-time.After(10 * time.Second):
			t.Fatal("no fetch started")
		}
	}
	time.Sleep(200 * time.Millisecond)
	if p := peak.Load(); p > fetchers {
		t.Fatalf("%d fetches at once, want at most %d", p, fetchers)
	}
	stopped := make(chan struct{})
	go func() { stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("a stalled body kept the loop from stopping")
	}
	<-done
	if got := holding(n); len(got) != 0 {
		t.Fatalf("a stalled object is visible: %v", got)
	}
	for _, dir := range []string{"hot", "cold"} {
		if files := everyFile(t, filepath.Join(d.base, dir)); len(files) != 0 {
			t.Fatalf("%s left files after a stall: %v", dir, files)
		}
	}
	waitFor(t, 10*time.Second, "the fetch goroutines end", func() bool {
		http.DefaultTransport.(*http.Transport).CloseIdleConnections()
		return runtime.NumGoroutine() <= base
	})
}

// TestInventoryLogsHoldNoObjectOrCredential: through a whole run of
// fetching, failing and withdrawing, the edge's log and its data
// directory name no object, address or credential, and the tiers hold
// only the objects' bytes under their ids.
func TestInventoryLogsHoldNoObjectOrCredential(t *testing.T) {
	f, d, n, logs, custom := attackNode(t, 1<<20, 1<<20)
	pl := newID(t)
	ok := f.add(t, edge.Video, edge.TierHot, 300, pl)
	gone := f.add(t, edge.Music, edge.TierCold, 300, pl)
	bad := f.add(t, edge.Video, edge.TierCold, 300, pl)
	custom[bad] = func(w http.ResponseWriter, r *http.Request) { panic(http.ErrAbortHandler) }
	pull(t, n)
	f.withdraw(ok, gone, bad)
	pull(t, n)
	pull(t, n)
	f.set(func(f *fakeInventory) { f.status = 503 })
	_, _ = n.pullInventory(context.Background())
	// A refused link: the loop logs its own failures.
	stop, _ := run(t, n.syncInventory)
	time.Sleep(100 * time.Millisecond)
	stop()

	cred, ticket := readDisk(t, d).Credential, readDisk(t, d).TicketKey
	text := logs.String()
	if !strings.Contains(text, "withdrawn objects removed") || !strings.Contains(text, "object_fetch_failed") && !strings.Contains(text, "inventory objects not held") {
		t.Fatalf("the run logged nothing to check:\n%s", text)
	}
	for _, needle := range []string{ok, gone, bad, pl, cred, ticket, "https://", "http://", "127.0.0.1", "/edge/v1", f.items[ok].Digest, "Bearer"} {
		if needle != "" && strings.Contains(text, needle) {
			t.Fatalf("the log holds %q:\n%s", needle, text)
		}
	}
}

// TestInventoryHotLimitHoldsPinsKept: listed hot copies are pinned, so a
// limit lowered below what they hold evicts none of them before they are
// withdrawn and confirmed; the objects that cannot be fetched for want
// of room are reported and not fetched again.
func TestInventoryHotLimitHoldsPinsKept(t *testing.T) {
	f, _, n, _, _ := attackNode(t, 1000, 1<<20)
	a := f.add(t, edge.Video, edge.TierHot, 400, "")
	b := f.add(t, edge.Video, edge.TierHot, 400, "")
	pull(t, n)
	if len(holding(n)) != 2 {
		t.Fatalf("holding %v", holding(n))
	}
	applyPolicy(t, n, servePolicy(500, 1<<20))
	pull(t, n)
	if got := holding(n); len(got) != 2 {
		t.Fatalf("a pinned copy was evicted by a lowered limit: %v", got)
	}
	c := f.add(t, edge.Video, edge.TierHot, 100, "")
	before := f.fetches.Load()
	pull(t, n)
	pull(t, n)
	if f.fetches.Load() != before {
		t.Fatalf("an object without room was fetched (%d requests)", f.fetches.Load()-before)
	}
	if h := n.tiers.hot.Bytes()[edge.Video]; h > 800 {
		t.Fatalf("hot holds %d bytes", h)
	}
	if !strings.Contains(strings.Join(n.errorCodes(), " "), "object_no_room") {
		t.Fatalf("no object_no_room: %v", n.errorCodes())
	}
	// Withdrawn, they go after two pulls and the waiting object fits.
	f.withdraw(a, b)
	pull(t, n)
	pull(t, n)
	pull(t, n)
	if got := holding(n); !slices.Equal(got, want("hot/video/"+c)) {
		t.Fatalf("after the withdrawal: %v", got)
	}
}
