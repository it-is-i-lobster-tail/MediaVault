package audiotranscode

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sys/unix"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

// SchemaSQL creates the transcode tables. internal/downloads includes it in
// its migrations because the transcode package is not a core.Module.
const SchemaSQL = `
CREATE TABLE transcode_sources(digest TEXT PRIMARY KEY,info TEXT NOT NULL,probed_ns INTEGER NOT NULL);
CREATE TABLE transcode_jobs(key TEXT PRIMARY KEY,kind TEXT NOT NULL,media_id TEXT NOT NULL,account TEXT NOT NULL,profile TEXT NOT NULL,source_digest TEXT NOT NULL,priority INTEGER NOT NULL,created_ns INTEGER NOT NULL);
`

// Priority orders cache jobs. Live streams are not jobs: they have their own
// admission (Settings.LiveStreams) and run un-niced, so a download backlog
// can never delay playback.
type Priority int

const (
	PriorityDownload Priority = 1 // explicit downloads
	PriorityFill     Priority = 2 // background completion behind a live stream
)

// Settings are the effective configuration with defaults applied.
type Settings struct {
	CacheDir             string
	CacheMaxBytes        int64
	FFmpeg, FFprobe      string
	Codec                string
	Lossless             string
	Workers              int
	LiveStreams          int
	MaxQueuedPerAccount  int
	MaxRunningPerAccount int
	JobTimeoutFactor     float64
	UncachedOriginalOnly bool
}

// SettingsFrom applies defaults to the core configuration section.
func SettingsFrom(c *core.TranscodeConfig) Settings {
	s := Settings{CacheDir: c.CacheDir, CacheMaxBytes: c.CacheMaxBytes, FFmpeg: c.FFmpeg, FFprobe: c.FFprobe, Codec: c.Codec, Lossless: c.Lossless, Workers: c.Workers,
		LiveStreams: c.LiveStreams, MaxQueuedPerAccount: c.MaxQueuedPerAccount, MaxRunningPerAccount: c.MaxRunningPerAccount,
		JobTimeoutFactor: c.JobTimeoutFactor, UncachedOriginalOnly: c.UncachedOriginalOnly}
	if s.FFmpeg == "" {
		s.FFmpeg = "/usr/bin/ffmpeg"
	}
	if s.FFprobe == "" {
		s.FFprobe = "/usr/bin/ffprobe"
	}
	if s.Codec == "" {
		s.Codec = DefaultCodec
	}
	if s.Lossless == "" {
		s.Lossless = DefaultLossless
	}
	if s.Workers == 0 {
		s.Workers = max(1, runtime.NumCPU()/2)
	}
	if s.LiveStreams == 0 {
		s.LiveStreams = max(2, runtime.NumCPU())
	}
	if s.MaxQueuedPerAccount == 0 {
		s.MaxQueuedPerAccount = 256
	}
	if s.MaxRunningPerAccount == 0 {
		s.MaxRunningPerAccount = max(1, s.Workers/2)
	}
	if s.JobTimeoutFactor == 0 {
		s.JobTimeoutFactor = 0.2
	}
	return s
}

// Job is one cache fill, deduplicated by cache key.
type Job struct {
	ID       string
	Key      string
	Ref      core.MediaRef
	Account  string
	Media    core.MediaFile
	Src      SourceInfo
	Rep      Representation
	Priority Priority
	State    string // queued, running
	Enqueued time.Time
	Started  time.Time

	holds   int  // download waiters
	keep    bool // finish without waiters (stream fill or restart requeue)
	cancel  context.CancelFunc
	done    chan struct{}
	err     error
	removed bool
}

type failure struct {
	Err string
	At  time.Time
}

// FailureMemory is how long a deterministic failure (the encoder refused the
// source or its output failed verification) of a key is remembered: Ensure
// answers it from memory instead of running the same failing encode for
// every request. Transient failures (timeout, cache or disk full, cancelled)
// are retried at once.
var FailureMemory = 10 * time.Minute

var deterministicFailures = map[string]bool{"encode_failed": true, "output_verification_failed": true}

