package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbacktest"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// x2NoTxWorker wraps the fake worker and, on every call, tries a write on
// the database from the calling goroutine's point of view: the test
// database has one connection, so a caller that holds a transaction across
// the worker call makes the write time out. Violations are counted.
type x2NoTxWorker struct {
	*playbacktest.FakeWorker
	dbExec     func(ctx context.Context) error
	violations atomic.Int64
	calls      atomic.Int64
}

func (w *x2NoTxWorker) check(name string) {
	w.calls.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if w.dbExec != nil {
		if err := w.dbExec(ctx); err != nil {
			w.violations.Add(1)
		}
	}
}

func (w *x2NoTxWorker) Keyframes(ctx context.Context, r worker.KeyframesRequest) (*worker.KeyframesResult, error) {
	w.check("keyframes")
	return w.FakeWorker.Keyframes(ctx, r)
}
func (w *x2NoTxWorker) Subtitles(ctx context.Context, r worker.SubtitlesRequest) (*worker.SubtitlesResult, error) {
	w.check("subtitles")
	return w.FakeWorker.Subtitles(ctx, r)
}
func (w *x2NoTxWorker) Subtitle(ctx context.Context, r worker.SubtitleRequest) (*worker.SubtitleResult, error) {
	w.check("subtitle")
	return w.FakeWorker.Subtitle(ctx, r)
}
func (w *x2NoTxWorker) HLSCreate(ctx context.Context, id string, r worker.HLSJobRequest) (*worker.HLSJobInfo, error) {
	w.check("hlscreate")
	return w.FakeWorker.HLSCreate(ctx, id, r)
}
func (w *x2NoTxWorker) HLSInit(ctx context.Context, id string) ([]byte, error) {
	w.check("hlsinit")
	return w.FakeWorker.HLSInit(ctx, id)
}

// x2Fixture is a fixture whose worker checks that no database connection
// is held during a worker call.
func x2Fixture(t *testing.T, wait time.Duration) (*fixture, *x2NoTxWorker) {
	t.Helper()
	nw := &x2NoTxWorker{FakeWorker: playbacktest.New()}
	fx := newFixtureWith(t, func(d *Deps) {
		d.Worker = nw
		if wait > 0 {
			d.PrepareWait = wait
		}
	})
	nw.dbExec = func(ctx context.Context) error {
		_, err := fx.f.DB.ExecContext(ctx, `UPDATE users SET updated_at = updated_at WHERE id = ''`)
		return err
	}
	fx.w = nw.FakeWorker
	return fx, nw
}

func (fx *fixture) x2Principals(n int) []auth.Principal {
	out := make([]auth.Principal, n)
	for i := range out {
		out[i] = fx.signIn(fx.f.AliceID, fmt.Sprintf("dev-x2-%d", i), false)
	}
	return out
}

func x2WaitGoroutines(t *testing.T, base int, what string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > base+1 {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			buf = buf[:runtime.Stack(buf, true)]
			t.Fatalf("%s: %d goroutines, was %d\n%s", what, runtime.NumGoroutine(), base, buf)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestX2KeyframesOneWorkerCallPerFile: many concurrent creates for the same
// file, from many devices, make exactly one worker call, while another
// file gets its own call; no write transaction is open during any worker
// call; after release every create succeeds without another call.
func TestX2KeyframesOneWorkerCallPerFile(t *testing.T) {
	ctx := context.Background()
	fx, nw := x2Fixture(t, 40*time.Millisecond)
	gate := make(chan struct{})
	fx.w.KeyframesGate = gate
	ps := fx.x2Principals(24)
	reqHLS := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}
	reqOther := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.directID, Prefer: PreferHLS, Capabilities: appleTVCaps()}
	var wg sync.WaitGroup
	var bad atomic.Int64
	for i, p := range ps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := reqHLS
			if i%3 == 0 {
				req = reqOther
			}
			if _, err := fx.svc.Create(ctx, p, req); !errors.Is(err, ErrPreparing) {
				bad.Add(1)
				t.Errorf("create %d: %v, want ErrPreparing", i, err)
			}
		}()
	}
	wg.Wait()
	if n := len(fx.w.Counts().KeyframesReqs); n != 2 {
		t.Fatalf("%d keyframe calls for 2 files, want 2", n)
	}
	close(gate)
	fx.drain()
	for i, p := range ps {
		req := reqHLS
		if i%3 == 0 {
			req = reqOther
		}
		if _, err := fx.svc.Create(ctx, p, req); err != nil {
			t.Fatalf("create %d after the index: %v", i, err)
		}
	}
	if n := len(fx.w.Counts().KeyframesReqs); n != 2 {
		t.Fatalf("%d keyframe calls after release, want still 2", n)
	}
	if v := nw.violations.Load(); v != 0 {
		t.Fatalf("%d worker calls ran while a database connection was held by the caller", v)
	}
	if nw.calls.Load() == 0 {
		t.Fatal("hook never ran")
	}
}

