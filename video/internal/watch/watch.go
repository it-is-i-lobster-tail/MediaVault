// Package watch starts scans by itself: when files in a library change (the
// file watcher) and on a period (scheduled scans). It never scans on its
// own: every scan goes through the scan service's StartWith, the entry
// point the admin route uses, recording what started it, so the scan's
// safety rules and brakes apply unchanged and its end reaches the event
// stream like any other scan's (library.changed).
//
// Watching: on Linux, inotify through the standard syscall package watches
// every directory of every library folder; a slow poll of every library is
// the net for what inotify cannot see (an NFS server changed by other
// clients). Libraries inotify cannot fully cover (the watch cap, the
// kernel's limits, an unreadable folder) and every library on other
// platforms are polled at the poll interval. Either way the watcher only
// lists directories and stats their entries, through os.Root on the media
// root; it never opens a media file.
//
// Debounce (debounce.go): a change marks its library dirty; once the
// library has seen no change for the quiet period (or, while changes keep
// coming, max(10 x quiet, 5 min) after the first change not yet covered), a
// scan with trigger "watch" starts, never forced, at most one per library,
// never while a scan of it runs; changes during a scan start another one
// after it. A watch or scheduled scan deletes a vanished file only once it
// has been missing for the scan service's grace.
//
// The watcher follows libraries created, changed or deleted while the
// server runs (the store's OnLibrariesChanged hook, and a periodic
// reconcile as a net). When a library's watch is (re)built, a change newer
// than its last scan (a file or directory mtime) counts as a change: what
// changed while the server was down, or while it was starting, is scanned.
package watch

import (
	"context"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// Scanner starts scans; *scan.Service implements it.
type Scanner interface {
	StartWith(ctx context.Context, libraryID string, opts scan.StartOptions) (scan.Scan, error)
	// Wait blocks until the scan finishes; it returns at once for a scan
	// that is not running.
	Wait(ctx context.Context, scanID string) error
}

// Libraries is the part of the library store the watcher reads;
// *library.Store implements it.
type Libraries interface {
	ListLibraries(ctx context.Context, a access.Set) ([]library.Library, error)
	LastScanTimes(ctx context.Context) (map[string]int64, error)
	OnLibrariesChanged(fn func())
}

// Options tune the watcher. FromConfig fills them from the configuration;
// a zero value means the default only where said.
type Options struct {
	// Mode is config.WatchAuto, WatchPoll or WatchOff ("" is auto).
	Mode string
	// PollInterval is how often a polled library is listed; 0 means
	// config.DefaultWatchPollInterval.
	PollInterval time.Duration
	// NetInterval is how often a library fully watched by inotify is
	// polled all the same; 0 means 10 times PollInterval.
	NetInterval time.Duration
	// Quiet is how long a library must be quiet before its watch scan; 0
	// starts it at the first change.
	Quiet time.Duration
	// Retry is how long a library waits to try again when its scan could
	// not start (another scan of it running); 0 means Quiet, at least 1 s.
	Retry time.Duration
	// MaxDirs caps inotify watches over all libraries; 0 uses no inotify
	// at all (every library is polled).
	MaxDirs int
	// ScanInterval is the scan schedule's period; 0 is off.
	ScanInterval time.Duration
	// Reconcile is how often the library list is reread besides the
	// store's hook; 0 means 5 minutes.
	Reconcile time.Duration
}

// FromConfig returns the Options of a server configuration.
func FromConfig(c config.Watch) Options {
	return Options{Mode: c.Mode, PollInterval: c.PollInterval, Quiet: c.Quiet, MaxDirs: c.MaxDirs, ScanInterval: c.ScanInterval}
}

// Deps is what a Service needs.
type Deps struct {
	Libraries Libraries
	Scans     Scanner
	// Roots maps a media root name to its absolute directory.
	Roots   map[string]string
	Options Options
	Logger  *slog.Logger
	// Clock nil is the real clock.
	Clock Clock
}

// Service watches libraries and runs the scan schedule until its context
// ends.
type Service struct {
	d      Deps
	o      Options
	log    *slog.Logger
	clock  Clock
	budget *budget

	reconcile chan struct{} // a library changed: reread the list (cap 1)

	// Changes reported by the watchers, collected for the coordinator.
	chMu    sync.Mutex
	changes map[string]time.Time
	wake    chan struct{} // cap 1

	finished chan string // a scan this service started ended
	libsCh   chan []string
	builds   chan struct{} // libraries building their watches (cap startupBuilds)
	wg       sync.WaitGroup
	running  atomic.Bool
}

// New returns a Service; Run starts it.
func New(d Deps) (*Service, error) {
	if d.Libraries == nil || d.Scans == nil {
		return nil, errors.New("watch: libraries and scans are required")
	}
	o := d.Options
	switch o.Mode {
	case "":
		o.Mode = config.WatchAuto
	case config.WatchAuto, config.WatchPoll, config.WatchOff:
	default:
		return nil, fmt.Errorf("watch: unknown mode %q", o.Mode)
	}
	if o.PollInterval <= 0 {
		o.PollInterval = config.DefaultWatchPollInterval
	}
	if o.NetInterval <= 0 {
		o.NetInterval = 10 * o.PollInterval
	}
	o.Quiet = max(o.Quiet, 0)
	if o.Retry <= 0 {
		o.Retry = max(o.Quiet, time.Second)
	}
	o.MaxDirs = max(o.MaxDirs, 0)
	if o.ScanInterval < 0 {
		o.ScanInterval = 0
	}
	if o.Reconcile <= 0 {
		o.Reconcile = 5 * time.Minute
	}
	if d.Logger == nil {
		d.Logger = logging.Discard()
	}
	if d.Clock == nil {
		d.Clock = realClock{}
	}
	b := &budget{}
	b.left.Store(int64(o.MaxDirs))
	return &Service{
		d: d, o: o, log: d.Logger, clock: d.Clock, budget: b,
		reconcile: make(chan struct{}, 1),
		changes:   map[string]time.Time{}, wake: make(chan struct{}, 1),
		finished: make(chan string), libsCh: make(chan []string),
		builds: make(chan struct{}, startupBuilds),
	}, nil
}

// Run watches and schedules until ctx ends, then stops every goroutine it
// started before it returns. It runs once per Service.
func (s *Service) Run(ctx context.Context) error {
	if !s.running.CompareAndSwap(false, true) {
		return errors.New("watch: already running")
	}
	s.d.Libraries.OnLibrariesChanged(func() {
		select {
		case s.reconcile <- struct{}{}:
		default:
		}
	})
	s.log.Info("watch: starting", "mode", s.o.Mode, "poll_interval", s.o.PollInterval,
		"quiet", s.o.Quiet, "max_dirs", s.o.MaxDirs, "scan_interval", s.o.ScanInterval,
		"inotify", s.o.Mode == config.WatchAuto && inotifyAvailable && s.o.MaxDirs > 0)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.coordinate(ctx)
	}()
	s.manage(ctx)
	s.wg.Wait()
	return nil
}