// Service is the shared transcoding service.
type Service struct {
	cacheLock  *os.File
	replicated bool
	app        *core.App
	S          Settings
	enc        *Encoder // configured lossy row, nil when unavailable
	lossless   *Encoder // configured lossless row
	run        Runner
	ver        string

	Cache *Cache

	// Serialize journal changes with admission. Never acquire journalMu while
	// holding mu. Workers can still run and serve status during disk I/O.
	journalMu sync.Mutex
	mu        sync.Mutex
	cond      *sync.Cond
	jobs      map[string]*Job
	queued    map[Priority]map[string][]*Job // priority -> account -> FIFO
	rr        map[Priority][]string          // account round-robin order
	running   int
	runBy     map[string]int
	failures  map[string]failure
	history   []JobView // finished jobs, oldest first
	closed    bool
	live      chan struct{}
	liveN     int

	probeMu  sync.Mutex
	probes   map[string]SourceInfo
	inflight map[string]chan struct{}

	listenMu  sync.Mutex
	listeners []func(key string)

	ctx    context.Context
	stop   context.CancelFunc
	wg     sync.WaitGroup
	EncErr string
	now    func() time.Time

	// test hooks
	beforeRun func(*Job)
}

// Reconciliation removes temporary files, so two replicas must never open
// the same cache. Keep the lock until all workers have exited.
func lockCache(dir string) (*os.File, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, ".cache.lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("transcode cache requires exclusive access: %w", err)
	}
	return f, nil
}

// New opens the cache, checks the tools and starts the workers. run nil
// selects FFmpeg from the settings. A failing tool check leaves the service
// in original-only mode (EncErr says why) rather than stopping the API.
func New(app *core.App, s Settings, run Runner) (*Service, error) {
	svc := &Service{app: app, replicated: app.C.Storage.ActiveActive, S: s, jobs: map[string]*Job{}, queued: map[Priority]map[string][]*Job{}, rr: map[Priority][]string{},
		runBy: map[string]int{}, failures: map[string]failure{}, probes: map[string]SourceInfo{}, inflight: map[string]chan struct{}{},
		live: make(chan struct{}, s.LiveStreams), now: time.Now}
	svc.cond = sync.NewCond(&svc.mu)
	svc.ctx, svc.stop = context.WithCancel(context.Background())
	var e error
	if svc.replicated {
		if svc.cacheLock, e = lockCache(s.CacheDir); e != nil {
			svc.stop()
			return nil, e
		}
	}
	if svc.Cache, e = OpenCache(s.CacheDir, s.CacheMaxBytes); e != nil {
		svc.Close()
		return nil, e
	}
	production := run == nil
	if run == nil {
		f, e := NewFFmpeg(svc.ctx, s.FFmpeg, s.FFprobe)
		if e != nil {
			svc.EncErr = e.Error()
			app.Log.Error("transcode_tools_unavailable", "error", e.Error())
		} else {
			run = f
		}
	}
	if run != nil {
		svc.run, svc.ver = run, run.Version()
		if enc, ok := LookupEncoder(s.Codec); ok {
			svc.enc = &enc
		} else {
			svc.EncErr = "unknown codec " + s.Codec
		}
		if l, ok := LookupLossless(s.Lossless); ok {
			svc.lossless = &l
		} else {
			svc.EncErr = "unknown lossless row " + s.Lossless
		}
		if production && svc.EncErr == "" {
			if e := selfTest(svc.ctx, run, svc.enc, svc.lossless); e != nil {
				svc.EncErr, svc.enc, svc.lossless = e.Error(), nil, nil
				app.Log.Error("transcode_self_test_failed", "error", e.Error())
			}
		}
	}
	for range s.Workers {
		svc.wg.Go(svc.worker)
	}
	return svc, nil
}

// NewDisabled is the service without a transcode configuration: only the
// stored files ("original", and "flac" for FLAC sources) are offered, nothing
// is probed or cached.
func NewDisabled(app *core.App) *Service {
	svc := &Service{app: app, replicated: app.C.Storage.ActiveActive, jobs: map[string]*Job{}, queued: map[Priority]map[string][]*Job{}, rr: map[Priority][]string{}, runBy: map[string]int{},
		failures: map[string]failure{}, probes: map[string]SourceInfo{}, inflight: map[string]chan struct{}{}, live: make(chan struct{}), now: time.Now,
		Cache: &Cache{policies: Defaults(), entries: map[string]*Entry{}, now: time.Now}, EncErr: "transcode not configured"}
	svc.cond = sync.NewCond(&svc.mu)
	svc.ctx, svc.stop = context.WithCancel(context.Background())
	return svc
}

// Close stops the workers and kills running encodes; their rows stay in
// transcode_jobs and are requeued by the next Recover.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	for _, j := range s.jobs {
		if j.cancel != nil {
			j.cancel()
		}
	}
	s.cond.Broadcast()
	s.mu.Unlock()
	s.stop()
	s.wg.Wait()
	if s.cacheLock != nil {
		s.cacheLock.Close()
	}
}

// Replicated reports whether the durable catalog is shared with other
// servers which have their own cache and scheduler.
func (s *Service) Replicated() bool { return s.replicated }

