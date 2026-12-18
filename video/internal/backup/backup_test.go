package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

const keyName = "url-signing.key"

func newDataDir(t *testing.T) (string, *sql.DB) {
	t.Helper()
	dir := t.TempDir()
	d, err := db.Open(context.Background(), filepath.Join(dir, "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return dir, d
}

func opts(data, out string, at time.Time) Options {
	return Options{DataDir: data, Database: "mediavault.db", KeyFile: keyName, OutDir: out, Now: func() time.Time { return at }}
}

// addPair writes one library and its folder in one transaction: in any
// consistent snapshot the two tables have the same number of rows.
func addPair(ctx context.Context, d *sql.DB) error {
	return db.Tx(ctx, d, func(tx *sql.Tx) error {
		id := db.NewID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES (?, ?, 'movies', 1, 1)`, id, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO library_folders (id, library_id, root, path) VALUES (?, ?, 'films', ?)`, db.NewID(), id, id)
		return err
	})
}

// CheckSnapshot opens a backup file read-only and checks that it is
// intact and consistent: integrity, foreign keys, and the pair invariant.
// It returns the number of pairs.
func checkSnapshot(t *testing.T, path string) int {
	t.Helper()
	ctx := context.Background()
	d, err := db.OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var ok string
	if err := d.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Fatalf("%s: integrity_check = %q, %v", path, ok, err)
	}
	rows, err := d.Query(`PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Errorf("%s: foreign key violations", path)
	}
	rows.Close()
	var libs, folders int
	if err := d.QueryRow(`SELECT (SELECT count(*) FROM libraries), (SELECT count(*) FROM library_folders)`).Scan(&libs, &folders); err != nil {
		t.Fatal(err)
	}
	if libs != folders {
		t.Fatalf("%s: torn snapshot: %d libraries, %d folders", path, libs, folders)
	}
	return libs
}

// writers runs n goroutines committing pairs on d (the server's own
// connection pool) until stopped, each pausing pace between commits.
type writers struct {
	stop    atomic.Bool
	wg      sync.WaitGroup
	commits atomic.Int64
	slowest atomic.Int64
	errs    chan error
}

func startWriters(ctx context.Context, d *sql.DB, n int, pace time.Duration) *writers {
	w := &writers{errs: make(chan error, n)}
	for range n {
		w.wg.Go(func() {
			for !w.stop.Load() {
				start := time.Now()
				if err := addPair(ctx, d); err != nil {
					w.errs <- err
					return
				}
				if el := int64(time.Since(start)); el > w.slowest.Load() {
					w.slowest.Store(el)
				}
				w.commits.Add(1)
				time.Sleep(pace)
			}
		})
	}
	return w
}

// Stop stops the writers and fails the test if any of them failed.
func (w *writers) Stop(t *testing.T) {
	t.Helper()
	if w.stop.Swap(true) {
		return
	}
	w.wg.Wait()
	close(w.errs)
	for err := range w.errs {
		t.Errorf("writer failed during backups: %v", err)
	}
}

// backupsBeside runs five backups while w writes and checks that each is
// intact, a consistent snapshot, and holds at least what was committed
// before it started.
func backupsBeside(t *testing.T, ctx context.Context, data string, w *writers, seed int) {
	t.Helper()
	out := t.TempDir()
	base := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
	var counts []int
	for i := range 5 {
		before := w.commits.Load()
		res, err := Run(ctx, opts(data, out, base.Add(time.Duration(i)*time.Second)))
		if err != nil {
			w.Stop(t)
			t.Fatal(err)
		}
		if res.SchemaVersion != db.HeadVersion() {
			t.Errorf("schema version %d, want %d", res.SchemaVersion, db.HeadVersion())
		}
		n := checkSnapshot(t, res.Path)
		if n < seed+int(before) {
			t.Errorf("backup %d holds %d pairs; %d had been committed before it started", i, n, seed+int(before))
		}
		counts = append(counts, n)
	}
	during := w.commits.Load()
	w.Stop(t)
	if during == 0 {
		t.Fatal("no writer committed while the backups ran")
	}
	if !slices.IsSorted(counts) {
		t.Errorf("snapshots went backwards: %v", counts)
	}
	t.Logf("%d commits during 5 backups; pairs per backup %v; slowest commit %v", during, counts, time.Duration(w.slowest.Load()))
}

func seed(t *testing.T, ctx context.Context, d *sql.DB, n int) {
	t.Helper()
	// Enough data that a VACUUM INTO takes a while.
	for range n {
		if err := addPair(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
}

// TestBackupBesideWriters runs backups while several writers commit on
// the server's own connection pool. The backups use their own connection,
// as the backup process beside the server does. Every backup must be
// intact and a consistent snapshot, and no writer may fail.
//
// The writers pause between commits: several writers in one pool that
// commit back to back starve each other on SQLite's busy handler whether
// or not a backup runs, which is not what this test is about.
func TestBackupBesideWriters(t *testing.T) {
	ctx := context.Background()
	data, d := newDataDir(t)
	seed(t, ctx, d, 2000)
	w := startWriters(ctx, d, 4, 2*time.Millisecond)
	defer w.Stop(t)
	backupsBeside(t, ctx, data, w, 2000)
}

// TestBackupDoesNotBlockTheWriter: one writer committing back to back (a
// few milliseconds a commit on its own) is never held up by the backups'
// read transactions; busy_timeout is 5 s, so a writer that waited on a
// backup would show commits of seconds.
func TestBackupDoesNotBlockTheWriter(t *testing.T) {
	ctx := context.Background()
	data, d := newDataDir(t)
	seed(t, ctx, d, 2000)
	w := startWriters(ctx, d, 1, 0)
	defer w.Stop(t)
	backupsBeside(t, ctx, data, w, 2000)
	if s := time.Duration(w.slowest.Load()); s > time.Second {
		t.Errorf("a commit took %v while backups ran", s)
	}
}

func TestBackupFileModesAndKey(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	if err := os.WriteFile(filepath.Join(data, keyName), []byte("k3y-material-k3y-material-k3y-material"), 0o600); err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	at := time.Date(2026, 12, 13, 1, 2, 3, 0, time.FixedZone("x", 3600))
	res, err := Run(ctx, opts(data, out, at))
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(out, "mediavault-20261213T000203Z.db"); res.Path != want {
		t.Errorf("path %s, want %s (UTC)", res.Path, want)
	}
	if res.KeyPath != filepath.Join(out, "mediavault-20261213T000203Z.url-signing.key") {
		t.Errorf("key path %q", res.KeyPath)
	}
	for _, p := range []string{res.Path, res.KeyPath} {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %04o, want 0600", p, st.Mode().Perm())
		}
	}
	if b, _ := os.ReadFile(res.KeyPath); string(b) != "k3y-material-k3y-material-k3y-material" {
		t.Error("key copy differs")
	}
	if st, _ := os.Stat(res.Path); st.Size() != res.Size || res.Size == 0 {
		t.Errorf("size %d, file %d", res.Size, st.Size())
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != 2 {
		t.Errorf("output holds %d files, want 2 (no temporary left)", len(entries))
	}
	checkSnapshot(t, res.Path)

	// No key in the data directory (or none asked for): nothing copied.
	os.Remove(filepath.Join(data, keyName))
	res, err = Run(ctx, opts(data, out, at.Add(time.Second)))
	if err != nil || res.KeyPath != "" {
		t.Fatalf("without a key: %+v, %v", res, err)
	}
}

func TestBackupNeverOverwrites(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	out := t.TempDir()
	at := time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC)
	name := filepath.Join(out, "mediavault-20261213T000000Z.db")
	if err := os.WriteFile(name, []byte("precious"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(ctx, opts(data, out, at)); !errors.Is(err, ErrExists) {
		t.Fatalf("err = %v, want ErrExists", err)
	}
	if b, _ := os.ReadFile(name); string(b) != "precious" {
		t.Error("existing file was changed")
	}
	if entries, _ := os.ReadDir(out); len(entries) != 1 {
		t.Errorf("output holds %d files, want 1", len(entries))
	}
}

func TestPruneOnlyOwnFiles(t *testing.T) {
	ctx := context.Background()
	data, _ := newDataDir(t)
	out := t.TempDir()
	foreign := []string{
		"notes.txt",
		"mediavault-old.db",
		"mediavault-20200101T000000Z.db.bak",
		"other-20200101T000000Z.db",
		".mediavault-20200101T000000Z.db.0011223344556677.tmp",
	}
	for _, n := range foreign {
		if err := os.WriteFile(filepath.Join(out, n), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// A key copy whose database is gone, older than everything kept.
	if err := os.WriteFile(filepath.Join(out, "mediavault-20200101T000000Z.url-signing.key"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A directory with a matching name is not a backup either.
	if err := os.Mkdir(filepath.Join(out, "mediavault-20200101T000001Z.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var last Result
	for i := range 5 {
		o := opts(data, out, base.Add(time.Duration(i)*time.Hour))
		o.Keep = 3
		res, err := Run(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		last = res
	}
	if want := []string{"mediavault-20260101T010000Z.db"}; !slices.Equal(last.Pruned, want) {
		t.Errorf("last prune removed %v, want %v", last.Pruned, want)
	}
	var got []string
	entries, _ := os.ReadDir(out)
	for _, e := range entries {
		got = append(got, e.Name())
	}
	want := append(slices.Clone(foreign),
		"mediavault-20200101T000001Z.db",
		"mediavault-20260101T020000Z.db", "mediavault-20260101T030000Z.db", "mediavault-20260101T040000Z.db")
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("output after pruning:\n got %v\nwant %v", got, want)
	}
}

// TestBackupIsAPlainCopy: a database at an older or a newer schema than
// this binary's is copied as it is, and the source is not migrated.
func TestBackupIsAPlainCopy(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name    string
		make    func(t *testing.T, path string)
		version int
	}{
		{"older", func(t *testing.T, path string) {
			d, err := db.OpenAt(ctx, path, 1)
			if err != nil {
				t.Fatal(err)
			}
			d.Close()
		}, 1},
		{"newer", func(t *testing.T, path string) {
			d, err := db.Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			_, err = d.Exec(`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, 'future.sql', 1)`, db.HeadVersion()+1)
			d.Close()
			if err != nil {
				t.Fatal(err)
			}
		}, db.HeadVersion() + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, out := t.TempDir(), t.TempDir()
			src := filepath.Join(data, "mediavault.db")
			tc.make(t, src)
			res, err := Run(ctx, Options{DataDir: data, Database: "mediavault.db", OutDir: out, Now: time.Now})
			if err != nil {
				t.Fatal(err)
			}
			if res.SchemaVersion != tc.version {
				t.Errorf("backup at version %d, want %d", res.SchemaVersion, tc.version)
			}
			d, err := db.OpenReadOnly(ctx, src)
			if err != nil {
				t.Fatal(err)
			}
			defer d.Close()
			if v, _ := db.SchemaVersion(ctx, d); v != tc.version {
				t.Errorf("source moved to version %d", v)
			}
		})
	}
}

func TestBackupErrors(t *testing.T) {
	ctx := context.Background()
	empty := t.TempDir()
	out := t.TempDir()
	_, err := Run(ctx, Options{DataDir: empty, Database: "mediavault.db", OutDir: out})
	if err == nil || err.Error() != fmt.Sprintf("no database at %s", filepath.Join(empty, "mediavault.db")) {
		t.Errorf("missing database: %v", err)
	}
	if _, err := os.Stat(filepath.Join(empty, "mediavault.db")); !errors.Is(err, os.ErrNotExist) {
		t.Error("a missing database was created")
	}
	data, _ := newDataDir(t)
	if _, err := Run(ctx, Options{DataDir: data, Database: "mediavault.db", OutDir: filepath.Join(out, "nope")}); err == nil {
		t.Error("missing output directory accepted")
	}
	if _, err := Run(ctx, Options{DataDir: data, Database: "mediavault.db", OutDir: "relative"}); err == nil {
		t.Error("relative output directory accepted")
	}
	if _, err := Run(ctx, Options{DataDir: data, Database: "../mediavault.db", OutDir: out}); err == nil {
		t.Error("database outside the data directory accepted")
	}
	if _, err := Run(ctx, Options{DataDir: data, Database: "mediavault.db", OutDir: out, Keep: -1}); err == nil {
		t.Error("negative keep accepted")
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("failed runs left %d files", len(entries))
	}
}
