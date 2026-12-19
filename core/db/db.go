// Package db opens MediaVault's database, SQLite (the default) or Postgres,
// and applies the embedded, numbered migrations: migrations/ for SQLite,
// migrations_postgres/ for Postgres, the same steps under the same names.
// It holds no queries: each domain package owns its own sqlc-generated
// queries against the schema in migrations/, which run on Postgres through
// this package's connector (postgres.go).
package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite" // also registers the "sqlite" driver
	sqlite3 "modernc.org/sqlite/lib"
)

//go:embed migrations/*.sql migrations_postgres/*.sql
var migrationFS embed.FS

// migrationDir is where a dialect's migrations are in migrationFS.
func migrationDir(d Dialect) string {
	if d == Postgres {
		return "migrations_postgres"
	}
	return "migrations"
}

// Open opens (creating if needed) the database at path, in WAL mode with
// foreign keys on, and applies any pending migrations. SQLite has one
// writer: every write runs in Tx, which serialises the process's writers
// (see Tx); reads use the pool directly and run in parallel.
//
// The database holds token hashes and sign-in links, so a new file is
// created 0600 before SQLite opens it (SQLite would use 0644 less the
// umask). SQLite gives the -wal and -shm files the database file's
// permissions; an existing database with group or other bits is tightened
// when the process owns it.
func Open(ctx context.Context, path string) (*sql.DB, error) {
	if err := ensurePrivate(path); err != nil {
		return nil, err
	}
	return openFile(ctx, path)
}

// openFile opens the file database at path with the server's pragmas. The
// writer gate is the file's, so two handles on one file in this process
// (a test's, or a command's beside the server's) still take turns.
func openFile(ctx context.Context, path string) (*sql.DB, error) {
	key := path
	if abs, err := filepath.Abs(path); err == nil {
		key = abs
	}
	g, _ := fileGates.LoadOrStore(key, newGate())
	return open(ctx, uriPath(path)+"?"+pragmas(true), g.(*gate), 0)
}

// uriPath makes path a SQLite URI filename, escaping the characters ('?',
// '#', '%') a URI would otherwise read as syntax.
func uriPath(path string) string {
	return "file:" + (&url.URL{Path: path}).EscapedPath()
}

// OpenPostgres opens the Postgres database named by dsn (a postgres://
// URL or key=value string) and applies any pending migrations. As for
// SQLite, every write runs in Tx: the process's writers take turns at an
// in-process gate (one per connection string), and each write transaction
// also takes a transaction-scoped advisory lock, so writers in other
// processes take turns with them as SQLite's file lock makes them.
func OpenPostgres(ctx context.Context, dsn string, opts ...PostgresOption) (*sql.DB, error) {
	return openPostgres(ctx, dsn, 0, opts)
}

func openPostgres(ctx context.Context, dsn string, upTo int, opts []PostgresOption) (*sql.DB, error) {
	c, err := newPGConnector(dsn, opts...)
	if err != nil {
		return nil, err
	}
	return openPGConnector(ctx, c, dsn, upTo)
}

func openPGConnector(ctx context.Context, c driver.Connector, dsn string, upTo int) (*sql.DB, error) {
	d := sql.OpenDB(c)
	d.SetMaxOpenConns(pgMaxConns)
	d.SetMaxIdleConns(pgMaxConns)
	d.SetConnMaxIdleTime(5 * time.Minute)
	// A connection lives at most 30 minutes, so one that a failover or a
	// proxy has silently cut is not kept for ever.
	d.SetConnMaxLifetime(30 * time.Minute)
	if err := d.PingContext(ctx); err != nil {
		d.Close()
		return nil, fmt.Errorf("db: connect to postgres: %w", err)
	}
	g, _ := fileGates.LoadOrStore("postgres\x00"+dsn, newGate())
	gates.Store(d, g.(*gate))
	if err := migrate(ctx, d, upTo); err != nil {
		gates.Delete(d)
		d.Close()
		return nil, err
	}
	return d, nil
}

