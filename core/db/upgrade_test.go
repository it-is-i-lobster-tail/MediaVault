package db

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestOpenRefusesNewerSchema: a database a newer binary has migrated is
// refused before anything is applied, and the file is left byte for byte
// as it was.
func TestOpenRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	path := newerDatabase(t)
	before := fileSum(t, path)

	d, err := Open(ctx, path)
	if err == nil {
		d.Close()
		t.Fatal("Open accepted a database from a newer binary")
	}
	if !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("err = %v, want ErrNewerSchema", err)
	}
	msg := err.Error()
	for _, s := range []string{fmt.Sprintf("schema version %d", HeadVersion()+1), fmt.Sprintf("knows only %d", HeadVersion()), "refusing"} {
		if !strings.Contains(msg, s) {
			t.Errorf("error %q does not say %q", msg, s)
		}
	}
	if after := fileSum(t, path); after != before {
		t.Error("the refused database file changed")
	}
	// Nothing waits in a WAL to be checkpointed into it later either.
	if st, err := os.Stat(path + "-wal"); err == nil && st.Size() > 0 {
		t.Errorf("the refused open left a %d-byte WAL", st.Size())
	}
	// Still refused, still unchanged, on a second try.
	if _, err := Open(ctx, path); !errors.Is(err, ErrNewerSchema) {
		t.Fatalf("second open: %v", err)
	}
	if after := fileSum(t, path); after != before {
		t.Error("the refused database file changed on the second open")
	}
}

// TestOpenRefusesForeignSchema: a migration recorded under this binary's
// number with another name (another build's schema) is refused.
func TestOpenRefusesForeignSchema(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mediavault.db")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, d, `UPDATE schema_migrations SET name = '0001_something_else.sql' WHERE version = 1`)
	d.Close()
	if _, err := Open(ctx, path); !errors.Is(err, ErrForeignSchema) {
		t.Fatalf("err = %v, want ErrForeignSchema", err)
	}
}

// TestOpenExistingLeavesDatabaseAlone: the backup's open neither creates a
// missing database nor migrates an old one.
func TestOpenExistingLeavesDatabaseAlone(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	missing := filepath.Join(dir, "missing.db")
	if d, err := OpenExisting(ctx, missing); err == nil {
		d.Close()
		t.Fatal("OpenExisting opened a missing database")
	}
	if _, err := os.Stat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("OpenExisting created %s: %v", missing, err)
	}

	old := filepath.Join(dir, "old.db")
	d, err := OpenAt(ctx, old, 1)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	d, err = OpenExisting(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, err := SchemaVersion(ctx, d); err != nil || v != 1 {
		t.Fatalf("version = %d, %v; want 1", v, err)
	}
}

// newerDatabase returns a database at head plus one unknown migration, as
// a newer binary would leave it (closed, WAL checkpointed).
func newerDatabase(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mediavault.db")
	d, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	execAll(t, d,
		fmt.Sprintf(`INSERT INTO schema_migrations (version, name, applied_at) VALUES (%d, '%04d_from_the_future.sql', 1)`, HeadVersion()+1, HeadVersion()+1),
		`CREATE TABLE from_the_future (id TEXT PRIMARY KEY) STRICT`,
	)
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	return path
}

func fileSum(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func execAll(t *testing.T, d *sql.DB, stmts ...string) {
	t.Helper()
	for _, s := range stmts {
		if _, err := d.Exec(s); err != nil {
			t.Fatalf("%s: %v", s, err)
		}
	}
}
