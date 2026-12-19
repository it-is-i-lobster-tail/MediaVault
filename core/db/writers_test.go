package db

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestWritersDoNotStarve: writers of one process that commit back to back
// share the write lock fairly. Hot writers (no pause between transactions)
// and paced ones run beside readers on a file database (or Postgres), as
// in the server; none may fail (SQLITE_BUSY, a lock timeout) and none may
// be passed by the others while it waits for its turn.
func TestWritersDoNotStarve(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	ctx := context.Background()
	d, err := OpenTest(ctx, filepath.Join(t.TempDir(), "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.ExecContext(ctx, `CREATE TABLE w (k TEXT PRIMARY KEY, n INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	const (
		hot     = 6
		paced   = 4
		readers = 4
		run     = 3 * time.Second
		least   = 10 // transactions every writer commits
		most    = 30 * time.Second
	)
	// The run lasts until every writer has committed least transactions,
	// so a machine slow enough to fit fewer in run (Postgres under CPU load
	// was seen committing 95 in all) lengthens it; most is the backstop
	// for a writer the others starve out.
	start := time.Now()
	var short atomic.Int64 // writers that have committed fewer than least
	short.Store(hot + paced)
	running := func() bool {
		return time.Since(start) < most && (time.Since(start) < run || short.Load() > 0)
	}
	var (
		mu     sync.Mutex
		waits  []time.Duration
		errs   []error
		count  = map[string]int{}
		queued = map[string]int{} // turns taken while another writer waited
		turns  atomic.Int64       // transactions that have had the write lock
		joins  atomic.Int64       // transactions that have joined the gate
		passed int64              // the most turns any transaction waited out
	)
	// Each writer's turn count as its Tx joins the gate's queue.
	type queuedKey struct{}
	joining := func(ctx context.Context) {
		if q, ok := ctx.Value(queuedKey{}).(*int64); ok {
			*q = turns.Load()
			joins.Add(1)
		}
	}
	gateJoining.Store(&joining)
	t.Cleanup(func() { gateJoining.Store(nil) })
	write := func(name string, pause time.Duration) {
		var joined int64
		wctx := context.WithValue(ctx, queuedKey{}, &joined)
		for i := 0; running(); i++ {
			began := time.Now()
			var turn int64
			var behind bool
			err := Tx(wctx, d, func(tx *sql.Tx) error {
				// Counted inside the transaction, so the count is the order
				// in which writers held the lock.
				turn = turns.Add(1)
				behind = joins.Load() > turn
				var n int
				if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM w`).Scan(&n); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, `INSERT INTO w (k, n) VALUES (?, ?)`, fmt.Sprintf("%s-%d", name, i), n)
				return err
			})
			took := time.Since(began)
			mu.Lock()
			waits = append(waits, took)
			passed = max(passed, turn-joined-1)
			count[name]++
			if count[name] == least {
				short.Add(-1)
			}
			if behind {
				queued[name]++
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", name, err))
			}
			mu.Unlock()
			if err != nil {
				return
			}
			time.Sleep(pause)
		}
	}
	var wg sync.WaitGroup
	for i := range hot {
		wg.Go(func() { write(fmt.Sprintf("hot%d", i), 0) })
	}
	for i := range paced {
		wg.Go(func() { write(fmt.Sprintf("paced%d", i), 20*time.Millisecond) })
	}
	var reads sync.Map
	for i := range readers {
		wg.Go(func() {
			n := 0
			for running() {
				var c int
				if err := d.QueryRowContext(ctx, `SELECT count(*) FROM w`).Scan(&c); err != nil {
					mu.Lock()
					errs = append(errs, fmt.Errorf("reader: %w", err))
					mu.Unlock()
					return
				}
				n++
			}
			reads.Store(i, n)
		})
	}
	wg.Wait()

	for _, err := range errs {
		t.Error(err)
	}
	slices.Sort(waits)
	worst := waits[len(waits)-1]
	p99 := waits[len(waits)*99/100]
	t.Logf("%d write transactions, p50 %v, p99 %v, worst %v; most turns waited out %d; per writer %v, while another waited %v", len(waits), waits[len(waits)/2], p99, worst, passed, count, queued)
	for i := range readers {
		if n, _ := reads.Load(i); n.(int) == 0 {
			t.Errorf("reader %d read nothing while the writers ran", i)
		}
	}
	// Fair turns: a transaction waits only for the turns queued before it,
	// at most one per other writer (each has one transaction at a time).
	// The count starts when the gate queues the writer (gateJoining, under
	// the gate's lock), so a writer the machine stops on its way to the
	// gate counts no turn that was never ahead of it, and the bound holds
	// for every transaction. Counted from before the call to Tx, writers
	// were seen to wait out 159 turns under CPU load with the gate in
	// arrival order. Latency is not the measure: a loaded machine stalls
	// every writer alike (a median of 6 ms with one turn of 330 ms was
	// seen), which is not starvation. On SQLite's busy handler alone a
	// sleeping writer was passed by hundreds of turns (its worst wait was
	// 1.23 s), the hot writers' counts differed by more than two to one,
	// and a writer could reach busy_timeout. The time bound is only a
	// backstop far above any stall seen.
	if limit := int64(hot + paced - 1); passed > limit {
		t.Errorf("a write transaction waited out %d other transactions' turns, more than the %d other writers", passed, limit)
	}
	if worst > 2*time.Second {
		t.Errorf("a write transaction took %v (median %v)", worst, waits[len(waits)/2])
	}
	// Hot writers take turns: those that held the gate while another
	// waited at it held it about equally often. A turn at a gate no one
	// else waited for costs no one: under CPU load the one writer whose
	// thread runs may take many while the others' threads are off the
	// CPU, so all turns counted together measure the machine.
	lo, hi := math.MaxInt, 0
	for name, n := range count {
		if strings.HasPrefix(name, "hot") {
			lo, hi = min(lo, queued[name]), max(hi, queued[name])
		}
		if n < least {
			t.Errorf("writer %s committed only %d transactions in %v", name, n, time.Since(start).Round(time.Millisecond))
		}
	}
	if float64(hi) > 1.5*float64(lo) {
		t.Errorf("hot writers held the gate %d to %d times while another waited: not taking turns", lo, hi)
	}
}