// OpenPostgresExisting opens the Postgres database named by dsn as it is:
// it runs no migration and writes nothing, so a database of any schema
// version is left exactly as found. For tests that inspect or administer
// a database without migrating it.
func OpenPostgresExisting(ctx context.Context, dsn string, opts ...PostgresOption) (*sql.DB, error) {
	c, err := newPGConnector(dsn, opts...)
	if err != nil {
		return nil, err
	}
	d := sql.OpenDB(c)
	d.SetMaxOpenConns(2)
	if err := d.PingContext(ctx); err != nil {
		d.Close()
		return nil, fmt.Errorf("db: connect to postgres: %w", err)
	}
	return d, nil
}

// pgMaxConns bounds a Postgres handle's connections: reads run in
// parallel as on SQLite's pool, without using up a shared server's
// max_connections.
const pgMaxConns = 16

// HeadVersion is the newest migration embedded in this binary.
func HeadVersion() int {
	ms, err := migrations(SQLite)
	if err != nil {
		return 0
	}
	return len(ms)
}

// SchemaVersion returns the newest migration recorded in the database (0
// for one without the schema_migrations table: not a MediaVault database,
// or an empty file).
func SchemaVersion(ctx context.Context, d *sql.DB) (int, error) {
	return schemaVersion(ctx, d, DialectOf(d))
}

func schemaVersion(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, dialect Dialect) (int, error) {
	var has int
	probe := `SELECT count(*) FROM sqlite_schema WHERE type = 'table' AND name = 'schema_migrations'`
	if dialect == Postgres {
		probe = `SELECT count(*) FROM information_schema.tables WHERE table_schema = current_schema() AND table_name = 'schema_migrations'`
	}
	if err := q.QueryRowContext(ctx, probe).Scan(&has); err != nil {
		return 0, fmt.Errorf("db: read schema version: %w", err)
	}
	if has == 0 {
		return 0, nil
	}
	var v int
	if err := q.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v); err != nil {
		return 0, fmt.Errorf("db: read schema version: %w", err)
	}
	return v, nil
}

// ensurePrivate creates path 0600 if it does not exist and removes group
// and other permission bits from it and its -wal/-shm siblings otherwise
// (best effort).
func ensurePrivate(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("db: create %s: %w", path, err)
	}
	f.Close()
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm()&0o077 == 0 {
			continue
		}
		// Best effort: a file owned by someone else cannot be changed, and
		// the server's data-dir check reports that case.
		_ = os.Chmod(p, st.Mode().Perm()&0o700)
	}
	return nil
}

// OpenMemory opens a private in-memory database with the schema applied.
// For tests. Each call returns an independent database: with
// MEDIAVAULT_TEST_POSTGRES_URL set, a new schema of that Postgres database
// (see OpenTestPostgres), so the tests that use it run on Postgres.
func OpenMemory(ctx context.Context) (*sql.DB, error) {
	if TestPostgresURL() != "" {
		return OpenTestPostgres(ctx, 0)
	}
	return OpenMemorySQLite(ctx)
}

// OpenMemorySQLite is OpenMemory on SQLite whatever the environment says.
func OpenMemorySQLite(ctx context.Context) (*sql.DB, error) {
	// Every connection to :memory: is a separate database, so keep one
	// (open sets it before the migrations run).
	return open(ctx, "file::memory:?"+pragmas(false), newGate(), 0)
}

func pragmas(wal bool) string {
	q := url.Values{}
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	if wal {
		q.Add("_pragma", "journal_mode(WAL)")
	}
	// A plain BEGIN takes the write lock up front: a write transaction
	// never fails with SQLITE_BUSY on upgrading a read lock. Writers of
	// this process do not meet on the lock at all (they take turns at the
	// gate, see Tx); busy_timeout is for another process, such as an admin
	// subcommand beside the server.
	q.Add("_txlock", "immediate")
	return q.Encode()
}

