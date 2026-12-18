package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func x5Scratch(t *testing.T, d *sql.DB) {
	t.Helper()
	if _, err := d.Exec(`CREATE TABLE IF NOT EXISTS x5 (k TEXT PRIMARY KEY, n INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
}

func x5Panics(fn func()) (v any) {
	defer func() { v = recover() }()
	fn()
	return nil
}

// A panic inside fn must release the gate and roll the transaction back,
// so the next writer is neither blocked nor refused.
func TestX5PanicInTxFile(t *testing.T) {
	d, err := Open(context.Background(), filepath.Join(t.TempDir(), "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	x5Scratch(t, d)
	if v := x5Panics(func() {
		_ = Tx(context.Background(), d, func(tx *sql.Tx) error {
			if _, err := tx.Exec(`INSERT INTO x5 VALUES ('a', 1)`); err != nil {
				return err
			}
			panic("boom")
		})
	}); v == nil {
		t.Fatal("panic swallowed")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	start := time.Now()
	err = Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO x5 VALUES ('b', 2)`)
		return err
	})
	if err != nil {
		t.Fatalf("writer after a panicked Tx failed after %v: %v", time.Since(start), err)
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM x5 WHERE k = 'a'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows of the panicked transaction: %d, %v", n, err)
	}
}

func TestX5PanicInTxMemory(t *testing.T) {
	d, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	x5Scratch(t, d)
	x5Panics(func() {
		_ = Tx(context.Background(), d, func(tx *sql.Tx) error {
			panic("boom")
		})
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Tx(ctx, d, func(tx *sql.Tx) error {
			_, err := tx.Exec(`INSERT INTO x5 VALUES ('b', 2)`)
			return err
		})
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("writer after a panicked Tx: %v", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("writer after a panicked Tx hangs")
	}
}

func TestX5CancelWhileWaiting(t *testing.T) {
	d, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	x5Scratch(t, d)
	hold, release := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		_ = Tx(context.Background(), d, func(tx *sql.Tx) error {
			close(hold)
			<-release
			return nil
		})
	})
	<-hold
	ctx, cancel := context.WithCancel(context.Background())
	ran := false
	res := make(chan error, 1)
	go func() {
		res <- Tx(ctx, d, func(tx *sql.Tx) error { ran = true; return nil })
	}()
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case err := <-res:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled waiter still blocked")
	}
	close(release)
	wg.Wait()
	if ran {
		t.Fatal("fn ran after cancel")
	}
	// The gate must still work and not carry a stale token.
	for range 3 {
		if err := Tx(context.Background(), d, func(tx *sql.Tx) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
}

func TestX5AlreadyCanceledNeverRuns(t *testing.T) {
	d, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 200 {
		ran := false
		err := Tx(ctx, d, func(tx *sql.Tx) error { ran = true; return nil })
		if err == nil || ran {
			t.Fatalf("canceled context: err=%v ran=%v", err, ran)
		}
	}
	if err := Tx(context.Background(), d, func(tx *sql.Tx) error { return nil }); err != nil {
		t.Fatalf("gate stuck after canceled calls: %v", err)
	}
}

// Nesting is documented as a deadlock; with a deadline it must at least
// end, with the context's error, and leave the gate usable.
func TestX5NestedTxEndsWithDeadline(t *testing.T) {
	d, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	err = Tx(ctx, d, func(tx *sql.Tx) error {
		return Tx(ctx, d, func(*sql.Tx) error { return nil })
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("nested Tx: %v", err)
	}
	if err := Tx(context.Background(), d, func(tx *sql.Tx) error { return nil }); err != nil {
		t.Fatalf("after nested misuse: %v", err)
	}
}

func TestX5ManyDatabasesIndependentGates(t *testing.T) {
	const n = 40
	dbs := make([]*sql.DB, n)
	for i := range dbs {
		d, err := OpenMemory(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		defer d.Close()
		x5Scratch(t, d)
		dbs[i] = d
	}
	hold, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = Tx(context.Background(), dbs[0], func(*sql.Tx) error { close(hold); <-release; return nil })
	}()
	<-hold
	var wg sync.WaitGroup
	errs := make(chan error, n*20)
	for i := 1; i < n; i++ {
		for j := range 20 {
			wg.Go(func() {
				ctx, c := context.WithTimeout(context.Background(), 10*time.Second)
				defer c()
				errs <- Tx(ctx, dbs[i], func(tx *sql.Tx) error {
					_, err := tx.Exec(`INSERT INTO x5 VALUES (?, 1)`, fmt.Sprint(j))
					return err
				})
			})
		}
	}
	wg.Wait()
	close(release)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a writer of another database was held up: %v", err)
		}
	}
	// Each database is independent.
	var c int
	if err := dbs[0].QueryRow(`SELECT count(*) FROM x5`).Scan(&c); err != nil || c != 0 {
		t.Fatalf("rows leaked into db 0: %d %v", c, err)
	}
}

