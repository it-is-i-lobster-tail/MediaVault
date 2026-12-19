package db

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
)

// TestReadTxIsOneView: the statements of one ReadTx see one state of the
// database while a write commits between them, a later ReadTx sees the
// write, and a ReadTx does not take the writer gate.
func TestReadTxIsOneView(t *testing.T) {
	ctx := context.Background()
	d, err := OpenTest(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	count := func(q interface {
		QueryRowContext(context.Context, string, ...any) *sql.Row
	}) int64 {
		t.Helper()
		var n int64
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM search_changes`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	write := func() {
		t.Helper()
		if err := Tx(ctx, d, func(tx *sql.Tx) error { return RecordSearchChange(ctx, tx, "t", "doc", NewID()) }); err != nil {
			t.Fatal(err)
		}
	}
	write()
	release, err := HoldGate(ctx, d)
	if err != nil {
		t.Fatal(err)
	}
	var before, after int64
	if err := ReadTx(ctx, d, func(tx *sql.Tx) error {
		before = count(tx)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	release()
	err = ReadTx(ctx, d, func(tx *sql.Tx) error {
		before = count(tx)
		write()
		after = count(tx)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if before != 1 || after != before {
		t.Fatalf("one read saw %d then %d rows", before, after)
	}
	if n := count(d); n != 2 {
		t.Fatalf("after the read: %d rows", n)
	}
}
