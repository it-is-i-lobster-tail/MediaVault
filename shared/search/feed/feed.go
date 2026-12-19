package feed

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
)

// ErrPreparing is what Check returns until the first build of the index
// has finished. A product maps it to 503 "preparing" with Retry-After.
var ErrPreparing = errors.New("search: index is being built")

// Key names one document of an index.
type Key struct{ Kind, ID string }

// Source is what a product gives the feeder for its index.
type Source struct {
	// All streams every document of the index, for a build. It is read
	// outside any transaction while changes go on; the feeder applies
	// the changes committed meanwhile afterwards, so it need not be a
	// snapshot. It must not touch the index.
	All func(ctx context.Context) iter.Seq2[search.Document, error]
	// Load returns the current documents for keys (at most
	// Options.LoadBatch of them, each once), read through tx only: the
	// feeder's read transaction (db.ReadTx), which every call for one
	// Feeder.Load shares so that they read one state of the database. A
	// key with no document in the result is deleted from the index.
	Load func(ctx context.Context, tx *sql.Tx, keys []Key) ([]search.Document, error)
}

// Options tune a feeder; the zero value is the production setting.
type Options struct {
	Poll       time.Duration    // database poll for other processes' changes; 5 s
	PruneEvery time.Duration    // gap between prune passes; 1 min
	PruneAge   time.Duration    // rows older than this are pruned; 24 h
	PruneBatch int              // most rows deleted per prune pass; 1000
	LoadBatch  int              // most keys per Source.Load call; 256
	ReadBatch  int              // most change rows read per query; 1000
	GapWait    time.Duration    // how long a missing seq is waited for; 1 min
	RetryMax   time.Duration    // longest backoff after a failure; 1 min
	Now        func() time.Time // clock for prune ages and gaps; time.Now
	Logger     *slog.Logger     // nil: logging.Discard()
}

func (o *Options) fill() {
	def := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	def(&o.Poll, 5*time.Second)
	def(&o.PruneEvery, time.Minute)
	def(&o.PruneAge, 24*time.Hour)
	def(&o.GapWait, time.Minute)
	def(&o.RetryMax, time.Minute)
	if o.PruneBatch <= 0 {
		o.PruneBatch = 1000
	}
	if o.LoadBatch <= 0 {
		o.LoadBatch = 256
	}
	if o.ReadBatch <= 0 {
		o.ReadBatch = 1000
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = logging.Discard()
	}
}

// maxGaps bounds the missing seqs a feeder waits for at once.
const maxGaps = 4096

// gapChunk is the most seqs asked for in one query.
const gapChunk = 500

// Status describes a feeder and its index.
type Status struct {
	Index         string
	State         string // "building" or "ready"
	Ready         bool   // the first build has finished
	Documents     int
	Bytes         int64
	AppliedSeq    int64 // every change up to here is applied (save Gaps)
	NewestSeq     int64 // the newest seq in the table at the last pass
	Lag           int64 // NewestSeq - AppliedSeq, in seq numbers of all indexes
	Gaps          int   // missing seqs below AppliedSeq still waited for
	BuiltAt       time.Time
	BuildDuration time.Duration
	LastError     string
	LastErrorAt   time.Time
}

// Feeder keeps one index equal to the database.
type Feeder struct {
	ix  *search.Index
	d   *sql.DB
	src Source
	opt Options
	log *slog.Logger

	cancel    context.CancelFunc
	wg        sync.WaitGroup
	done      chan struct{}
	readyCh   chan struct{}
	readyOnce sync.Once
	wake      <-chan struct{}
	stopWatch func()
	rebuildCh chan struct{}
	catchUpCh chan chan error

	// Loop goroutine only.
	pos       int64
	posExists bool // a row with seq pos was seen, so its disappearance means a prune passed it
	gaps      map[int64]time.Time
	lastRead  time.Time
	lastPrune time.Time

	mu     sync.Mutex // guards st
	st     Status
	closed bool
}