// Writers queue first come, first served, also under -race.
func TestX5GateIsFIFO(t *testing.T) {
	d, err := OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	hold, release := make(chan struct{}), make(chan struct{})
	go func() {
		_ = Tx(context.Background(), d, func(*sql.Tx) error { close(hold); <-release; return nil })
	}()
	<-hold
	var mu sync.Mutex
	var order []int
	var wg sync.WaitGroup
	const n = 30
	for i := range n {
		wg.Go(func() {
			_ = Tx(context.Background(), d, func(*sql.Tx) error {
				mu.Lock()
				order = append(order, i)
				mu.Unlock()
				return nil
			})
		})
		time.Sleep(20 * time.Millisecond) // arrival order is i
	}
	close(release)
	wg.Wait()
	if !slices.IsSorted(order) {
		t.Fatalf("writers served out of arrival order: %v", order)
	}
}

func x5History(t *testing.T, path string) []string {
	t.Helper()
	d, err := OpenExisting(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	rows, err := d.Query(`SELECT version, name FROM schema_migrations ORDER BY version`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var v int
		var n string
		rows.Scan(&v, &n)
		out = append(out, fmt.Sprintf("%d:%s", v, n))
	}
	return out
}

func TestX5HistoryTampering(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		sql  string
		want error
	}{
		{"renamed", `UPDATE schema_migrations SET name = 'renamed.sql' WHERE version = 1`, ErrForeignSchema},
		// With one migration an emptied history reads as a fresh database;
		// applying the schema over the existing tables is what refuses it.
		{"emptied", `DELETE FROM schema_migrations WHERE version = 1`, nil},
		{"newer", `INSERT INTO schema_migrations VALUES (99, 'x.sql', 1)`, ErrNewerSchema},
		{"newer with a gap", `INSERT INTO schema_migrations VALUES (HEADV + 2, 'x.sql', 1)`, ErrNewerSchema},
		{"renumbered", `UPDATE schema_migrations SET version = HEADV + 1 WHERE version = 1`, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "mediavault.db")
			d, err := Open(ctx, path)
			if err != nil {
				t.Fatal(err)
			}
			stmt := strings.ReplaceAll(tc.sql, "HEADV", fmt.Sprint(HeadVersion()))
			if _, err := d.Exec(stmt); err != nil {
				t.Fatal(err)
			}
			d.Close()
			before := x5History(t, path)
			d, err = Open(ctx, path)
			if err == nil {
				d.Close()
				t.Fatal("tampered history was accepted")
			}
			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
			if after := x5History(t, path); !slices.Equal(before, after) {
				t.Fatalf("history changed by a refused open: %v -> %v", before, after)
			}
		})
	}
}

func TestX5ConcurrentOpenFresh(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mediavault.db")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	dbs := make(chan *sql.DB, 8)
	for range 8 {
		wg.Go(func() {
			d, err := Open(ctx, path)
			errs <- err
			if err == nil {
				dbs <- d
			}
		})
	}
	wg.Wait()
	close(errs)
	close(dbs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent Open: %v", err)
		}
	}
	for d := range dbs {
		v, err := SchemaVersion(ctx, d)
		if err != nil || v != HeadVersion() {
			t.Fatalf("version %d %v", v, err)
		}
		d.Close()
	}
}

func TestX5ChildOpen(t *testing.T) {
	path := os.Getenv("X5_OPEN_PATH")
	if path == "" {
		t.Skip("child of TestX5ConcurrentOpenTwoProcesses")
	}
	start := os.Getenv("X5_OPEN_START")
	for {
		if _, err := os.Stat(start); err == nil {
			break
		}
		time.Sleep(time.Millisecond)
	}
	d, err := Open(context.Background(), path)
	if err != nil {
		fmt.Println("CHILD-ERR", err)
		os.Exit(3)
	}
	d.Close()
}

func TestX5ConcurrentOpenTwoProcesses(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "mediavault.db")
	start := filepath.Join(dir, "go")
	var cmds []*exec.Cmd
	var outs []*strings.Builder
	for range 3 {
		c := exec.Command(os.Args[0], "-test.run=^TestX5ChildOpen$")
		c.Env = append(os.Environ(), "X5_OPEN_PATH="+path, "X5_OPEN_START="+start)
		var b strings.Builder
		c.Stdout, c.Stderr = &b, &b
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		cmds, outs = append(cmds, c), append(outs, &b)
	}
	os.WriteFile(start, nil, 0o600)
	for i, c := range cmds {
		if err := c.Wait(); err != nil {
			t.Errorf("process %d: %v\n%s", i, err, outs[i])
		}
	}
	d, err := Open(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if v, _ := SchemaVersion(context.Background(), d); v != HeadVersion() {
		t.Fatalf("version %d", v)
	}
}