// changed records a change in lib, from any goroutine.
func (s *Service) changed(lib string) { s.changedAt(lib, s.clock.Now()) }

// changedAt records a change in lib dated at, which may be in the future
// (the debouncer then counts its quiet period from there).
func (s *Service) changedAt(lib string, at time.Time) {
	s.chMu.Lock()
	s.changes[lib] = at
	s.chMu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *Service) takeChanges() map[string]time.Time {
	s.chMu.Lock()
	defer s.chMu.Unlock()
	if len(s.changes) == 0 {
		return nil
	}
	c := s.changes
	s.changes = map[string]time.Time{}
	return c
}

// coordinate is the one goroutine that starts scans: the debounce state
// machine and the schedule.
func (s *Service) coordinate(ctx context.Context) {
	deb := newDebouncer(s.o.Quiet, s.o.Retry)
	known := map[string]bool{}
	slots := map[string]time.Time{} // next scheduled slot by library
	var timer Timer
	defer func() {
		if timer != nil {
			timer.Stop()
		}
	}()
	for {
		// Scans that have ended are taken first: a slot whose timer won the
		// select below against the previous scan's end would otherwise be
		// skipped as running, and wait a whole period.
		for drained := false; !drained; {
			select {
			case lib := <-s.finished:
				deb.finished(lib)
			default:
				drained = true
			}
		}
		now := s.clock.Now()
		for lib, at := range s.takeChanges() {
			if known[lib] {
				deb.change(lib, at)
			}
		}
		for _, lib := range deb.due(now) {
			s.start(ctx, deb, lib, scan.TriggerWatch, now)
		}
		if s.o.ScanInterval > 0 {
			s.runSlots(ctx, deb, slots, now)
		}

		next, ok := deb.next()
		for _, at := range slots {
			if !ok || at.Before(next) {
				next, ok = at, true
			}
		}
		if timer != nil {
			timer.Stop()
			timer = nil
		}
		var fire <-chan time.Time
		if ok {
			timer = s.clock.NewTimer(max(next.Sub(now), 0))
			fire = timer.C()
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-fire:
		case lib := <-s.finished:
			deb.finished(lib)
		case libs := <-s.libsCh:
			set := map[string]bool{}
			for _, lib := range libs {
				set[lib] = true
				if !known[lib] && s.o.ScanInterval > 0 {
					slots[lib] = nextSlot(lib, s.o.ScanInterval, now)
				}
			}
			for lib := range known {
				if !set[lib] {
					deb.forget(lib)
					delete(slots, lib)
				}
			}
			known = set
		}
	}
}