// Enabled reports whether transcoded (non-passthrough) profiles can be made.
func (s *Service) Enabled() bool { return s != nil && s.run != nil }

// Encoder returns the configured lossy encoder row.
func (s *Service) Encoder() *Encoder { return s.enc }

// OnChange registers a callback run (without locks held) after a job
// finishes or fails, with the cache key.
func (s *Service) OnChange(f func(key string)) {
	s.listenMu.Lock()
	s.listeners = append(s.listeners, f)
	s.listenMu.Unlock()
}

func (s *Service) notify(key string) {
	s.listenMu.Lock()
	l := append([]func(string){}, s.listeners...)
	s.listenMu.Unlock()
	for _, f := range l {
		f(key)
	}
}

func (s *Service) counter(name string) { s.app.Metrics.Counter("transcode_" + name).Add(1) }

// Analyze returns the planning facts of a resolved source: from memory, the
// transcode_sources table, or a confined ffprobe of the verified file.
func (s *Service) Analyze(ctx context.Context, m core.MediaFile) (SourceInfo, error) {
	if !core.HashPattern.MatchString(m.Digest) {
		return SourceInfo{}, errors.New("invalid media digest")
	}
	for {
		s.probeMu.Lock()
		if info, ok := s.probes[m.Digest]; ok {
			s.probeMu.Unlock()
			return info, nil
		}
		wait, busy := s.inflight[m.Digest]
		if !busy {
			wait = make(chan struct{})
			s.inflight[m.Digest] = wait
			s.probeMu.Unlock()
			break
		}
		s.probeMu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return SourceInfo{}, ctx.Err()
		}
	}
	defer func() {
		s.probeMu.Lock()
		close(s.inflight[m.Digest])
		delete(s.inflight, m.Digest)
		s.probeMu.Unlock()
	}()
	var raw string
	if e := s.app.Read().QueryRowContext(ctx, "SELECT info FROM transcode_sources WHERE digest=?", m.Digest).Scan(&raw); e == nil {
		var info SourceInfo
		if json.Unmarshal([]byte(raw), &info) == nil && info.Digest == m.Digest && info.Size == m.Size {
			s.remember(info)
			return info, nil
		}
	}
	if s.run == nil {
		return SourceInfo{}, errors.New("transcoding unavailable")
	}
	f, verify, e := s.app.OpenMediaDeferred(ctx, m)
	if e != nil {
		return SourceInfo{}, core.Problem{Status: 409, Code: "media_revision_changed"}
	}
	defer f.Close()
	info, e := s.run.Probe(ctx, f)
	if e != nil {
		// Unsupported or unreadable: offer the original only. Not
		// remembered, so a transient probe failure is retried.
		return SourceInfo{}, fmt.Errorf("%w: %v", ErrUnsupported, e)
	}
	if e = verify(ctx); e != nil {
		return SourceInfo{}, core.Problem{Status: 409, Code: "media_revision_changed"}
	}
	info.Digest, info.Size = m.Digest, m.Size
	b, _ := json.Marshal(info)
	_ = s.app.Write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "INSERT INTO transcode_sources VALUES(?,?,?) ON CONFLICT(digest) DO UPDATE SET info=excluded.info,probed_ns=excluded.probed_ns", m.Digest, string(b), s.now().UnixNano())
		return e
	})
	s.remember(info)
	return info, nil
}

func (s *Service) remember(info SourceInfo) {
	s.probeMu.Lock()
	if len(s.probes) >= 8192 {
		clear(s.probes)
	}
	s.probes[info.Digest] = info
	s.probeMu.Unlock()
}

// PlanFor returns the representations of a resolved item. Without working
// tools only passthrough entries are offered and no probe runs.
func (s *Service) PlanFor(ctx context.Context, ref core.MediaRef, m core.MediaFile) (SourceInfo, []Representation, error) {
	c, ok := ClassOf(ref.Kind)
	if !ok {
		return SourceInfo{}, nil, core.ErrNotFound
	}
	policy := s.Cache.Policies().For(ref.Kind)
	if !s.Enabled() || s.enc == nil || policy.Mode == "original" || policy.SourceMiB > 0 && m.Size > policy.SourceMiB<<20 {
		info := SourceInfo{Digest: m.Digest, Size: m.Size, Codec: m.Codec, Container: containerFromCodec(m.Codec), DurationMS: m.DurationMS}
		if m.DurationMS > 0 {
			info.BitRate = m.Size * 8000 / m.DurationMS
		}
		return info, Plan(info, c, nil, nil)[:1], nil
	}
	info, e := s.Analyze(ctx, m)
	if errors.Is(e, ErrUnsupported) {
		info = SourceInfo{Digest: m.Digest, Size: m.Size, Codec: m.Codec, Container: containerFromCodec(m.Codec), DurationMS: m.DurationMS}
		return info, Plan(info, c, nil, nil)[:1], nil
	}
	if e != nil {
		return SourceInfo{}, nil, e
	}
	return info, policy.plan(info, c, s.enc, s.lossless, s.Cache.Limit()), nil
}