// TestX2KeyframesFailureIsRetried: a failed on-demand index is not cached
// as a failure (a later request calls the worker again and succeeds), is
// reported as the right error, and leaves no goroutine.
func TestX2KeyframesFailureIsRetried(t *testing.T) {
	ctx := context.Background()
	fx, _ := x2Fixture(t, 0)
	fx.drain()
	runtime.GC()
	base := runtime.NumGoroutine()
	req := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}

	fx.w.SetErr(&worker.Error{Status: 503, Code: worker.CodeBusy, Message: "busy"})
	for i := 0; i < 3; i++ {
		if _, err := fx.svc.Create(ctx, fx.alice, req); !errors.Is(err, ErrWorkerUnavailable) {
			t.Fatalf("create %d with a busy worker: %v, want ErrWorkerUnavailable", i, err)
		}
	}
	if n := len(fx.w.Counts().KeyframesReqs); n != 3 {
		t.Fatalf("%d calls for 3 failed creates, want 3 (a failure must not be remembered)", n)
	}
	fx.w.SetErr(&worker.Error{Status: 422, Code: worker.CodeFailed, Message: "bad file"})
	if _, err := fx.svc.Create(ctx, fx.alice, req); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("file verdict: %v, want ErrUnsupported", err)
	}
	fx.w.SetErr(nil)
	if _, err := fx.svc.Create(ctx, fx.alice, req); err != nil {
		t.Fatalf("create after the worker recovered: %v", err)
	}
	fx.drain()
	x2WaitGoroutines(t, base, "after failed indexes")
}

// TestX2KeyframesShutdownCancels: Close cancels an in-flight index (a
// worker that never answers) and returns promptly; no goroutine is left.
func TestX2KeyframesShutdownCancels(t *testing.T) {
	ctx := context.Background()
	nw := playbacktest.New()
	fx := newFixtureWith(t, func(d *Deps) { d.Worker = nw; d.PrepareWait = 30 * time.Millisecond })
	fx.drain()
	base := runtime.NumGoroutine()
	nw.KeyframesGate = make(chan struct{}) // never closed
	req := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}
	if _, err := fx.svc.Create(ctx, fx.alice, req); !errors.Is(err, ErrPreparing) {
		t.Fatalf("create: %v", err)
	}
	// A hung worker: repeated requests still create one call, not a pile.
	for i := 0; i < 5; i++ {
		_, _ = fx.svc.Create(ctx, fx.alice, req)
	}
	if n := len(nw.Counts().KeyframesReqs); n != 1 {
		t.Fatalf("%d calls against a hung worker, want 1", n)
	}
	cctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	start := time.Now()
	if err := fx.svc.Close(cctx); err != nil {
		t.Fatalf("Close with an in-flight index: %v after %v", err, time.Since(start))
	}
	x2WaitGoroutines(t, base, "after Close")
}

