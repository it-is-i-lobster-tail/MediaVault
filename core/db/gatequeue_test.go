package db

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
	"time"
)

// TestGateAbandonedWaitersDoNotBlockOthers: a waiter that leaves the queue
// (context ended, TryTx's wait over) must not hold the gate or the writers
// behind it, including when it leaves at the moment the gate is handed to it.
func TestGateAbandonedWaitersDoNotBlockOthers(t *testing.T) {
	d, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	g := gateOf(d)
	queued := func(n int) {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
			g.mu.Lock()
			l := len(g.waiters)
			g.mu.Unlock()
			if l == n {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("queue length %d, want %d", l, n)
			}
		}
	}

	for round := range 30 {
		release, err := HoldGate(context.Background(), d)
		if err != nil {
			t.Fatal(err)
		}
		cctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		var cancelled, timedOut, last error
		ran := make(chan struct{})
		wg.Add(3)
		go func() { // first in line, leaves by cancel
			defer wg.Done()
			cancelled = Tx(cctx, d, func(*sql.Tx) error { return nil })
		}()
		queued(1)
		go func() { // second, leaves by TryTx's wait
			defer wg.Done()
			timedOut = TryTx(context.Background(), d, 300*time.Millisecond, func(*sql.Tx) error { return nil })
		}()
		queued(2)
		go func() { // third stays
			defer wg.Done()
			last = Tx(context.Background(), d, func(*sql.Tx) error { close(ran); return nil })
		}()
		queued(3)
		if round%2 == 0 {
			cancel()
			time.Sleep(400 * time.Millisecond) // TryTx gives up too
			release()
			release = func() {}
		} else {
			// Cancel and hand over together: a waiter that is handed the
			// gate and cancelled at once must pass it on.
			time.Sleep(30 * time.Millisecond)
			go cancel()
			release()
			release = func() {}
		}
		select {
		case <-ran:
		case <-time.After(5 * time.Second):
			t.Fatalf("round %d: the writer behind abandoned waiters never ran", round)
		}
		release()
		wg.Wait()
		cancel()
		if last != nil {
			t.Fatalf("round %d: last writer: %v", round, last)
		}
		if timedOut != nil && !errors.Is(timedOut, ErrGateBusy) {
			t.Fatalf("round %d: TryTx: %v", round, timedOut)
		}
		// A waiter handed the gate as it was cancelled may run and fail at
		// its commit (database/sql ends a transaction whose context ended);
		// what matters is that the gate went on, which "last" shows.
		_ = cancelled
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := Tx(ctx, d, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatalf("gate stuck at the end: %v", err)
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.held || len(g.waiters) != 0 {
		t.Errorf("gate not idle: held=%v waiters=%d", g.held, len(g.waiters))
	}
}

// TestTryTxWaitIsBounded: the wait of TryTx on a busy gate ends at its
// wait (the 250 ms the best-effort writes use), neither at once nor late.
func TestTryTxWaitIsBounded(t *testing.T) {
	ctx := context.Background()
	d, err := OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	release, err := HoldGate(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	start := time.Now()
	err = TryTx(ctx, d, 250*time.Millisecond, func(*sql.Tx) error { t.Error("ran"); return nil })
	took := time.Since(start)
	if !errors.Is(err, ErrGateBusy) || took < 240*time.Millisecond || took > 2*time.Second {
		t.Errorf("TryTx on a busy gate: %v after %v", err, took)
	}
}