func TestX5OpenExistingNeverCreatesOrMigrates(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	for name, open := range map[string]func(context.Context, string) (*sql.DB, error){"OpenExisting": OpenExisting, "OpenReadOnly": OpenReadOnly} {
		missing := filepath.Join(dir, name+"-missing.db")
		if d, err := open(ctx, missing); err == nil {
			d.Close()
			t.Errorf("%s: missing file opened", name)
		}
		if _, err := os.Stat(missing); err == nil {
			t.Errorf("%s created the file", name)
		}
		// A directory that does not exist at all.
		if d, err := open(ctx, filepath.Join(dir, "nodir", "x.db")); err == nil {
			d.Close()
			t.Errorf("%s: opened a file in a missing directory", name)
		}
		if _, err := os.Stat(filepath.Join(dir, "nodir")); err == nil {
			t.Errorf("%s created a directory", name)
		}
		// An empty file is left empty.
		empty := filepath.Join(dir, name+"-empty.db")
		os.WriteFile(empty, nil, 0o600)
		if d, err := open(ctx, empty); err == nil {
			d.Close()
		}
		if st, _ := os.Stat(empty); st.Size() != 0 {
			t.Errorf("%s wrote %d bytes into an empty file", name, st.Size())
		}
		// An older schema stays older.
		old := filepath.Join(dir, name+"-old.db")
		od, err := OpenAt(ctx, old, 1)
		if err != nil {
			t.Fatal(err)
		}
		od.Close()
		d, err := open(ctx, old)
		if err != nil {
			t.Fatalf("%s older schema: %v", name, err)
		}
		d.Close()
		if h := x5History(t, old); len(h) != 1 {
			t.Errorf("%s migrated an older database: %v", name, h)
		}
		// Garbage is refused.
		junk := filepath.Join(dir, name+"-junk.db")
		os.WriteFile(junk, []byte(strings.Repeat("not a database ", 100)), 0o600)
		if d, err := open(ctx, junk); err == nil {
			d.Close()
			t.Errorf("%s opened garbage", name)
		}
	}
}

func TestX5ReadOnlyLeavesNoSidecars(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "mediavault.db")
	d, err := Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	list := func() []string {
		es, _ := os.ReadDir(dir)
		var n []string
		for _, e := range es {
			n = append(n, e.Name())
		}
		return n
	}
	before := list()
	r, err := OpenReadOnly(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	var c int
	if err := r.QueryRow(`SELECT count(*) FROM schema_migrations`).Scan(&c); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Exec(`CREATE TABLE zz (a)`); err == nil {
		t.Error("write on a read-only handle succeeded")
	}
	r.Close()
	if after := list(); !slices.Equal(before, after) {
		t.Fatalf("directory changed: %v -> %v", before, after)
	}
	// A read-only directory: OpenReadOnly must still work.
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	if os.Getuid() != 0 {
		r, err := OpenReadOnly(ctx, path)
		if err != nil {
			t.Fatalf("read-only directory: %v", err)
		}
		r.Close()
	}
}

func TestX5OpenExistingKeepsJournalMode(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "plain.db")
	p, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	p.Exec(`CREATE TABLE t (a)`)
	p.Close()
	d, err := OpenExisting(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	p, _ = sql.Open("sqlite", path)
	defer p.Close()
	var mode string
	p.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if mode != "delete" {
		t.Fatalf("journal mode became %q", mode)
	}
}

// A data directory with URI syntax characters in its name: the server's
// database and the backup's reads must name the same file.
func TestX5PathsWithURICharacters(t *testing.T) {
	ctx := context.Background()
	for _, name := range []string{"a b", "a#b", "a%41b", "a?b", "a&b=c", "café"} {
		t.Run(name, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), name)
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(dir, "mediavault.db")
			d, err := Open(ctx, path)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			if _, err := d.Exec(`INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES ('a', 'Films', 'movies', 1, 1)`); err != nil {
				t.Fatal(err)
			}
			d.Close()
			parent, _ := os.ReadDir(filepath.Dir(dir))
			if len(parent) != 1 {
				t.Errorf("stray files next to the data directory: %v", parent)
			}
			r, err := OpenExisting(ctx, path)
			if err != nil {
				t.Fatalf("OpenExisting: %v", err)
			}
			defer r.Close()
			var n int
			if err := r.QueryRow(`SELECT count(*) FROM libraries`).Scan(&n); err != nil || n != 1 {
				t.Fatalf("the server's database is not the one a backup reads: n=%d err=%v", n, err)
			}
		})
	}
}
