package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenAppliesSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "cuemarkd.db")
	for range 2 { // second open must be a no-op
		d, err := Open(ctx, path)
		if err != nil {
			t.Fatal(err)
		}
		var mode string
		if err := d.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil || mode != "wal" {
			t.Fatalf("journal_mode = %q, %v", mode, err)
		}
		var fk int
		if err := d.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&fk); err != nil || fk != 1 {
			t.Fatalf("foreign_keys = %d, %v", fk, err)
		}
		// The audio search tables are FTS5: the driver must have it.
		conn, err := d.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.fts_check USING fts5(title, tokenize = 'unicode61 remove_diacritics 2')`); err != nil {
			t.Fatal(err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO temp.fts_check (title) VALUES ('héllo wörld')`); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := conn.QueryRowContext(ctx, `SELECT count(*) FROM temp.fts_check WHERE fts_check MATCH 'hel*'`).Scan(&n); err != nil || n == 0 {
			t.Fatalf("fts: n=%d err=%v", n, err)
		}
		conn.Close()
		d.Close()
	}
}

func TestOpenMemory(t *testing.T) {
	d, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Exec(`INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES ('a', 'Films', 'movies', 1, 1)`); err != nil {
		t.Fatal(err)
	}
}