// open opens dsn, gives it the writer gate g and migrates it to version
// upTo (0: the newest).
func open(ctx context.Context, dsn string, g *gate, upTo int) (*sql.DB, error) {
	d, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(dsn, "file::memory:") {
		d.SetMaxOpenConns(1)
	}
	d.SetConnMaxIdleTime(5 * time.Minute)
	gates.Store(d, g)
	if err := connect(ctx, d); err != nil {
		gates.Delete(d)
		d.Close()
		return nil, err
	}
	if err := migrate(ctx, d, upTo); err != nil {
		gates.Delete(d)
		d.Close()
		return nil, err
	}
	return d, nil
}

// isBusy reports whether err is SQLITE_BUSY or one of its extended codes.
func isBusy(err error) bool {
	var se *sqlite.Error
	return errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_BUSY
}

// connect makes d's first connection. A new connection sets journal_mode
// to WAL, which on a file still in rollback mode takes the write lock from
// a read lock; SQLite refuses that at once, without waiting out
// busy_timeout, while another process does the same (waiting could
// deadlock). Two processes opening a fresh file together meet exactly
// there, so a connection refused that way is retried, within the 5 s
// busy_timeout bounds every other wait for another process by.
func connect(ctx context.Context, d *sql.DB) error {
	deadline := time.Now().Add(5 * time.Second)
	wait := 5 * time.Millisecond
	for {
		err := d.PingContext(ctx)
		if err == nil || !isBusy(err) || time.Now().After(deadline) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(2*wait, 200*time.Millisecond)
	}
}

// gate is a database's writer gate: one holder at a time, and writers
// that find it held queue for it and are handed it in arrival order.
type gate struct {
	mu      sync.Mutex
	held    bool
	waiters []chan struct{} // closed when handed the gate, first first
}

func newGate() *gate { return &gate{} }

// join takes g if it is free (ready is nil) or queues for it (ready is
// closed once g is handed over). Taking and queueing happen under g.mu,
// where gateJoining sees them.
func (g *gate) join(ctx context.Context) (ready chan struct{}) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if h := gateJoining.Load(); h != nil {
		(*h)(ctx)
	}
	if !g.held {
		g.held = true
		return nil
	}
	ready = make(chan struct{})
	g.waiters = append(g.waiters, ready)
	return ready
}

// leave gives up the place ready holds in the queue; if g was handed over
// meanwhile, it passes it on.
func (g *gate) leave(ready chan struct{}) {
	g.mu.Lock()
	if i := slices.Index(g.waiters, ready); i >= 0 {
		g.waiters = slices.Delete(g.waiters, i, i+1)
		g.mu.Unlock()
		return
	}
	g.mu.Unlock()
	g.release()
}

// release hands g to the first writer queued for it, or frees it.
func (g *gate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.waiters) == 0 {
		g.held = false
		return
	}
	close(g.waiters[0])
	g.waiters = slices.Delete(g.waiters, 0, 1)
}

// take takes g, waiting in the queue until it is handed over, ctx ends
// (the context's error) or timeout fires (ErrGateBusy).
func (g *gate) take(ctx context.Context, timeout <-chan time.Time) error {
	ready := g.join(ctx)
	if ready == nil {
		return nil
	}
	select {
	case <-ready:
		return nil
	case <-timeout:
		g.leave(ready)
		return ErrGateBusy
	case <-ctx.Done():
		g.leave(ready)
		return fmt.Errorf("db: wait for the writer gate: %w", ctx.Err())
	}
}

var (
	// gates maps each *sql.DB opened here to its writer gate.
	gates sync.Map // *sql.DB -> *gate
	// fileGates is the gate of each database file, by absolute path.
	fileGates sync.Map // string -> *gate
)

// gateOf is d's writer gate; a handle not opened by this package gets its
// own.
func gateOf(d *sql.DB) *gate {
	g, _ := gates.LoadOrStore(d, newGate())
	return g.(*gate)
}

