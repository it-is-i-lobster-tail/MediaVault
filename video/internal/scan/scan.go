// Package scan walks library folders, classifies what it finds with the
// library kind's classifier, and records the result through the library
// store. It is the only writer of items and media files.
//
// A scan runs in phases, each of which commits before the next starts:
//
//  1. walk: each library folder is listed through an os.Root into an
//     in-memory Dir tree (walk.go);
//  2. classify: a pure function of the tree (and small sidecar texts) per
//     library kind turns it into a plan of Items (movies.go, shows.go,
//     youtube.go);
//  3. apply: the plan is diffed against the recorded media files and
//     written in one short transaction per top-level item (apply.go);
//  4. probe: new and changed files go to the media worker (probe.go);
//  5. artwork: three JPEG widths per item and kind (artwork.go).
//
// No transaction is ever held across a worker call or file read.
package scan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// Deps is everything a Service needs.
type Deps struct {
	Store  *library.Store
	Worker *worker.Client
	// Roots maps a media root name to its absolute directory, the same
	// names the worker is configured with.
	Roots map[string]string
	// DataDir is MediaVault's data directory; artwork is written below it.
	DataDir string
	Logger  *slog.Logger

	// Concurrency caps simultaneous worker requests per scan; 0 means 3.
	Concurrency int
	// RetryBase is the first back-off delay after a busy or failed worker
	// request; 0 means 250ms. Tests make it small.
	RetryBase time.Duration
	// MissingGrace is how long a file must have been missing before a scan
	// nobody asked for (trigger watch or schedule) deletes it
	// (MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE). Manual and forced scans delete on the
	// second scan that cannot find a file, whatever this is; 0 makes
	// unattended scans do the same.
	MissingGrace time.Duration
}

// Service runs scans, at most one per library at a time.
type Service struct {
	deps   Deps
	log    *slog.Logger
	base   context.Context
	stop   context.CancelCauseFunc
	mu     sync.Mutex
	byLib  map[string]*run
	byScan map[string]*run
	wg     sync.WaitGroup
	closed bool
}

type run struct {
	scanID    string
	libraryID string
	opts      StartOptions
	cancel    context.CancelFunc
	done      chan struct{}
}

// StartOptions changes how one scan treats what it finds.
type StartOptions struct {
	// Force lifts the brakes that keep vanished files: files of a folder
	// where nearly everything vanished at once (mass_missing) are deleted
	// on schedule, and a folder that held files and now holds no video is
	// scanned as empty instead of being treated as unavailable. A folder
	// that cannot be opened is never scanned, forced or not.
	Force bool
	// Trigger is what started the scan, recorded in its row:
	// library.TriggerManual (the default when empty), TriggerWatch or
	// TriggerSchedule. A watch or scheduled scan deletes a vanished file
	// only once it has been missing for Deps.MissingGrace; nothing else
	// about how the scan runs changes. The file watcher and the schedule
	// never set Force.
	Trigger string
}

// New returns a Service. It does not start anything.
func New(deps Deps) (*Service, error) {
	if deps.Store == nil {
		return nil, errors.New("scan: a store is required")
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Concurrency <= 0 {
		deps.Concurrency = 3
	}
	if deps.RetryBase <= 0 {
		deps.RetryBase = 250 * time.Millisecond
	}
	deps.MissingGrace = max(deps.MissingGrace, 0)
	base, stop := context.WithCancelCause(context.Background())
	return &Service{
		deps: deps, log: deps.Logger, base: base, stop: stop,
		byLib: map[string]*run{}, byScan: map[string]*run{},
	}, nil
}

// Start records a queued scan for the library and runs it in the
// background. It returns library.ErrConflict if one is already queued or
// running for that library and library.ErrNotFound for an unknown library.
func (s *Service) Start(ctx context.Context, libraryID string) (library.Scan, error) {
	return s.StartWith(ctx, libraryID, StartOptions{})
}

// StartWith is Start with options.
func (s *Service) StartWith(ctx context.Context, libraryID string, opts StartOptions) (library.Scan, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return library.Scan{}, errors.New("scan: service is closed")
	}
	if _, busy := s.byLib[libraryID]; busy {
		s.mu.Unlock()
		return library.Scan{}, fmt.Errorf("%w: a scan of this library is already queued or running", library.ErrConflict)
	}
	// Reserve the library before the store call so two concurrent Starts
	// cannot both get through; the store's own check covers other processes.
	r := &run{libraryID: libraryID, opts: opts, done: make(chan struct{})}
	s.byLib[libraryID] = r
	s.mu.Unlock()

	sc, err := s.deps.Store.CreateScanWith(ctx, libraryID, opts.Trigger)
	if err != nil {
		s.mu.Lock()
		delete(s.byLib, libraryID)
		s.mu.Unlock()
		return library.Scan{}, err
	}
	rctx, cancel := context.WithCancel(s.base)
	s.mu.Lock()
	r.scanID, r.cancel = sc.ID, cancel
	s.byScan[sc.ID] = r
	s.wg.Add(1)
	s.mu.Unlock()
	go s.execute(rctx, r)
	return sc, nil
}