// runSlots starts the scheduled scans whose slot has come.
func (s *Service) runSlots(ctx context.Context, deb *debouncer, slots map[string]time.Time, now time.Time) {
	var due []string
	for lib, at := range slots {
		if !at.After(now) {
			due = append(due, lib)
		}
	}
	if len(due) == 0 {
		return
	}
	slices.Sort(due)
	last, err := s.d.Libraries.LastScanTimes(ctx)
	if err != nil {
		if ctx.Err() == nil {
			s.log.Warn("watch: read last scan times; scheduled scans wait for their next slot", "error", err)
		}
		last = nil
	}
	for _, lib := range due {
		slot := slots[lib]
		slots[lib] = nextSlot(lib, s.o.ScanInterval, now)
		if last == nil {
			continue
		}
		ms, has := last[lib]
		switch {
		case !shouldRun(slot, ms, has, s.o.ScanInterval):
			s.log.Debug("watch: scheduled scan skipped: a scan ran within the period", "library_id", lib)
		case !deb.idle(lib):
			s.log.Debug("watch: scheduled scan skipped: a scan of the library is running", "library_id", lib)
		default:
			s.start(ctx, deb, lib, scan.TriggerSchedule, now)
		}
	}
}

// start starts a scan of lib through the scan service's one entry point.
func (s *Service) start(ctx context.Context, deb *debouncer, lib, trigger string, now time.Time) {
	sc, err := s.d.Scans.StartWith(ctx, lib, scan.StartOptions{Trigger: trigger})
	switch {
	case err == nil:
		deb.started(lib)
		s.log.Info("watch: scan started", "library_id", lib, "scan_id", sc.ID, "trigger", trigger)
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			if s.d.Scans.Wait(ctx, sc.ID) != nil {
				return // shutting down
			}
			select {
			case s.finished <- lib:
			case <-ctx.Done():
			}
		}()
	case errors.Is(err, library.ErrNotFound):
		deb.forget(lib)
	case trigger == scan.TriggerSchedule:
		// A scan of it already running counts as one within the period.
		if !busy(err) && ctx.Err() == nil {
			s.log.Warn("watch: scheduled scan not started", "library_id", lib, "error", err)
		}
	default:
		if !busy(err) && ctx.Err() == nil {
			s.log.Warn("watch: scan not started; trying again", "library_id", lib, "error", err, "retry", s.o.Retry)
		}
		deb.refused(lib, now)
	}
}

// manage keeps one watch per library, following the library list, until
// ctx ends.
func (s *Service) manage(ctx context.Context) {
	watches := map[string]*libWatch{}
	defer func() {
		for _, w := range watches {
			w.stop()
		}
	}()
	t := time.NewTicker(s.o.Reconcile)
	defer t.Stop()
	for {
		libs, err := s.d.Libraries.ListLibraries(ctx, access.System)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.log.Warn("watch: list libraries", "error", err)
		} else {
			ids := make([]string, 0, len(libs))
			for _, lib := range libs {
				ids = append(ids, lib.ID)
			}
			// The coordinator learns the list first, so a change the new
			// watches report is not dropped as one of an unknown library.
			select {
			case s.libsCh <- ids:
			case <-ctx.Done():
				return
			}
			if s.o.Mode != config.WatchOff {
				s.syncWatches(ctx, watches, libs)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-s.reconcile:
		case <-t.C:
		}
	}
}

// syncWatches starts, rebuilds and stops library watches to match libs.
func (s *Service) syncWatches(ctx context.Context, watches map[string]*libWatch, libs []library.Library) {
	seen := map[string]bool{}
	for _, lib := range libs {
		seen[lib.ID] = true
		key := foldersKey(lib.Folders)
		if w := watches[lib.ID]; w != nil {
			if w.key == key {
				continue
			}
			w.stop()
		}
		watches[lib.ID] = s.startLib(ctx, lib, key)
	}
	for id, w := range watches {
		if !seen[id] {
			w.stop()
			delete(watches, id)
		}
	}
}

func foldersKey(fs []library.Folder) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		parts[i] = f.Root + ":" + f.Path
	}
	slices.Sort(parts)
	return strings.Join(parts, "\x00")
}

// inotifier is a running inotify watch of one library.
type inotifier interface {
	complete() bool
	retry()
	watched() int
	close()
}

// libWatch watches one library.
type libWatch struct {
	key    string
	cancel context.CancelFunc
	done   chan struct{}
}

func (w *libWatch) stop() {
	w.cancel()
	<-w.done
}