// Start begins building ix from src in the background and then keeps it
// current from search_changes on d. Searches can run meanwhile; Check
// says whether the first build has finished. Close stops it.
func Start(ix *search.Index, d *sql.DB, src Source, opt Options) (*Feeder, error) {
	if ix == nil || d == nil || src.All == nil || src.Load == nil {
		return nil, errors.New("search/feed: index, database and both source functions are required")
	}
	opt.fill()
	ctx, cancel := context.WithCancel(context.Background())
	f := &Feeder{
		ix: ix, d: d, src: src, opt: opt,
		log:       opt.Logger.With("index", ix.Name()),
		cancel:    cancel,
		done:      make(chan struct{}),
		readyCh:   make(chan struct{}),
		rebuildCh: make(chan struct{}, 1),
		catchUpCh: make(chan chan error),
		gaps:      map[int64]time.Time{},
	}
	f.st = Status{Index: ix.Name(), State: "building"}
	f.wake, f.stopWatch = db.WatchSearchChanges(d)
	f.wg.Add(1)
	go f.run(ctx)
	return f, nil
}

// Ready reports whether the first build has finished.
func (f *Feeder) Ready() bool {
	select {
	case <-f.readyCh:
		return true
	default:
		return false
	}
}

// Check is nil once the index can answer searches, else ErrPreparing.
func (f *Feeder) Check() error {
	if f.Ready() {
		return nil
	}
	return ErrPreparing
}

