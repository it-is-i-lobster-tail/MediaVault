package db

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

// A committed Tx that recorded a search change writes its row and wakes
// the watchers; a rolled-back one leaves no row and no wake-up, and a Tx
// that recorded nothing wakes no one.
func TestRecordSearchChange(t *testing.T) {
	ctx := context.Background()
	d, err := OpenTest(ctx, filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ch, stop := WatchSearchChanges(d)
	defer stop()
	woken := func() bool {
		select {
		case <-ch:
			return true
		case <-time.After(50 * time.Millisecond):
			return false
		}
	}
	count := func() int {
		var n int
		if err := d.QueryRowContext(ctx, `SELECT count(*) FROM search_changes`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	if err := Tx(ctx, d, func(tx *sql.Tx) error {
		return RecordSearchChange(ctx, tx, "video", "item", "a")
	}); err != nil {
		t.Fatal(err)
	}
	if !woken() {
		t.Error("no wake-up after a committed change")
	}
	if n := count(); n != 1 {
		t.Errorf("%d rows after one change, want 1", n)
	}
	var idx, kind, id string
	var at int64
	if err := d.QueryRowContext(ctx, `SELECT index_name, kind, ref_id, at FROM search_changes`).Scan(&idx, &kind, &id, &at); err != nil {
		t.Fatal(err)
	}
	if idx != "video" || kind != "item" || id != "a" || time.Since(time.UnixMilli(at)) > time.Minute {
		t.Errorf("row %q %q %q %d", idx, kind, id, at)
	}

	boom := errors.New("boom")
	if err := Tx(ctx, d, func(tx *sql.Tx) error {
		if err := RecordSearchChange(ctx, tx, "video", "item", "b"); err != nil {
			return err
		}
		return boom
	}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if woken() {
		t.Error("wake-up after a rolled-back change")
	}
	if n := count(); n != 1 {
		t.Errorf("%d rows after a rollback, want 1", n)
	}

	if err := Tx(ctx, d, func(tx *sql.Tx) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if woken() {
		t.Error("wake-up after a transaction without a search change")
	}

	if err := Tx(ctx, d, func(tx *sql.Tx) error { return RecordSearchChange(ctx, tx, "video", "", "x") }); err == nil {
		t.Error("a change without a kind was recorded")
	}

	stop()
	if err := Tx(ctx, d, func(tx *sql.Tx) error { return RecordSearchChange(ctx, tx, "video", "item", "c") }); err != nil {
		t.Fatal(err)
	}
	if woken() {
		t.Error("wake-up after the watch stopped")
	}
}