func (s *Service) startLib(ctx context.Context, lib library.Library, key string) *libWatch {
	lctx, cancel := context.WithCancel(ctx)
	w := &libWatch{key: key, cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(w.done)
		s.watchLib(lctx, lib)
	}()
	return w
}

// startupBuilds is how many libraries build their watches (inotify watches
// and the first listing) at once: at start-up every library does, and a
// server with many large libraries would otherwise list them all at the
// same moment.
const startupBuilds = 2

// startupSpread is the window over which libraries found changed when
// their watch is built have their scans spread: ten quiet periods, at most
// five minutes. Each library's place in it is stable (a hash of its id),
// so a restart of a server with many changed libraries does not start all
// their scans at the same instant.
func startupSpread(quiet time.Duration) time.Duration { return min(10*quiet, 5*time.Minute) }

// startupDelay is lib's place in the start-up spread.
func startupDelay(lib string, quiet time.Duration) time.Duration {
	spread := startupSpread(quiet)
	if spread <= 0 {
		return 0
	}
	return slotOffset(lib, spread)
}

// watchLib runs one library's watch until ctx ends.
func (s *Service) watchLib(ctx context.Context, lib library.Library) {
	select {
	case s.builds <- struct{}{}:
	case <-ctx.Done():
		return
	}
	building := true
	doneBuilding := func() {
		if building {
			building = false
			<-s.builds
		}
	}
	defer doneBuilding()
	log := s.log.With("library_id", lib.ID)
	folders := slices.Clone(lib.Folders)
	notify := func() { s.changed(lib.ID) }
	var ino inotifier
	if s.o.Mode == config.WatchAuto && inotifyAvailable && s.o.MaxDirs > 0 {
		var err error
		ino, err = startInotify(log, s.d.Roots, folders, s.budget, notify)
		if err != nil {
			log.Warn("watch: inotify unavailable for this library; polling it", "error", errCode(err), "poll_interval", s.o.PollInterval)
			ino = nil
		} else {
			defer ino.close()
		}
	}
	for _, f := range folders {
		if _, ok := s.d.Roots[f.Root]; !ok {
			log.Warn("watch: media root of a library folder is not configured; not watched", "root", f.Root)
		}
	}

	snap, err := takeSnapshot(ctx, s.d.Roots, folders)
	if err != nil {
		return // cancelled
	}
	doneBuilding()
	if h := testBaselined.Load(); h != nil {
		(*h)(lib.ID)
	}
	// What changed since the library's last scan (while the server was
	// down, or starting) is a change now, dated at the library's place in
	// the start-up spread. A library never scanned waits for an admin's
	// first scan or its schedule.
	if last, err := s.d.Libraries.LastScanTimes(ctx); err == nil {
		if ms, ok := last[lib.ID]; ok && changedSinceScan(snap.newest, ms) {
			delay := startupDelay(lib.ID, s.o.Quiet)
			log.Info("watch: library changed since its last scan", "scan_after", delay+s.o.Quiet)
			s.changedAt(lib.ID, s.clock.Now().Add(delay))
		}
	} else if ctx.Err() != nil {
		return
	}
	mode := "poll"
	if ino != nil {
		mode = "inotify"
		log.Info("watch: watching library", "mode", mode, "directories", ino.watched(), "complete", ino.complete())
	} else {
		log.Info("watch: watching library", "mode", mode, "interval", s.o.PollInterval)
	}

	for {
		interval := s.o.PollInterval
		if ino != nil {
			ino.retry()
			if ino.complete() {
				interval = s.o.NetInterval
			}
		}
		t := s.clock.NewTimer(interval)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C():
		}
		next, err := takeSnapshot(ctx, s.d.Roots, folders)
		if err != nil {
			return
		}
		if !next.equal(snap) {
			notify()
		}
		snap = next
	}
}

// mtimeSlack is how far before a scan's start a file time still counts as
// after it. The kernel stamps file times from a coarse clock that can lag
// the clock the scan's start was read from by a few milliseconds, so a
// change made just after a scan started can be dated at or before it; one
// extra scan is the cost of counting it, and every scan brake still holds.
const mtimeSlack int64 = 10 // ms

// changedSinceScan reports whether a listing's newest time (ms) may be a
// change the scan that started at scanStart (ms) did not see.
func changedSinceScan(newest, scanStart int64) bool {
	return newest > scanStart-mtimeSlack
}

// testBaselined, set by tests only, is called with a library's id once
// its watch has taken its first listing.
var testBaselined atomic.Pointer[func(lib string)]

// busy reports a scan refused because one of the library is already queued
// or running: in this process (the scan service) or another (the store).
func busy(err error) bool {
	return errors.Is(err, scan.ErrConflict) || errors.Is(err, library.ErrConflict)
}