func containerFromCodec(codec string) string {
	if codec == "flac" {
		return "flac"
	}
	if codec == "mp3" {
		return "mp3"
	}
	return "mov"
}

// Key is the cache key of a planned representation.
func (s *Service) Key(src SourceInfo, rep Representation) string {
	return KeyFor(src.Digest, rep, s.ver)
}

// JobState reports a key's state: ready (cached), running, queued, failed
// (recently, with the error) or "" (unknown).
func (s *Service) JobState(key string) (string, string) {
	if _, ok := s.Cache.Peek(key); ok {
		return "ready", ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if j, ok := s.jobs[key]; ok {
		return j.State, ""
	}
	if f, ok := s.failures[key]; ok {
		return "failed", f.Err
	}
	return "", ""
}

// rememberedFailure reports a deterministic failure of key within
// FailureMemory.
func (s *Service) rememberedFailure(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, running := s.jobs[key]; running {
		return "", false
	}
	f, ok := s.failures[key]
	if !ok || !deterministicFailures[f.Err] || s.now().Sub(f.At) >= FailureMemory {
		return "", false
	}
	return f.Err, true
}

// ErrQueueFull is returned when an account has too many queued jobs.
var ErrQueueFull = core.Problem{Status: 429, Code: "transcode_queue_full"}

// Ensure makes sure a cache entry for rep exists or is being produced. A
// hold (downloads) keeps the job alive until release; a job without holds
// that is not keep (stream fills and requeued jobs are keep) is cancelled
// when the last hold is released. release is a no-op when already cached.
func (s *Service) Ensure(ctx context.Context, ref core.MediaRef, account string, m core.MediaFile, src SourceInfo, rep Representation, prio Priority, hold bool) (string, func(), error) {
	if rep.Passthrough {
		return "", func() {}, nil
	}
	if !s.Enabled() {
		return "", nil, ErrProfileUnavailable
	}
	key := s.Key(src, rep)
	if _, ok := s.Cache.Peek(key); ok {
		return key, func() {}, nil
	}
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	if _, ok := s.Cache.Peek(key); ok {
		return key, func() {}, nil
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", nil, core.Problem{Status: 503, Code: "transcode_stopping"}
	}
	j, exists := s.jobs[key]
	if f, ok := s.failures[key]; !exists && ok && deterministicFailures[f.Err] && s.now().Sub(f.At) < FailureMemory {
		s.mu.Unlock()
		s.counter("failures_remembered")
		return "", nil, core.Problem{Status: 409, Code: f.Err} // same as rememberedFailure
	}
	if !exists {
		n := 0
		for _, q := range s.queued {
			n += len(q[account])
		}
		if prio == PriorityDownload && n >= s.S.MaxQueuedPerAccount {
			s.mu.Unlock()
			return "", nil, ErrQueueFull
		}
		j = &Job{ID: core.NewID(), Key: key, Ref: ref, Account: account, Media: m, Src: src, Rep: rep, Priority: prio, State: "queued", Enqueued: s.now(), done: make(chan struct{})}
	}
	promote := exists && prio > j.Priority && j.State == "queued"
	if !exists || promote {
		// Only immutable identity fields are read without mu. Persist the
		// requested priority explicitly, never the mutable job field.
		s.mu.Unlock()
		err := s.persist(ctx, j, prio)
		s.mu.Lock()
		if err != nil {
			s.mu.Unlock()
			return "", nil, err
		}
		if s.closed {
			s.mu.Unlock()
			return "", nil, core.Problem{Status: 503, Code: "transcode_stopping"}
		}
	}
	if !exists {
		s.jobs[key] = j
		delete(s.failures, key)
		s.enqueueLocked(j)
	} else if promote && !j.removed && j.State == "queued" {
		s.dequeueLocked(j)
		j.Priority = prio
		s.enqueueLocked(j)
	} else if j.removed {
		// The worker finished while the promotion was being recorded.
		s.mu.Unlock()
		if _, ok := s.Cache.Peek(key); ok {
			return key, func() {}, nil
		}
		return "", nil, core.Problem{Status: 503, Code: "transcode_retry"}
	}
	if hold {
		j.holds++
	} else {
		j.keep = true
	}
	s.cond.Broadcast()
	s.mu.Unlock()
	if !exists {
		s.counter("jobs_queued")
	}
	var once sync.Once
	release := func() {
		if !hold {
			return
		}
		once.Do(func() { s.release(j) })
	}
	return key, release, nil
}

// The single-instance recovery journal is keyed only by content. A replica
// must neither overwrite nor retire another replica's work. In active/active
// the durable queue is download_files. Stream fills are local and disposable.
func (s *Service) persist(ctx context.Context, j *Job, priority Priority) error {
	if s.replicated {
		return nil
	}
	return s.app.Write(ctx, func(tx *sql.Tx) error {
		_, e := tx.ExecContext(ctx, "INSERT INTO transcode_jobs VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(key) DO UPDATE SET priority=excluded.priority,kind=excluded.kind,media_id=excluded.media_id,account=excluded.account,profile=excluded.profile,source_digest=excluded.source_digest,created_ns=excluded.created_ns",
			j.Key, j.Ref.Kind, j.Ref.ID, j.Account, j.Rep.Profile, j.Src.Digest, int(priority), j.Enqueued.UnixNano())
		return e
	})
}

func (s *Service) unpersist(key string) {
	if s.replicated {
		return
	}
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	s.mu.Lock()
	_, replaced := s.jobs[key]
	s.mu.Unlock()
	if replaced {
		return
	}
	if err := s.app.Write(context.Background(), func(tx *sql.Tx) error {
		_, e := tx.Exec("DELETE FROM transcode_jobs WHERE key=?", key)
		return e
	}); err != nil {
		s.app.Log.Warn("transcode_journal_delete_failed")
	}
}

func (s *Service) release(j *Job) {
	s.mu.Lock()
	j.holds--
	cancel := j.holds <= 0 && !j.keep && !j.removed
	if cancel {
		queued := j.State == "queued"
		s.removeLocked(j)
		if j.cancel != nil {
			j.cancel()
		}
		if queued {
			close(j.done)
		}
	}
	s.mu.Unlock()
	if cancel {
		s.record(j, "cancelled", "", 0)
		s.counter("jobs_cancelled")
		s.unpersist(j.Key)
		s.notify(j.Key)
	}
}

func (s *Service) enqueueLocked(j *Job) {
	q := s.queued[j.Priority]
	if q == nil {
		q = map[string][]*Job{}
		s.queued[j.Priority] = q
	}
	if len(q[j.Account]) == 0 {
		s.rr[j.Priority] = append(s.rr[j.Priority], j.Account)
	}
	q[j.Account] = append(q[j.Account], j)
}

func (s *Service) dequeueLocked(j *Job) {
	q := s.queued[j.Priority][j.Account]
	for i, x := range q {
		if x == j {
			q = append(q[:i:i], q[i+1:]...)
			break
		}
	}
	if len(q) == 0 {
		delete(s.queued[j.Priority], j.Account)
		order := s.rr[j.Priority]
		for i, a := range order {
			if a == j.Account {
				s.rr[j.Priority] = append(order[:i:i], order[i+1:]...)
				break
			}
		}
	} else {
		s.queued[j.Priority][j.Account] = q
	}
}

func (s *Service) removeLocked(j *Job) {
	if j.removed {
		return
	}
	j.removed = true
	if j.State == "queued" {
		s.dequeueLocked(j)
	}
	delete(s.jobs, j.Key)
}

// nextLocked picks the next job: highest priority first; within a priority,
// accounts in round-robin order, skipping accounts already at
// MaxRunningPerAccount while another account has work (work conserving).
func (s *Service) nextLocked() *Job {
	for _, prio := range []Priority{PriorityFill, PriorityDownload} {
		order := s.rr[prio]
		if len(order) == 0 {
			continue
		}
		pick := -1
		for i, a := range order {
			if s.runBy[a] < s.S.MaxRunningPerAccount {
				pick = i
				break
			}
		}
		if pick < 0 {
			pick = 0
		}
		account := order[pick]
		j := s.queued[prio][account][0]
		s.dequeueLocked(j)
		// rotate: the account moves to the back if it still has work
		if len(s.queued[prio][account]) > 0 {
			order = s.rr[prio]
			for i, a := range order {
				if a == account {
					s.rr[prio] = append(append(order[:i:i], order[i+1:]...), account)
					break
				}
			}
		}
		return j
	}
	return nil
}

func (s *Service) worker() {
	for {
		s.mu.Lock()
		var j *Job
		for !s.closed {
			if j = s.nextLocked(); j != nil {
				break
			}
			s.cond.Wait()
		}
		if s.closed {
			s.mu.Unlock()
			return
		}
		ctx, cancel := context.WithCancel(s.ctx)
		j.State, j.Started, j.cancel = "running", s.now(), cancel
		s.running++
		s.runBy[j.Account]++
		s.mu.Unlock()
		s.notify(j.Key)
		if s.beforeRun != nil {
			s.beforeRun(j)
		}
		e := s.execute(ctx, j)
		cancel()
		s.mu.Lock()
		s.running--
		s.runBy[j.Account]--
		if s.runBy[j.Account] == 0 {
			delete(s.runBy, j.Account)
		}
		closing := s.closed
		wasRemoved := j.removed
		s.removeLocked(j)
		j.err = e
		if e != nil && !wasRemoved && !closing {
			s.failures[j.Key] = failure{Err: errCode(e), At: s.now()}
			if len(s.failures) > 1024 {
				for k, f := range s.failures {
					if s.now().Sub(f.At) > time.Hour {
						delete(s.failures, k)
					}
				}
			}
		}
		close(j.done)
		s.mu.Unlock()
		switch {
		case closing && e != nil:
			// keep the row: requeued after restart
		case e == nil:
			var size int64
			if ent, ok := s.Cache.Peek(j.Key); ok {
				size = ent.Size
			}
			s.record(j, "done", "", size)
			s.counter("jobs_completed")
			s.unpersist(j.Key)
		case wasRemoved:
			s.unpersist(j.Key)
		default:
			s.record(j, "failed", errCode(e), 0)
			s.counter("jobs_failed")
			s.app.Log.Warn("transcode_failed", "profile", j.Rep.Profile, "kind", j.Ref.Kind, "error", errCode(e))
			s.unpersist(j.Key)
		}
		if !closing {
			s.notify(j.Key)
		}
	}
}

// JobFailureCodes is the closed set of transcode job failure codes
// (TranscodeJob.failure_code in api/neptone.yaml).
var JobFailureCodes = []string{"encode_failed", "output_verification_failed", "timeout", "cancelled", "cache_full", "disk_full", "media_revision_changed"}

func errCode(e error) string {
	var p core.Problem
	switch {
	case errors.As(e, &p):
		if slices.Contains(JobFailureCodes, p.Code) {
			return p.Code
		}
		return "encode_failed"
	case errors.Is(e, ErrNoSpace):
		return "disk_full"
	case errors.Is(e, ErrCacheFull):
		return "cache_full"
	case errors.Is(e, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(e, context.Canceled):
		return "cancelled"
	case errors.Is(e, errVerify) || errors.Is(e, ErrLiveShort):
		return "output_verification_failed"
	}
	return "encode_failed"
}

var errVerify = errors.New("output verification failed")

// jobTimeout is proportional to the source duration.
func (s *Service) jobTimeout(ms int64) time.Duration {
	return time.Minute + time.Duration(float64(ms)*s.S.JobTimeoutFactor)*time.Millisecond
}

// execute produces and publishes one entry, retrying once after evicting
// when the filesystem is full.
func (s *Service) execute(ctx context.Context, j *Job) error {
	ctx, cancel := context.WithTimeout(ctx, s.jobTimeout(j.Src.DurationMS))
	defer cancel()
	e := s.produce(ctx, j)
	if errors.Is(e, ErrNoSpace) {
		s.counter("disk_full")
		s.Cache.Free(2*j.Rep.EstimatedBytes + 16<<20)
		e = s.produce(ctx, j)
	}
	return e
}

func (s *Service) produce(ctx context.Context, j *Job) error {
	if e := s.Cache.reserve(j.Ref.Kind, j.Rep.EstimatedBytes); e != nil {
		return e
	}
	f, verify, e := s.app.OpenMediaDeferred(ctx, j.Media)
	if e != nil {
		return core.Problem{Status: 409, Code: "media_revision_changed"}
	}
	defer f.Close()
	if e = verify(ctx); e != nil {
		return core.Problem{Status: 409, Code: "media_revision_changed"}
	}
	tmp := s.Cache.TempPath(j.Rep.Encoder.Ext)
	defer os.Remove(tmp)
	req := EncodeRequest{Src: f, Info: j.Src, Rep: j.Rep, Out: tmp, Timeout: s.jobTimeout(j.Src.DurationMS), Background: true,
		MaxBytes: 4*j.Rep.EstimatedBytes + 64<<20}
	if fileMiB := s.Cache.Policies().For(j.Ref.Kind).FileMiB; fileMiB > 0 {
		req.MaxBytes = min(req.MaxBytes, fileMiB<<20)
	}
	if e = s.run.Encode(ctx, req); e != nil {
		if errors.Is(e, ErrNoSpace) || (core.FreeBytes(s.S.CacheDir) < 1<<20 && ctx.Err() == nil) {
			return ErrNoSpace
		}
		return e
	}
	out, e := s.run.Check(ctx, tmp)
	if e != nil {
		return errors.Join(errVerify, e)
	}
	if e = verifyOutput(out, j.Src, j.Rep); e != nil {
		return errors.Join(errVerify, e)
	}

	_, e = s.Cache.Publish(tmp, Entry{Kind: j.Ref.Kind, Key: j.Key, Ext: j.Rep.Encoder.Ext, MIME: j.Rep.MIME, Profile: j.Rep.Profile, SourceDigest: j.Src.Digest, Encoder: j.Rep.Encoder.ID})
	if errors.Is(e, ErrNoSpace) {
		return ErrNoSpace
	}
	return e
}

// DurationTolerance is the accepted output/source duration difference.
func DurationTolerance(ms int64) int64 { return max(100, ms/1000) }

func verifyOutput(o OutputInfo, src SourceInfo, rep Representation) error {
	if o.Codec != rep.Encoder.Codec || o.Container != rep.Encoder.probe {
		return errors.New("wrong codec or container")
	}
	if rep.Encoder.Faststart && !o.MoovFirst {
		return errors.New("mp4 output is not faststart")
	}
	if rep.spec.Channels > 0 && o.Channels != rep.spec.Channels {
		return errors.New("wrong channel count")
	}
	d := o.DurationMS - src.DurationMS
	if d < 0 {
		d = -d
	}
	if d > DurationTolerance(src.DurationMS) {
		return errors.New("duration mismatch")
	}
	if rep.Encoder.Chapters && src.Chapters > 0 && len(o.Chapters) != src.Chapters {
		return errors.New("chapters lost")
	}
	return nil
}

// Recover requeues jobs left in transcode_jobs by a previous process
// (partial outputs were already discarded when the cache opened). Each job is
// re-resolved for its account, so a removed grant or a changed source drops it.
func (s *Service) Recover(ctx context.Context) {
	if s.replicated {
		return
	}
	rows, e := s.app.Read().QueryContext(ctx, "SELECT key,kind,media_id,account,profile,priority FROM transcode_jobs ORDER BY created_ns")
	if e != nil {
		return
	}
	type row struct {
		key, kind, id, account, profile string
		prio                            int
	}
	var all []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.key, &r.kind, &r.id, &r.account, &r.profile, &r.prio) == nil {
			all = append(all, r)
		}
	}
	rows.Close()
	for _, r := range all {
		ok := false
		ref := core.MediaRef{Kind: r.kind, ID: r.id}
		if m, e := s.app.ResolveMedia(ctx, core.Principal{AccountID: r.account}, ref); e == nil {
			if src, plan, e := s.PlanFor(ctx, ref, m); e == nil {
				if rep, found := Find(plan, r.profile); found && s.Key(src, rep) == r.key {
					_, _, e = s.Ensure(ctx, ref, r.account, m, src, rep, Priority(r.prio), false)
					ok = e == nil
				}
			}
		}
		if ok {
			s.counter("jobs_requeued")
		} else {
			s.unpersist(r.key)
		}
	}
}

