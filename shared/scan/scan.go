// Package scan is the scan framework every library kind shares: it lists
// library folders through a Source, diffs what it finds against the
// recorded files, applies the safety brakes, keeps the scan report and runs
// scans one per library at a time. What a kind adds (which files it wants,
// how they group into items, what the worker probes, how the result lands
// in the kind's tables) is its Classifier.
//
// A scan runs in phases, each of which commits before the next starts:
//
//  1. walk: each library folder's Source lists its tree (folder.go for an
//     import folder);
//  2. classify: the kind's classifier turns the trees into a plan whose
//     originals (the media files) the framework sees;
//  3. diff: the originals are matched to the recorded files by (folder,
//     rel_path), then by file key to follow renames (diff.go);
//  4. mode step: the library's storage mode handles each original (mode.go);
//  5. apply: the kind writes its plan, then the framework decides which
//     vanished files are missing and which are gone, brakes applied, and
//     the kind records that;
//  6. process: the kind's worker phases (probes, artwork).
//
// No transaction is ever held across a worker call or file read.
package scan

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// Scan states.
const (
	Queued    = "queued"
	Running   = "running"
	Done      = "done"
	Failed    = "failed"
	Cancelled = "cancelled"
)

// What started a scan (Scan.Trigger).
const (
	// TriggerManual is an admin's request (the admin API, the CLI).
	TriggerManual = "manual"
	// TriggerWatch is the file watcher, after changes in the library went
	// quiet.
	TriggerWatch = "watch"
	// TriggerSchedule is the periodic scan schedule.
	TriggerSchedule = "schedule"
)

// ErrConflict: a scan of the library is already queued or running in this
// process.
var ErrConflict = errors.New("scan: conflict")

// Counters are the totals a scan reports.
type Counters struct {
	FilesSeen    int64
	FilesAdded   int64
	FilesChanged int64
	FilesRemoved int64
	ItemsAdded   int64
	ItemsRemoved int64
}

// Changed reports whether a scan changed anything users can see.
func (c Counters) Changed() bool {
	return c.FilesAdded+c.FilesChanged+c.FilesRemoved+c.ItemsAdded+c.ItemsRemoved > 0
}

// Scan is a scan row.
type Scan struct {
	ID         string
	LibraryID  string
	State      string
	StartedAt  *int64
	FinishedAt *int64
	Counters
	Error     string
	CreatedAt int64
	// Trigger is what started the scan: TriggerManual, TriggerWatch or
	// TriggerSchedule.
	Trigger string
}

// Entry is one line of a scan report.
type Entry struct {
	ID       int64  // assigned on insert
	Severity string // info | warning | error
	Code     string
	RelPath  string
	Message  string
}

// Folder is one library folder: a path relative to a named media root.
type Folder struct {
	ID   string
	Root string
	Path string // clean, relative, '.' for the whole root
}

// Library is a library as a scan sees it.
type Library struct {
	ID      string
	Kind    string
	Mode    string // ModeVault or ModeNative
	Folders []Folder
}

// Known is a recorded file of a library folder.
type Known struct {
	ID           string
	RelPath      string
	FileKey      string
	Size         int64
	Mtime        int64
	ItemID       string
	ProbedAt     *int64
	MissingSince *int64
	ProbeError   string // the last probe's error, "" when it succeeded or never ran
	// ProbeErrorCode is the machine code of ProbeError (a worker error
	// code), "" when unknown.
	ProbeErrorCode string
}

// Store is what the framework reads and writes: scan rows, the report, the
// library and its recorded files.
type Store interface {
	// CreateScanWith queues a scan of a library, recording its trigger.
	CreateScanWith(ctx context.Context, libraryID, trigger string) (Scan, error)
	MarkScanRunning(ctx context.Context, id string) error
	GetScan(ctx context.Context, id string) (Scan, error)
	MarkScanFinished(ctx context.Context, id, state string, c Counters, errMsg string) error
	AddScanEntries(ctx context.Context, scanID string, entries []Entry) error
	ScanLibrary(ctx context.Context, id string) (Library, error)
	KnownFiles(ctx context.Context, folderID string) ([]Known, error)
}

// Deps is everything a Service needs.
type Deps struct {
	Store Store
	// Classifiers maps a library kind to its classifier.
	Classifiers map[string]Classifier
	// Roots maps a media root name to its absolute directory, the same
	// names the worker is configured with.
	Roots  map[string]string
	Logger *slog.Logger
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
	open   func(Folder) Source
	steps  map[string]ModeStep // by storage mode; tests replace it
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
	// TriggerManual (the default when empty), TriggerWatch or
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
		deps.Logger = logging.Discard()
	}
	deps.MissingGrace = max(deps.MissingGrace, 0)
	base, stop := context.WithCancelCause(context.Background())
	roots := deps.Roots
	return &Service{
		deps: deps, log: deps.Logger, base: base, stop: stop,
		open:  func(f Folder) Source { return NewFolderSource(roots, f) },
		steps: modeSteps(),
		byLib: map[string]*run{}, byScan: map[string]*run{},
	}, nil
}