// TestX2KeyframesFileChanges: the index is keyed by the file's size and
// mtime as on disk. A file replaced after the index was built is indexed
// again; a file replaced while the index is being built is not served the
// stale result.
func TestX2KeyframesFileChanges(t *testing.T) {
	ctx := context.Background()
	fx, _ := x2Fixture(t, 40*time.Millisecond)
	req := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}
	rel := "The Matrix (1999)/The Matrix (1999) - 4K.mkv"
	path := filepath.Join(fx.films, filepath.FromSlash(rel))

	if _, err := fx.svc.Create(ctx, fx.alice, req); err != nil {
		t.Fatal(err)
	}
	if n := len(fx.w.Counts().KeyframesReqs); n != 1 {
		t.Fatalf("%d calls, want 1", n)
	}
	// Replaced in place with the same size but a later mtime.
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.Create(ctx, fx.alice, req); err != nil {
		t.Fatal(err)
	}
	if n := len(fx.w.Counts().KeyframesReqs); n != 2 {
		t.Fatalf("after an mtime change %d calls, want 2", n)
	}
	// Replaced while the worker is busy: the result that completes belongs
	// to the old file and must not satisfy a request for the new one.
	gate := make(chan struct{})
	fx.w.KeyframesGate = gate
	if err := os.WriteFile(path, []byte("a different, longer file content"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.Create(ctx, fx.alice, req); !errors.Is(err, ErrPreparing) {
		t.Fatalf("create: %v", err)
	}
	if err := os.WriteFile(path, []byte("changed again while indexing, longer still"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.Create(ctx, fx.alice, req); !errors.Is(err, ErrPreparing) {
		t.Fatalf("create for the newer file: %v, want a second flight", err)
	}
	if n := len(fx.w.Counts().KeyframesReqs); n != 4 {
		t.Fatalf("%d calls, want 4 (a flight per file version)", n)
	}
	close(gate)
	fx.drain()
	idx, ok, err := fx.f.Store.Keyframes(ctx, fx.hlsFileID, 0)
	if err != nil || !ok {
		t.Fatalf("no stored index: %v %v", ok, err)
	}
	st, _ := os.Stat(path)
	if idx.Size != st.Size() && idx.Mtime == st.ModTime().UnixMilli() {
		t.Fatalf("stored index (size %d mtime %d) is of another file than the current one (size %d)", idx.Size, idx.Mtime, st.Size())
	}
	// Whatever is stored, a create now must work and must not trust an
	// index of another version.
	before := len(fx.w.Counts().KeyframesReqs)
	if _, err := fx.svc.Create(ctx, fx.alice, req); err != nil {
		t.Fatalf("create after: %v", err)
	}
	if idx.Size != st.Size() || idx.Mtime != st.ModTime().UnixMilli() {
		if len(fx.w.Counts().KeyframesReqs) == before {
			t.Fatal("a create used a stored index of another file version without asking the worker")
		}
	}
}

// TestX2KeyframesFileDeletedWhileIndexing: the media file row is deleted
// (a scan removed it) while its index is being built; the build finishes
// without error, writes nothing that outlives the file and leaves no
// goroutine; a later create is a clean 404.
func TestX2KeyframesFileDeletedWhileIndexing(t *testing.T) {
	ctx := context.Background()
	fx, _ := x2Fixture(t, 40*time.Millisecond)
	fx.drain()
	base := runtime.NumGoroutine()
	gate := make(chan struct{})
	fx.w.KeyframesGate = gate
	req := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}
	if _, err := fx.svc.Create(ctx, fx.alice, req); !errors.Is(err, ErrPreparing) {
		t.Fatalf("create: %v", err)
	}
	if _, err := fx.f.DB.Exec(`DELETE FROM media_files WHERE id = ?`, fx.hlsFileID); err != nil {
		t.Fatal(err)
	}
	close(gate)
	fx.drain()
	var n int
	if err := fx.f.DB.QueryRow(`SELECT COUNT(*) FROM media_keyframes WHERE media_file_id = ?`, fx.hlsFileID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("%d keyframe rows for a deleted file (%v)", n, err)
	}
	if _, err := fx.svc.Create(ctx, fx.alice, req); !errors.Is(err, ErrNotFound) {
		t.Fatalf("create for a deleted file: %v, want ErrNotFound", err)
	}
	x2WaitGoroutines(t, base, "after the file vanished")
}

// TestX2KeyframesScanAndPlayIndexSameFile: a scan-style SetKeyframes racing
// the on-demand index of the same file never errors or deadlocks, and a
// scan-written index with the file's real size and mtime is used without a
// worker call.
func TestX2KeyframesScanAndPlayIndexSameFile(t *testing.T) {
	ctx := context.Background()
	fx, _ := x2Fixture(t, 0)
	req := CreateRequest{ItemID: fx.f.MatrixID, MediaFileID: fx.hlsFileID, Capabilities: appleTVCaps()}
	loc, err := fx.f.Store.GetMediaFile(ctx, fx.f.Admin(), fx.hlsFileID)
	if err != nil {
		t.Fatal(err)
	}
	size, mtime, err := fx.svc.statMedia(loc)
	if err != nil {
		t.Fatal(err)
	}
	// The scan indexes with the file's real stat (the fixture's rows say
	// 1000/1, which a real scan would have updated).
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			if err := fx.f.Store.SetKeyframes(ctx, fx.hlsFileID, 0, x2Index(size, mtime)); err != nil {
				t.Errorf("scan SetKeyframes: %v", err)
			}
		}()
		go func() {
			defer wg.Done()
			if _, err := fx.svc.Create(ctx, fx.signIn(fx.f.AliceID, fmt.Sprintf("dev-race-%d", i), false), req); err != nil {
				t.Errorf("create: %v", err)
			}
		}()
	}
	wg.Wait()
	fx.drain()
	before := len(fx.w.Counts().KeyframesReqs)
	if _, err := fx.svc.Create(ctx, fx.alice, req); err != nil {
		t.Fatal(err)
	}
	if got := len(fx.w.Counts().KeyframesReqs); got != before {
		t.Fatalf("a stored current index did not stop the worker call: %d -> %d", before, got)
	}
}

func x2Index(size, mtime int64) library.KeyframeIndex {
	var ts []int64
	for t := int64(0); t < 600_000; t += 2000 {
		ts = append(ts, t)
	}
	return library.KeyframeIndex{Size: size, Mtime: mtime, TimesMS: ts, DurationMs: 600_000}
}