// Wait blocks until key's job finishes (or ctx ends) and reports its state.
func (s *Service) Wait(ctx context.Context, key string) (string, string) {
	s.mu.Lock()
	j, ok := s.jobs[key]
	s.mu.Unlock()
	if ok {
		select {
		case <-j.done:
		case <-ctx.Done():
		}
	}
	return s.JobState(key)
}

// JobView is one job in the operator view (the contract's TranscodeJob).
type JobView struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	ItemID        string     `json:"item_id"`
	SourceVersion string     `json:"source_version"`
	Profile       string     `json:"profile"`
	Reason        string     `json:"reason"`
	State         string     `json:"state"`
	RequestedAt   time.Time  `json:"requested_at"`
	StartedAt     *time.Time `json:"started_at"`
	FinishedAt    *time.Time `json:"finished_at"`
	OutputBytes   *int64     `json:"output_bytes"`
	FailureCode   *string    `json:"failure_code"`
	Account       string     `json:"-"`
}

// FileKind maps a media kind to the contract's file kind.
func FileKind(kind string) string {
	switch kind {
	case core.KindMusic:
		return "music_track"
	case core.KindPodcast:
		return "episode"
	}
	return "book_track"
}

const historyLen = 500

func (s *Service) view(j *Job, state string) JobView {
	reason := "download"
	if j.Priority == PriorityFill {
		reason = "stream"
	}
	v := JobView{ID: j.ID, Kind: FileKind(j.Ref.Kind), ItemID: j.Ref.ID, SourceVersion: j.Src.Digest, Profile: j.Rep.Profile, Reason: reason, State: state,
		RequestedAt: j.Enqueued.UTC(), Account: j.Account}
	if !j.Started.IsZero() {
		t := j.Started.UTC()
		v.StartedAt = &t
	}
	return v
}