// Start records a queued scan for the library and runs it in the
// background. It returns ErrConflict if one is already queued or running
// for that library in this process, and the store's errors otherwise.
func (s *Service) Start(ctx context.Context, libraryID string) (Scan, error) {
	return s.StartWith(ctx, libraryID, StartOptions{})
}

// StartWith is Start with options.
func (s *Service) StartWith(ctx context.Context, libraryID string, opts StartOptions) (Scan, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return Scan{}, errors.New("scan: service is closed")
	}
	if _, busy := s.byLib[libraryID]; busy {
		s.mu.Unlock()
		return Scan{}, fmt.Errorf("%w: a scan of this library is already queued or running", ErrConflict)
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
		return Scan{}, err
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
	if sc.State != Queued && sc.State != Running {
		return fmt.Errorf("%w: the scan already finished", ErrConflict)
	}
	// Queued or running but not ours (another process, or a stale row):
	// record the cancellation.
	return s.deps.Store.MarkScanFinished(ctx, scanID, Cancelled, sc.Counters, "cancelled")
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

// ErrWorkerUnreachable ends a scan whose kind could not reach the media
// worker; a classifier wraps it so the scan's log line names that cause.
var ErrWorkerUnreachable = errors.New("media worker unreachable")

// errShuttingDown is the cause a scan is cancelled with when the service
// closes; such a scan is recorded as cancelled with this as its error.
var errShuttingDown = errors.New("server shutting down")

// execute runs one scan to its end and records the outcome.
func (s *Service) execute(ctx context.Context, r *run) {
	log := s.log.With("scan_id", r.scanID, "library_id", r.libraryID)
	jctx, jcancel := context.WithCancel(ctx)
	j := &Job{s: s, ScanID: r.scanID, opts: r.opts, Log: log, Report: &Report{}, cancel: jcancel}
	j.Library.ID = r.libraryID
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
		defer j.RecoverPanic()
		return j.run(jctx)
	}()

	// The outcome is recorded even when the scan's context is cancelled.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	state, msg := Done, ""
	switch p := j.panicked(); {
	case p != "":
		state, msg = Failed, "internal error: "+p
	case err == nil:
		msg = strings.Join(j.problems, "; ")
	case ctx.Err() != nil:
		// Whatever error the cancellation surfaced as (a rolled-back
		// transaction, an aborted request), the scan was cancelled.
		state, msg = Cancelled, "cancelled"
		if errors.Is(context.Cause(ctx), errShuttingDown) {
			msg = errShuttingDown.Error()
		}
	default:
		state, msg = Failed, err.Error()
	}
	if len(msg) > 1000 {
		msg = strings.ToValidUTF8(msg[:1000], "")
	}
	if ferr := j.Report.flush(fctx, s.deps.Store, r.scanID); ferr != nil {
		log.Warn("scan: write report", "error", ferr)
	}
	if ferr := s.deps.Store.MarkScanFinished(fctx, r.scanID, state, j.Counters, msg); ferr != nil {
		log.Error("scan: record finish", "error", ferr)
	}
	level := slog.LevelInfo
	if state == Failed {
		level = slog.LevelError
	}
	// The message stays in the scan's row: it can name files and folders.
	// A failure's cause is logged as a fixed word instead.
	attrs := []any{"state", state, "problems", len(j.problems)}
	if state == Failed {
		cause := "error"
		switch {
		case errors.Is(err, ErrWorkerUnreachable):
			cause = "worker_unreachable"
		case j.panicked() != "":
			cause = "panic"
		}
		attrs = append(attrs, "cause", cause)
	}
	log.Log(fctx, level, "scan finished", append(attrs, "duration", time.Since(start).Round(time.Millisecond),
		"files_seen", j.Counters.FilesSeen, "files_added", j.Counters.FilesAdded, "files_changed", j.Counters.FilesChanged,
		"files_removed", j.Counters.FilesRemoved, "items_added", j.Counters.ItemsAdded, "items_removed", j.Counters.ItemsRemoved,
		"probes", j.Probes.Load(), "images", j.Images.Load())...)
}

// RecoverPanic, deferred at the top of every goroutine a scan runs, turns a
// panic into a failed scan: it is logged with its stack, recorded, and the
// scan's context is cancelled so the other goroutines stop.
func (j *Job) RecoverPanic() {
	p := recover()
	if p == nil {
		return
	}
	j.Log.Error("scan panicked", "panic", p, "stack", string(debug.Stack()))
	msg := fmt.Sprint(p)
	j.panicMsg.CompareAndSwap(nil, &msg)
	j.cancel()
}

// panicked is the message of the first panic of the scan, "" if none.
func (j *Job) panicked() string {
	if p := j.panicMsg.Load(); p != nil {
		return *p
	}
	return ""
}

// Go runs fn in a goroutine guarded by RecoverPanic.
func (j *Job) Go(wg *sync.WaitGroup, fn func()) {
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer j.RecoverPanic()
		fn()
	}()
}
