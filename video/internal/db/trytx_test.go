package db

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"
)

func TestTryTxSkipsWhenTheGateIsBusy(t *testing.T) {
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
	ran := false
	start := time.Now()
	err = TryTx(ctx, d, 50*time.Millisecond, func(*sql.Tx) error { ran = true; return nil })
	if !errors.Is(err, ErrGateBusy) || ran {
		t.Fatalf("busy gate: err=%v ran=%v", err, ran)
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Errorf("TryTx waited %v", took)
	}
	release()
	release() // idempotent
	if err := TryTx(ctx, d, 50*time.Millisecond, func(*sql.Tx) error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("free gate: err=%v ran=%v", err, ran)
	}
	// A panic in a TryTx callback releases the gate and rolls back, as in Tx.
	func() {
		defer func() { _ = recover() }()
		_ = TryTx(ctx, d, time.Second, func(*sql.Tx) error { panic("boom") })
	}()
	if err := Tx(ctx, d, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
}
