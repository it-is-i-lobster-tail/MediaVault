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
// and paced ones run beside readers on a file database, as in the server;
// none may fail with SQLITE_BUSY and none may be passed by the others
// while it waits for its turn.
func TestWritersDoNotStarve(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	ctx := context.Background()
	d, err := Open(ctx, filepath.Join(t.TempDir(), "mediavault.db"))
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
	)
	stop := time.Now().Add(run)
	var (
		mu     sync.Mutex
		waits  []time.Duration
		errs   []error
		count  = map[string]int{}
		turns  atomic.Int64 // transactions that have had the write lock
		passed int64        // the most turns any transaction waited out
		passes []int64      // turns each transaction waited out
	)
	write := func(name string, pause time.Duration) {
		for i := 0; time.Now().Before(stop); i++ {
			began := time.Now()
			queued := turns.Load()
			var turn int64
			err := Tx(ctx, d, func(tx *sql.Tx) error {
				// Counted inside the transaction, so the count is the order
				// in which writers held the lock.
				turn = turns.Add(1)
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
			passed = max(passed, turn-queued-1)
			passes = append(passes, turn-queued-1)
			count[name]++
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
			for time.Now().Before(stop) {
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
	t.Logf("%d write transactions, p50 %v, p99 %v, worst %v; most turns waited out %d; per writer %v", len(waits), waits[len(waits)/2], p99, worst, passed, count)
	for i := range readers {
		if n, _ := reads.Load(i); n.(int) == 0 {
			t.Errorf("reader %d read nothing while the writers ran", i)
		}
	}
	// Fair turns: a transaction waits only for the turns queued before it,
	// at most one per other writer (each has one transaction at a time).
	// The count starts just before Tx joins the gate's queue, so a writer
	// descheduled in that gap also counts turns that were never ahead of
	// it: on loaded CI runners 10 and 14 were seen with the gate in arrival
	// order. Hence 99% of transactions must keep the bound and none may
	// exceed three times it. Latency is not the measure: a loaded machine
	// stalls every writer alike (a median of 6 ms with one turn of 330 ms
	// was seen), which is not starvation. On SQLite's busy handler alone a
	// sleeping writer was passed by hundreds of turns (its worst wait was
	// 1.23 s), the hot writers' counts differed by more than two to one,
	// and a writer could reach busy_timeout. The absolute bound is only a
	// backstop far above any stall seen.
	limit := int64(hot + paced - 1)
	slices.Sort(passes)
	if p := passes[len(passes)*99/100]; p > limit {
		t.Errorf("1%% of write transactions waited out more than %d other transactions' turns, more than the %d other writers", p, limit)
	}
	if passed > 3*limit {
		t.Errorf("a write transaction waited out %d other transactions' turns, more than three times the %d other writers", passed, limit)
	}
	if worst > 2*time.Second {
		t.Errorf("a write transaction took %v (median %v)", worst, waits[len(waits)/2])
	}
	lo, hi := math.MaxInt, 0
	for name, n := range count {
		if strings.HasPrefix(name, "hot") {
			lo, hi = min(lo, n), max(hi, n)
		}
		if n < 10 {
			t.Errorf("writer %s committed only %d transactions in %v", name, n, run)
		}
	}
	if float64(hi) > 1.5*float64(lo) {
		t.Errorf("hot writers committed %d to %d transactions: not taking turns", lo, hi)
	}
}