// Tx runs fn in a write transaction, committing if fn returns nil. It is
// the only way to write: no package begins a transaction itself or writes
// outside one (a test enforces it).
//
// SQLite has one writer, and its busy handler is no queue: a writer that
// finds the lock taken sleeps for growing intervals and retries, so writers
// that commit back to back keep taking the lock while a waiting one sleeps,
// until it fails with SQLITE_BUSY at busy_timeout. Tx therefore first
// takes the database's writer gate, in arrival order, and holds it until
// the commit or rollback: writers of this process take turns, each waiting
// only for the transactions queued before it, and never meet on SQLite's
// lock. A writer in another process (an admin subcommand) still meets
// them there, under busy_timeout. Waiting at the gate ends with ctx.
//
// The gate is held for all of fn, so fn must not do file or network I/O or
// call the worker (the rule for every write transaction), and must not
// call Tx itself (or anything that does): the gate is not re-entrant and
// that call waits for ever.
func Tx(ctx context.Context, d *sql.DB, fn func(tx *sql.Tx) error) error {
	g := gateOf(d)
	if ctx.Err() != nil {
		return fmt.Errorf("db: wait for the writer gate: %w", ctx.Err())
	}
	if err := g.take(ctx, nil); err != nil {
		return err
	}
	return runGated(ctx, d, g, fn)
}

// gateJoining, when set, is called with the writer's context at the
// moment it takes the gate or joins its queue, under the gate's lock. The
// fairness test counts turns from there, so a writer the machine stopped
// on its way to the gate is not taken for one the gate let others pass.
var gateJoining atomic.Pointer[func(context.Context)]