// record adds a finished job to the bounded history.
func (s *Service) record(j *Job, state, code string, size int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.view(j, state)
	t := s.now().UTC()
	v.FinishedAt = &t
	if state == "done" {
		v.OutputBytes = &size
	}
	if code != "" {
		v.FailureCode = &code
	}
	s.history = append(s.history, v)
	if len(s.history) > historyLen {
		s.history = s.history[len(s.history)-historyLen:]
	}
}

// AdminTranscodes is GET /v1/admin/transcodes.
type AdminTranscodes struct {
	Workers int            `json:"workers"`
	Running int            `json:"running"`
	Queued  int            `json:"queued"`
	Cache   AdminCache     `json:"cache"`
	Jobs    []JobView      `json:"jobs"`
	Next    string         `json:"next_cursor"`
	Encoder map[string]any `json:"encoder"`
	Live    map[string]int `json:"live_streams"`
	// UncachedOriginalOnly reports transcode.uncached_original_only.
	UncachedOriginalOnly bool `json:"uncached_original_only"`
}

// AdminCache is the contract's TranscodeCache plus diagnostics.
type AdminCache struct {
	Used       int64 `json:"used_bytes"`
	Limit      int64 `json:"limit_bytes"`
	Entries    int64 `json:"entries"`
	Pinned     int64 `json:"pinned_bytes"`
	Free       int64 `json:"free_bytes"`
	Evictions  int64 `json:"evictions"`
	Reconciled int64 `json:"reconciled"`
}