// WaitReady waits for the first build to finish.
func (f *Feeder) WaitReady(ctx context.Context) error {
	select {
	case <-f.readyCh:
		return nil
	case <-f.done:
		return errors.New("search/feed: closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CatchUp waits for the first build, then has the feeder read and apply
// every change committed before the call, and returns that pass's error.
// A lower seq still uncommitted (Postgres) is applied when it commits.
func (f *Feeder) CatchUp(ctx context.Context) error {
	if err := f.WaitReady(ctx); err != nil {
		return err
	}
	reply := make(chan error, 1)
	select {
	case f.catchUpCh <- reply:
	case <-f.done:
		return errors.New("search/feed: closed")
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case err := <-reply:
		return err
	case <-f.done:
		return errors.New("search/feed: closed")
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Rebuild asks for a new build from Source.All. It returns at once; the
// old content answers searches until the new one is swapped in.
func (f *Feeder) Rebuild() {
	select {
	case f.rebuildCh <- struct{}{}:
	default:
	}
}

// Keys lists up to limit keys of the index's documents after `after`
// (search.Index.Keys), for a copy of the index made page by page.
func (f *Feeder) Keys(after Key, limit int, keep func(scope string) bool) []Key {
	keys := f.ix.Keys(search.Key(after), limit, keep)
	out := make([]Key, len(keys))
	for i, k := range keys {
		out[i] = Key(k)
	}
	return out
}

// Load reads the current documents of keys from the source, in
// LoadBatch calls inside one read transaction, so the documents are one
// state of the database however many calls it takes; a key with none is
// gone. The documents may be newer than the index, which a copy following
// the changes after the index's position applies again without harm.
func (f *Feeder) Load(ctx context.Context, keys []Key) ([]search.Document, error) {
	var out []search.Document
	err := db.ReadTx(ctx, f.d, func(tx *sql.Tx) error {
		for c := range slices.Chunk(keys, f.opt.LoadBatch) {
			docs, err := f.src.Load(ctx, tx, c)
			if err != nil {
				return fmt.Errorf("search/feed: load %d documents of %s: %w", len(c), f.ix.Name(), err)
			}
			out = append(out, docs...)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

// Status returns the feeder's state.
func (f *Feeder) Status() Status {
	f.mu.Lock()
	st := f.st
	f.mu.Unlock()
	is := f.ix.Stats()
	st.Documents, st.Bytes = is.Documents, is.Bytes
	st.Lag = max(st.NewestSeq-st.AppliedSeq, 0)
	return st
}

// Close stops the feeder's goroutine and waits for it. It leaves the
// index open: that is the product's to close.
func (f *Feeder) Close() error {
	f.mu.Lock()
	if f.closed {
		f.mu.Unlock()
		return nil
	}
	f.closed = true
	f.mu.Unlock()
	f.cancel()
	f.wg.Wait()
	f.stopWatch()
	unregister(f)
	return nil
}

// errRebuild ends a follow pass that found rows it had not read pruned.
var errRebuild = errors.New("search/feed: changes were pruned before they were read")

func (f *Feeder) run(ctx context.Context) {
	defer f.wg.Done()
	defer close(f.done)
	needBuild := true
	var retry time.Duration
	var pending []chan error
	poll := time.NewTimer(0)
	defer poll.Stop()
	for {
		batch := pending
		pending = nil
		var err error
		if needBuild {
			err = f.build(ctx)
			if err == nil {
				needBuild = false
			}
		}
		if err == nil {
			err = f.follow(ctx)
			if errors.Is(err, errRebuild) {
				f.log.Warn("search changes pruned before this index read them: rebuilding")
				needBuild = true
				err = f.build(ctx)
				if err == nil {
					needBuild = false
					err = f.follow(ctx)
				}
			}
		}
		if err == nil {
			err = f.maybePrune(ctx)
		}
		for _, r := range batch {
			r <- err
		}
		if ctx.Err() != nil {
			return
		}
		wait := f.opt.Poll
		if err != nil {
			f.fail(err)
			retry = min(max(2*retry, time.Second), f.opt.RetryMax)
			wait = retry
		} else {
			retry = 0
			f.clearErr()
		}
		poll.Reset(wait)
		for waiting := true; waiting; {
			select {
			case <-ctx.Done():
				return
			case <-poll.C:
				waiting = false
			case <-f.wake:
				// While backing off, a wake-up does not cut the wait short.
				waiting = err != nil
			case <-f.rebuildCh:
				needBuild, waiting = true, false
			case r := <-f.catchUpCh:
				pending, waiting = append(pending, r), false
			}
		}
		poll.Stop()
	}
}

func (f *Feeder) fail(err error) {
	f.log.Error("search feed", "error", err)
	f.mu.Lock()
	f.st.LastError, f.st.LastErrorAt = err.Error(), f.opt.Now()
	f.mu.Unlock()
}

func (f *Feeder) clearErr() {
	f.mu.Lock()
	f.st.LastError = ""
	f.mu.Unlock()
}

// build reads the newest seq, loads every document, and then follow
// applies the changes after that seq. A change committed during the load
// has a higher seq (or, on Postgres, is a gap seeded here), so it is
// applied after the load whether or not All saw it: applying a change
// reloads the document's current state, so twice is harmless.
func (f *Feeder) build(ctx context.Context) error {
	f.setState("building")
	start := f.opt.Now()
	var top sql.NullInt64
	if err := f.d.QueryRowContext(ctx, `SELECT max(seq) FROM search_changes`).Scan(&top); err != nil {
		return fmt.Errorf("search/feed: read the newest change: %w", err)
	}
	gaps, err := f.seedGaps(ctx, top.Int64)
	if err != nil {
		return err
	}
	if err := f.ix.Load(f.src.All(ctx)); err != nil {
		return fmt.Errorf("search/feed: load %s: %w", f.ix.Name(), err)
	}
	now := f.opt.Now()
	f.pos, f.posExists, f.gaps, f.lastRead = top.Int64, top.Valid, gaps, now
	register(f, f.pos)
	f.mu.Lock()
	f.st.State, f.st.Ready = "ready", true
	f.st.AppliedSeq, f.st.NewestSeq, f.st.Gaps = f.pos, max(f.st.NewestSeq, f.pos), len(gaps)
	f.st.BuiltAt, f.st.BuildDuration = now, now.Sub(start)
	f.mu.Unlock()
	f.readyOnce.Do(func() { close(f.readyCh) })
	is := f.ix.Stats()
	f.log.Info("search index built", "documents", is.Documents, "bytes", is.Bytes, "seq", f.pos, "duration", now.Sub(start))
	return nil
}

// seedGaps finds the seqs at or below top that may still commit: the
// missing ones above the newest row older than GapWait, within the last
// maxGaps numbers.
func (f *Feeder) seedGaps(ctx context.Context, top int64) (map[int64]time.Time, error) {
	gaps := map[int64]time.Time{}
	if top == 0 {
		return gaps, nil
	}
	lo := max(top-maxGaps, 0)
	rows, err := f.d.QueryContext(ctx, `SELECT seq, at FROM search_changes WHERE seq > ? AND seq <= ? ORDER BY seq`, lo, top)
	if err != nil {
		return nil, fmt.Errorf("search/feed: read recent changes: %w", err)
	}
	defer rows.Close()
	settled := f.opt.Now().Add(-f.opt.GapWait).UnixMilli()
	seen := map[int64]bool{}
	for rows.Next() {
		var seq, at int64
		if err := rows.Scan(&seq, &at); err != nil {
			return nil, err
		}
		seen[seq] = true
		if at < settled {
			lo = seq
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("search/feed: read recent changes: %w", err)
	}
	now := f.opt.Now()
	for s := lo + 1; s <= top; s++ {
		if !seen[s] {
			gaps[s] = now
		}
	}
	return gaps, nil
}

func (f *Feeder) setState(s string) {
	f.mu.Lock()
	f.st.State = s
	f.mu.Unlock()
}

// follow reads the rows after pos in seq order, a page at a time, and
// applies this index's; then it looks for gaps that have since committed.
// Position and gaps move only once a page's documents are applied.
func (f *Feeder) follow(ctx context.Context) error {
	now := f.opt.Now()
	var lo, hi sql.NullInt64
	if err := f.d.QueryRowContext(ctx, `SELECT min(seq), max(seq) FROM search_changes`).Scan(&lo, &hi); err != nil {
		return fmt.Errorf("search/feed: read the change range: %w", err)
	}
	switch {
	case f.posExists && (!lo.Valid || lo.Int64 > f.pos):
		// The row at our position is gone; prunes go oldest first, so
		// rows after it may be gone too.
		return errRebuild
	case hi.Valid && hi.Int64 < f.pos:
		// The numbering went back (a restored database).
		return errRebuild
	case now.Sub(f.lastRead) > f.opt.PruneAge/2:
		// Away long enough for a prune elsewhere to pass unread rows.
		return errRebuild
	}
	f.mu.Lock()
	f.st.NewestSeq = hi.Int64
	f.mu.Unlock()
	name := f.ix.Name()
	for {
		rows, err := f.d.QueryContext(ctx, `SELECT seq, index_name, kind, ref_id FROM search_changes WHERE seq > ? ORDER BY seq LIMIT CAST(? AS INTEGER)`, f.pos, f.opt.ReadBatch)
		if err != nil {
			return fmt.Errorf("search/feed: read changes: %w", err)
		}
		pos := f.pos
		var keys []Key
		var newGaps [][2]int64
		n := 0
		for rows.Next() {
			var seq int64
			var idx, kind, id string
			if err := rows.Scan(&seq, &idx, &kind, &id); err != nil {
				rows.Close()
				return fmt.Errorf("search/feed: read changes: %w", err)
			}
			n++
			if seq > pos+1 {
				newGaps = append(newGaps, [2]int64{pos + 1, seq - 1})
			}
			pos = seq
			if idx == name {
				keys = append(keys, Key{kind, id})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("search/feed: read changes: %w", err)
		}
		if n == 0 {
			break
		}
		if err := f.apply(ctx, keys); err != nil {
			return err
		}
		for _, g := range newGaps {
			f.addGaps(g[0], g[1], now)
		}
		f.pos, f.posExists = pos, true
		f.publish()
		if n < f.opt.ReadBatch {
			break
		}
	}
	if err := f.fillGaps(ctx, now); err != nil {
		return err
	}
	f.lastRead = now
	register(f, f.pos)
	f.publish()
	return nil
}

func (f *Feeder) publish() {
	f.mu.Lock()
	f.st.AppliedSeq, f.st.Gaps = f.pos, len(f.gaps)
	f.st.NewestSeq = max(f.st.NewestSeq, f.pos)
	f.mu.Unlock()
}

// addGaps waits for the seqs from..to, at most maxGaps of them in all
// (the lowest dropped first: the longer a number has been missing, the
// likelier it is a rollback).
func (f *Feeder) addGaps(from, to int64, now time.Time) {
	from = max(from, to-maxGaps+1)
	for s := from; s <= to; s++ {
		f.gaps[s] = now
	}
	if len(f.gaps) > maxGaps {
		all := make([]int64, 0, len(f.gaps))
		for s := range f.gaps {
			all = append(all, s)
		}
		slices.Sort(all)
		for _, s := range all[:len(all)-maxGaps] {
			delete(f.gaps, s)
		}
	}
}

// fillGaps drops gaps waited for longer than GapWait (rolled back, or a
// row of a pruned range) and applies the ones that have committed.
func (f *Feeder) fillGaps(ctx context.Context, now time.Time) error {
	var want []int64
	for s, seen := range f.gaps {
		if now.Sub(seen) > f.opt.GapWait {
			delete(f.gaps, s)
			continue
		}
		want = append(want, s)
	}
	slices.Sort(want)
	name := f.ix.Name()
	for c := range slices.Chunk(want, gapChunk) {
		q := `SELECT seq, index_name, kind, ref_id FROM search_changes WHERE seq IN (?` + strings.Repeat(", ?", len(c)-1) + `) ORDER BY seq`
		args := make([]any, len(c))
		for i, s := range c {
			args[i] = s
		}
		rows, err := f.d.QueryContext(ctx, q, args...)
		if err != nil {
			return fmt.Errorf("search/feed: read late changes: %w", err)
		}
		var found []int64
		var keys []Key
		for rows.Next() {
			var seq int64
			var idx, kind, id string
			if err := rows.Scan(&seq, &idx, &kind, &id); err != nil {
				rows.Close()
				return fmt.Errorf("search/feed: read late changes: %w", err)
			}
			found = append(found, seq)
			if idx == name {
				keys = append(keys, Key{kind, id})
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("search/feed: read late changes: %w", err)
		}
		if err := f.apply(ctx, keys); err != nil {
			return err
		}
		for _, s := range found {
			delete(f.gaps, s)
		}
	}
	return nil
}

// apply reloads keys (each once) through Source.Load, in batches, and
// upserts what it returns and deletes the rest.
func (f *Feeder) apply(ctx context.Context, keys []Key) error {
	if len(keys) == 0 {
		return nil
	}
	seen := make(map[Key]bool, len(keys))
	uniq := keys[:0:0]
	for _, k := range keys {
		if !seen[k] {
			seen[k] = true
			uniq = append(uniq, k)
		}
	}
	for c := range slices.Chunk(uniq, f.opt.LoadBatch) {
		var docs []search.Document
		err := db.ReadTx(ctx, f.d, func(tx *sql.Tx) error {
			var err error
			docs, err = f.src.Load(ctx, tx, c)
			return err
		})
		if err != nil {
			return fmt.Errorf("search/feed: load %d documents of %s: %w", len(c), f.ix.Name(), err)
		}
		got := make(map[Key]bool, len(docs))
		for _, d := range docs {
			if err := f.ix.Upsert(d); err != nil {
				return fmt.Errorf("search/feed: %w", err)
			}
			got[Key{d.Kind, d.ID}] = true
		}
		for _, k := range c {
			if !got[k] {
				if err := f.ix.Delete(k.Kind, k.ID); err != nil {
					return fmt.Errorf("search/feed: %w", err)
				}
			}
		}
	}
	return nil
}

func (f *Feeder) maybePrune(ctx context.Context) error {
	now := f.opt.Now()
	if now.Sub(f.lastPrune) < f.opt.PruneEvery {
		return nil
	}
	if _, err := f.Prune(ctx); err != nil {
		return err
	}
	f.lastPrune = now
	return nil
}

// Prune runs one prune pass: it deletes at most PruneBatch rows older
// than PruneAge, never one at or after the position of any feeder on the
// same database in this process, in one short write transaction, and
// returns how many it deleted. Feeders run it every PruneEvery.
func (f *Feeder) Prune(ctx context.Context) (int64, error) {
	bound, ok := pruneBound(f.d)
	if !ok {
		return 0, nil
	}
	cutoff := f.opt.Now().Add(-f.opt.PruneAge).UnixMilli()
	var n int64
	err := db.Tx(ctx, f.d, func(tx *sql.Tx) error {
		r, err := tx.ExecContext(ctx, `DELETE FROM search_changes WHERE seq IN (SELECT seq FROM search_changes WHERE at < ? AND seq < ? ORDER BY seq LIMIT CAST(? AS INTEGER))`,
			cutoff, bound, f.opt.PruneBatch)
		if err != nil {
			return err
		}
		n, err = r.RowsAffected()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("search/feed: prune: %w", err)
	}
	return n, nil
}

// positions holds, per database, the position of every feeder in this
// process that has built, so a prune spares rows any of them has not read.
var positions = struct {
	sync.Mutex
	m map[*sql.DB]map[*Feeder]int64
}{m: map[*sql.DB]map[*Feeder]int64{}}

func register(f *Feeder, pos int64) {
	positions.Lock()
	defer positions.Unlock()
	if positions.m[f.d] == nil {
		positions.m[f.d] = map[*Feeder]int64{}
	}
	positions.m[f.d][f] = pos
}

func unregister(f *Feeder) {
	positions.Lock()
	defer positions.Unlock()
	delete(positions.m[f.d], f)
	if len(positions.m[f.d]) == 0 {
		delete(positions.m, f.d)
	}
}

// pruneBound is the lowest position of the database's feeders: the row
// there is kept too, so a feeder can tell its position was not pruned.
func pruneBound(d *sql.DB) (int64, bool) {
	positions.Lock()
	defer positions.Unlock()
	m := positions.m[d]
	if len(m) == 0 {
		return 0, false
	}
	first := true
	var lo int64
	for _, p := range m {
		if first || p < lo {
			lo, first = p, false
		}
	}
	return lo, true
}