// Cancel asks a queued or running scan to stop. The scan ends in state
// "cancelled"; work already committed stays.
func (s *Service) Cancel(ctx context.Context, scanID string) error {
	s.mu.Lock()
	r := s.byScan[scanID]
	s.mu.Unlock()
	if r != nil {
		r.cancel()
		return nil
	}
	sc, err := s.deps.Store.GetScan(ctx, scanID)
	if err != nil {
		return err
	}
	if sc.State != library.ScanQueued && sc.State != library.ScanRunning {
		return fmt.Errorf("%w: the scan already finished", library.ErrConflict)
	}
	// Queued or running but not ours (another process, or a stale row):
	// record the cancellation.
	return s.deps.Store.MarkScanFinished(ctx, scanID, library.ScanCancelled, sc.ScanCounters, "cancelled")
}

// Close cancels running scans and waits for them, until ctx is done.
func (s *Service) Close(ctx context.Context) error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.stop(errShuttingDown)
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("scan: close: %w", ctx.Err())
	}
}

// Wait blocks until the scan finishes or ctx is done. It returns at once
// for a scan this Service is not running.
func (s *Service) Wait(ctx context.Context, scanID string) error {
	s.mu.Lock()
	r := s.byScan[scanID]
	s.mu.Unlock()
	if r == nil {
		return nil
	}
	select {
	case <-r.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// errShuttingDown is the cause a scan is cancelled with when the service
// closes; such a scan is recorded as cancelled with this as its error.
var errShuttingDown = errors.New("server shutting down")

// testHook, when set (by tests only), runs at fixed points of a scan with
// the phase and a path: "classify" with each folder's report path in the
// scan's goroutine, "probe" and "image" with a file's report path in the
// worker goroutines before each request. It lets tests inject panics.
var testHook func(phase, path string)

func hook(phase, path string) {
	if testHook != nil {
		testHook(phase, path)
	}
}

// execute runs one scan to its end and records the outcome.
func (s *Service) execute(ctx context.Context, r *run) {
	log := s.log.With("scan_id", r.scanID, "library_id", r.libraryID)
	jctx, jcancel := context.WithCancel(ctx)
	j := &job{s: s, scanID: r.scanID, libraryID: r.libraryID, opts: r.opts, log: log, rep: &Report{}, cancel: jcancel}
	defer func() {
		jcancel()
		s.mu.Lock()
		delete(s.byLib, r.libraryID)
		delete(s.byScan, r.scanID)
		s.mu.Unlock()
		close(r.done)
		r.cancel()
		s.wg.Done()
	}()

	start := time.Now()
	err := func() (err error) {
		defer j.recoverPanic()
		return j.run(jctx)
	}()

	// The outcome is recorded even when the scan's context is cancelled.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	state, msg := library.ScanDone, ""
	switch p := j.panicked(); {
	case p != "":
		state, msg = library.ScanFailed, "internal error: "+p
	case err == nil:
		msg = strings.Join(j.problems, "; ")
	case ctx.Err() != nil:
		// Whatever error the cancellation surfaced as (a rolled-back
		// transaction, an aborted request), the scan was cancelled.
		state, msg = library.ScanCancelled, "cancelled"
		if errors.Is(context.Cause(ctx), errShuttingDown) {
			msg = errShuttingDown.Error()
		}
	default:
		state, msg = library.ScanFailed, err.Error()
	}
	if len(msg) > 1000 {
		msg = strings.ToValidUTF8(msg[:1000], "")
	}
	if ferr := j.rep.flush(fctx, s.deps.Store, r.scanID); ferr != nil {
		log.Warn("scan: write report", "err", ferr)
	}
	if ferr := s.deps.Store.MarkScanFinished(fctx, r.scanID, state, j.counters, msg); ferr != nil {
		log.Error("scan: record finish", "err", ferr)
	}
	level := slog.LevelInfo
	if state == library.ScanFailed {
		level = slog.LevelError
	}
	log.Log(fctx, level, "scan finished", "state", state, "error", msg, "duration", time.Since(start).Round(time.Millisecond),
		"files_seen", j.counters.FilesSeen, "files_added", j.counters.FilesAdded, "files_changed", j.counters.FilesChanged,
		"files_removed", j.counters.FilesRemoved, "items_added", j.counters.ItemsAdded, "items_removed", j.counters.ItemsRemoved,
		"probes", j.probes.Load(), "images", j.images.Load())
}

// recoverPanic, deferred at the top of every goroutine a scan runs, turns a
// panic into a failed scan: it is logged with its stack, recorded, and the
// scan's context is cancelled so the other goroutines stop.
func (j *job) recoverPanic() {
	p := recover()
	if p == nil {
		return
	}
	j.log.Error("scan panicked", "panic", p, "stack", string(debug.Stack()))
	msg := fmt.Sprint(p)
	j.panicMsg.CompareAndSwap(nil, &msg)
	j.cancel()
}

// panicked is the message of the first panic of the scan, "" if none.
func (j *job) panicked() string {
	if p := j.panicMsg.Load(); p != nil {
		return *p
	}
	return ""
}

// goSafe runs fn in a goroutine guarded by recoverPanic.
func (j *job) goSafe(wg *sync.WaitGroup, fn func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer j.recoverPanic()
		fn()
	}()
}

// folderState is one library folder during a scan.
type folderState struct {
	library.Folder
	root  *os.Root // the library folder, nil when unavailable
	media *os.Root // the media root it is in
	tree  *Dir
	stats walkStats
	ok    bool // walked; only then can its vanished files be missing
}

func (f *folderState) close() {
	if f.root != nil {
		f.root.Close()
	}
	if f.media != nil {
		f.media.Close()
	}
}

// reportPath is the report form of a folder-relative path.
func (f *folderState) reportPath(rel string) string { return reportPath(f.Root, f.Path, rel) }

// workerPath is the root-relative path the worker is given for a file.
func (f *folderState) workerPath(rel string) string {
	if f.Path == "" || f.Path == "." {
		return rel
	}
	return f.Path + "/" + rel
}

// ArtworkRelPath is where an artwork size lives relative to the data
// directory: artwork/<first two characters of id>/<id>-<s|m|l>.jpg.
// size is "small", "medium" or "large"; ok is false for anything else or
// for an id that is not a plain UUID.
func ArtworkRelPath(artworkID, size string) (rel string, ok bool) {
	suffix, ok := ArtworkFileSuffix(size)
	if !ok {
		return "", false
	}
	if len(artworkID) != 36 {
		return "", false
	}
	for i := 0; i < len(artworkID); i++ {
		c := artworkID[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c == '-') {
			return "", false
		}
	}
	return "artwork/" + artworkID[:2] + "/" + artworkID + suffix, true
}

// ArtworkFileSuffix is how the file name of an artwork size ends ("-s.jpg"
// for "small"); ok is false for an unknown size. The warm-up selects the
// grid sizes by it.
func ArtworkFileSuffix(size string) (suffix string, ok bool) {
	switch size {
	case "small":
		return "-s.jpg", true
	case "medium":
		return "-m.jpg", true
	case "large":
		return "-l.jpg", true
	}
	return "", false
}