// ReadTx runs fn in a read-only transaction whose statements all see one
// state of the database, so reads split over several statements belong
// together. It takes no writer gate: on SQLite a read-only BEGIN is
// deferred (not the pool's BEGIN IMMEDIATE) and its first read fixes the
// snapshot; Postgres needs REPEATABLE READ for that. The transaction is
// always rolled back: fn must not write. On a memory database it holds
// the one connection, so fn must read only through tx.
func ReadTx(ctx context.Context, d *sql.DB, fn func(tx *sql.Tx) error) error {
	opts := &sql.TxOptions{ReadOnly: true}
	if DialectOf(d) == Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := d.BeginTx(ctx, opts)
	if err != nil {
		return fmt.Errorf("db: begin a read: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	return fn(tx)
}

// ErrGateBusy is returned by TryTx when the writer gate stayed taken for
// the whole wait.
var ErrGateBusy = errors.New("db: writer gate busy")

// TryTx is Tx for best-effort writes on hot read paths (a "last seen"
// touch): it waits at most wait for the writer gate and otherwise returns
// ErrGateBusy without running fn, so a long write elsewhere never holds up
// the read that merely wanted to record itself. Real writes use Tx and
// wait their turn.
func TryTx(ctx context.Context, d *sql.DB, wait time.Duration, fn func(tx *sql.Tx) error) error {
	g := gateOf(d)
	if ctx.Err() != nil {
		return fmt.Errorf("db: wait for the writer gate: %w", ctx.Err())
	}
	// A free gate is taken even with no wait.
	t := time.NewTimer(wait)
	defer t.Stop()
	if err := g.take(ctx, t.C); err != nil {
		return err
	}
	return runGated(ctx, d, g, fn)
}

// HoldGate takes d's writer gate without beginning a transaction and
// returns its release. It is for tests of the best-effort writers: a held
// Tx on a memory database would also hold its one connection and block
// every read, which is not what a busy gate does to a file database.
func HoldGate(ctx context.Context, d *sql.DB) (release func(), err error) {
	g := gateOf(d)
	if ctx.Err() != nil {
		return nil, fmt.Errorf("db: wait for the writer gate: %w", ctx.Err())
	}
	if err := g.take(ctx, nil); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(g.release) }, nil
}

// runGated runs fn in a transaction while holding g. A panic in fn rolls
// the transaction back before the gate is released and the panic goes on:
// the connection must not be returned to the pool inside BEGIN IMMEDIATE,
// or the next writer would meet the open write lock (and the one
// connection of a memory database would never come back).
func runGated(ctx context.Context, d *sql.DB, g *gate, fn func(tx *sql.Tx) error) (err error) {
	defer g.release()
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	done := false
	defer func() {
		if !done {
			_ = tx.Rollback()
		}
	}()
	if DialectOf(d) == Postgres {
		// Postgres's BEGIN IMMEDIATE: one writer across every process on
		// the database (a second server, a command beside it), each
		// waiting at most 5 s for another process, as busy_timeout bounds
		// a SQLite writer. Released by the commit or rollback. One round
		// trip: the materialized CTE sets the timeout before the lock is
		// waited for.
		if _, err := tx.ExecContext(ctx, writeSetup, writerLockClass); err != nil {
			if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == pgLockNotAvailable {
				return fmt.Errorf("db: take the writer lock: %w: %w", ErrWriterLockTimeout, err)
			}
			return fmt.Errorf("db: take the writer lock: %w", err)
		}
	}
	st := beginTxState(d, tx)
	defer endTxState(tx)
	if err := fn(tx); err != nil {
		done = true
		_ = tx.Rollback()
		return err
	}
	done = true
	if err := tx.Commit(); err != nil {
		return err
	}
	st.committed()
	return nil
}

// writeSetup begins every Postgres write transaction: lock_timeout for
// the transaction, then the writer lock.
const writeSetup = `WITH t AS MATERIALIZED (SELECT set_config('lock_timeout', '5s', true))
SELECT pg_advisory_xact_lock(?, hashtext(current_schema())) FROM t`

// pgLockNotAvailable is the SQLSTATE of a wait that lock_timeout ended.
const pgLockNotAvailable = "55P03"

// ErrWriterLockTimeout is returned by Tx on Postgres when another process
// held the database's writer lock for the whole lock timeout (5 s).
var ErrWriterLockTimeout = errors.New("another process held the database's writer lock for 5 s")

// writerLockClass is the first half of the Postgres advisory lock every
// write transaction takes (an arbitrary constant, "cueM" in ASCII); the
// second is a hash of the schema, so MediaVault databases in different
// schemas of one Postgres database (the tests' do this) do not share it.
const writerLockClass int32 = 0x6375654d

// ErrNewerSchema is returned by Open for a database that a newer binary
// has migrated past this binary's newest migration. Migrations only go
// forward, so an older binary must not run on it: restore the backup taken
// before the upgrade instead.
var ErrNewerSchema = errors.New("database schema is newer than this binary")

// ErrForeignSchema is returned by Open for a database whose recorded
// migrations do not match this binary's (another build's migration under
// the same number, or a gap).
var ErrForeignSchema = errors.New("database schema does not match this binary's migrations")

type migration struct {
	version int
	name    string // file name, e.g. 0001_init.sql
	file    string // path in migrationFS
}

// migrations lists the embedded migrations in order, checking they are
// numbered 1, 2, ... without gaps.
func migrations(d Dialect) ([]migration, error) {
	dir := migrationDir(d)
	names, err := fs.Glob(migrationFS, dir+"/*.sql")
	if err != nil {
		return nil, err
	}
	sort.Strings(names)
	out := make([]migration, 0, len(names))
	for _, name := range names {
		base := strings.TrimPrefix(name, dir+"/")
		prefix, _, ok := strings.Cut(base, "_")
		version, convErr := strconv.Atoi(prefix)
		if !ok || convErr != nil || version != len(out)+1 {
			return nil, fmt.Errorf("db: migration %q: files must be numbered 0001_, 0002_, … without gaps", base)
		}
		out = append(out, migration{version: version, name: base, file: name})
	}
	return out, nil
}

// migrate applies the pending migrations up to upTo (0: all). Before it
// applies anything it checks the recorded history against the embedded
// one, so a database from a newer or a different build is refused
// untouched. Each step reads the history and applies the next migration in
// one write transaction, so concurrent openers of a fresh file (goroutines
// or processes) see each other's work instead of both applying 0001.
func migrate(ctx context.Context, d *sql.DB, upTo int) error {
	ms, err := migrations(DialectOf(d))
	if err != nil {
		return err
	}
	return applyMigrations(ctx, d, upTo, ms, migrationFS.ReadFile)
}

// applyMigrations is migrate over the migrations ms, whose bodies read
// returns by file; tests give it a migration the binary does not have.
func applyMigrations(ctx context.Context, d *sql.DB, upTo int, ms []migration, read func(file string) ([]byte, error)) error {
	dialect := DialectOf(d)
	create := `CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at INTEGER NOT NULL) STRICT`
	if dialect == Postgres {
		create = `CREATE TABLE IF NOT EXISTS schema_migrations (
		version BIGINT PRIMARY KEY, name TEXT COLLATE "C" NOT NULL, applied_at BIGINT NOT NULL)`
	}
	for {
		var applied *migration
		err := Tx(ctx, d, func(tx *sql.Tx) error {
			applied = nil
			if _, err := tx.ExecContext(ctx, create); err != nil {
				return fmt.Errorf("db: create schema_migrations: %w", err)
			}
			history, err := recorded(ctx, tx)
			if err != nil {
				return err
			}
			if err := verifyHistory(history, ms); err != nil {
				return err
			}
			current := len(history)
			if current >= len(ms) || (upTo > 0 && current >= upTo) {
				return nil
			}
			m := ms[current]
			body, err := read(m.file)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, string(body)); err != nil {
				if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == pgLockNotAvailable {
					// lock_timeout ended the wait (see writeSetup): another
					// session, typically a server of the previous release
					// still running, uses a table this step changes.
					return fmt.Errorf("db: apply %s: another session held a lock on a table it changes for 5 s (stop every other server on this database, then start again): %w", m.name, err)
				}
				return fmt.Errorf("db: apply %s: %w", m.name, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
				m.version, m.name, time.Now().UnixMilli()); err != nil {
				return fmt.Errorf("db: apply %s: %w", m.name, err)
			}
			applied = &m
			return nil
		})
		if err != nil {
			return err
		}
		if applied == nil {
			return nil
		}
	}
}

// verifyHistory compares the recorded migrations with the embedded ones.
func verifyHistory(applied, ms []migration) error {
	latest, current := len(ms), len(applied)
	if current > 0 && applied[current-1].version > latest {
		return fmt.Errorf("db: database is at schema version %d but this binary knows only %d; refusing to run an older binary (migrations only go forward: restore the backup taken before the upgrade, or run the newer release): %w",
			applied[current-1].version, latest, ErrNewerSchema)
	}
	for i, a := range applied {
		if a.version != i+1 {
			return fmt.Errorf("db: database records migration %d where %d was expected: %w", a.version, i+1, ErrForeignSchema)
		}
		if a.name != ms[i].name {
			return fmt.Errorf("db: database records migration %d as %q but this binary has %q: %w", a.version, a.name, ms[i].name, ErrForeignSchema)
		}
	}
	return nil
}

// recorded reads schema_migrations in version order.
func recorded(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}) ([]migration, error) {
	rows, err := q.QueryContext(ctx, `SELECT version, name FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, fmt.Errorf("db: read schema version: %w", err)
	}
	defer rows.Close()
	var out []migration
	for rows.Next() {
		var m migration
		if err := rows.Scan(&m.version, &m.name); err != nil {
			return nil, fmt.Errorf("db: read schema version: %w", err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("db: read schema version: %w", err)
	}
	return out, nil
}