// AdminView lists active jobs (running first, then queued oldest first) and
// then finished ones newest first, filtered by state, paged by offset.
func (s *Service) AdminView(state string, offset, limit int) AdminTranscodes {
	s.mu.Lock()
	var active []JobView
	queued := 0
	for _, j := range s.jobs {
		if j.State == "queued" {
			queued++
		}
		active = append(active, s.view(j, j.State))
	}
	hist := slices.Clone(s.history)
	running, live := s.running, s.liveN
	s.mu.Unlock()
	sort.Slice(active, func(a, b int) bool {
		if active[a].State != active[b].State {
			return active[a].State == "running"
		}
		return active[a].RequestedAt.Before(active[b].RequestedAt)
	})
	slices.Reverse(hist)
	all := []JobView{}
	for _, v := range append(active, hist...) {
		if state == "" || v.State == state {
			all = append(all, v)
		}
	}
	out := AdminTranscodes{Workers: s.S.Workers, Running: running, Queued: queued, Jobs: []JobView{},
		Encoder:              map[string]any{"codec": s.S.Codec, "lossless": s.S.Lossless, "version": s.ver, "available": s.enc != nil && s.run != nil, "error": s.EncErr},
		Live:                 map[string]int{"active": live, "limit": s.S.LiveStreams},
		UncachedOriginalOnly: s.S.UncachedOriginalOnly}
	if offset < len(all) {
		end := min(len(all), offset+limit)
		out.Jobs = all[offset:end]
		if end < len(all) {
			out.Next = strconv.Itoa(end)
		}
	}
	st := s.Cache.Stats()
	out.Cache = AdminCache{Used: st.Bytes, Limit: st.Cap, Entries: int64(st.Entries), Pinned: st.PinnedBytes, Free: int64(st.FreeBytes), Evictions: int64(st.Evictions), Reconciled: int64(st.Reconciled)}
	return out
}

// System describes the service for GET /v1/admin/system.
func (s *Service) System() core.SystemTranscode {
	st := s.Cache.Stats()
	return core.SystemTranscode{Enabled: s.app != nil && s.app.C.Transcode != nil, Available: s.enc != nil && s.run != nil, FFmpegVersion: s.ver,
		Codec: s.S.Codec, Lossless: s.S.Lossless, Workers: s.S.Workers, LiveStreams: s.S.LiveStreams, UncachedOriginalOnly: s.S.UncachedOriginalOnly,
		CacheUsedBytes: st.Bytes, CacheLimitBytes: st.Cap, CacheEntries: int64(st.Entries), CacheFreeBytes: int64(st.FreeBytes)}
}
