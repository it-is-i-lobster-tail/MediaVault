package db

import (
	"context"
	"path/filepath"
	"testing"
)

func TestOpenAppliesSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mediavault.db")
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
		if _, err := d.ExecContext(ctx, `INSERT INTO search_index (title, ref_id, ref_kind, library_id) VALUES ('héllo wörld', 'x', 'movie', '')`); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := d.QueryRowContext(ctx, `SELECT count(*) FROM search_index WHERE search_index MATCH 'hel*'`).Scan(&n); err != nil || n == 0 {
			t.Fatalf("fts: n=%d err=%v", n, err)
		}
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
