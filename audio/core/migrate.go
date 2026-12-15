package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Migration is one forward-only schema step, recorded in schema_migrations
// as (module, version). All pending steps run in one transaction.
type Migration struct {
	Version int    // contiguous from 1 within a module
	Name    string // short description, recorded
	SQL     string // executed first, may hold several statements
	// Func runs after SQL in the same transaction, for data changes.
	Func func(ctx context.Context, tx *sql.Tx) error
	// Legacy marks a step whose tables already exist in pre-framework
	// databases with PRAGMA user_version >= Legacy (1 or 2). Such steps are
	// recorded without running when an established database is adopted.
	Legacy int
}

// MigrationSet is the ordered migrations of one owner.
type MigrationSet struct {
	Module     string
	Migrations []Migration
}

// Module name under which core's own migrations are recorded.
const CoreModule = "core"

const migrationTable = `CREATE TABLE schema_migrations(module TEXT NOT NULL,version INTEGER NOT NULL,name TEXT NOT NULL,applied_ns INTEGER NOT NULL,PRIMARY KEY(module,version))`

// Migrations are core's own: accounts, devices, grants, audit and the
// media-neutral scan bookkeeping shared by manifest importers.
func Migrations() []Migration {
	return []Migration{{Version: 1, Name: "baseline", Legacy: 1, SQL: `
CREATE TABLE accounts(id TEXT PRIMARY KEY, role TEXT NOT NULL CHECK(role IN ('listener','operator')));
CREATE TABLE devices(id TEXT PRIMARY KEY, uri TEXT NOT NULL, fingerprint TEXT NOT NULL, account_id TEXT NOT NULL REFERENCES accounts, active INTEGER NOT NULL DEFAULT 1, UNIQUE(uri,fingerprint));
CREATE UNIQUE INDEX unique_device_fingerprint ON devices(fingerprint);
CREATE TABLE libraries(id TEXT PRIMARY KEY);
CREATE TABLE grants(account_id TEXT REFERENCES accounts,library_id TEXT REFERENCES libraries,PRIMARY KEY(account_id,library_id));
CREATE TABLE scans(library_id TEXT PRIMARY KEY REFERENCES libraries,generation INTEGER NOT NULL,digest TEXT NOT NULL,accepted_ns INTEGER NOT NULL,files INTEGER NOT NULL,errors INTEGER NOT NULL);
CREATE TABLE audit(id TEXT PRIMARY KEY,actor TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,created INTEGER NOT NULL);
CREATE TABLE removal_approvals(library_id TEXT PRIMARY KEY REFERENCES libraries,digest TEXT NOT NULL);
`}, {Version: 2, Name: "scan media kind", SQL: `
ALTER TABLE scans ADD COLUMN media_kind TEXT NOT NULL DEFAULT 'audiobook' CHECK(media_kind IN ('audiobook','music'));
`}, {Version: 3, Name: "accounts, device state and enrollments", SQL: EnrollmentSchema}, {Version: 4, Name: "idempotency keys", SQL: `
CREATE TABLE idempotency(account_id TEXT NOT NULL REFERENCES accounts,key TEXT NOT NULL,fingerprint TEXT NOT NULL,status INTEGER NOT NULL,etag TEXT NOT NULL,location TEXT NOT NULL,content_type TEXT NOT NULL,body BLOB NOT NULL,created_ns INTEGER NOT NULL,PRIMARY KEY(account_id,key));
CREATE INDEX idempotency_by_age ON idempotency(created_ns);
`}, {Version: 5, Name: "pending renewal chain and enrollment misses", SQL: EnrollmentSchemaV4}, {Version: 6, Name: "audit paging index and console session", SQL: `
ALTER TABLE audit ADD COLUMN session TEXT NOT NULL DEFAULT '';
CREATE INDEX audit_by_time ON audit(created DESC, id DESC);
`}, {Version: 7, Name: "retired device keys", SQL: RetiredKeysSchema}, {Version: 8, Name: "server keys", SQL: `
CREATE TABLE server_keys(name TEXT PRIMARY KEY,key BLOB NOT NULL,created_ns INTEGER NOT NULL);
`}, {Version: 9, Name: "permanent creation identities", SQL: `
CREATE TABLE creation_keys(account_id TEXT NOT NULL REFERENCES accounts,key TEXT NOT NULL,fingerprint TEXT NOT NULL,module TEXT NOT NULL,object_id TEXT NOT NULL,PRIMARY KEY(account_id,key));
`}}
}

type migrationState struct {
	applied map[string]map[int]bool
	legacy  int // user_version of an unadopted pre-framework database, else 0
	fresh   bool
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func readMigrationState(ctx context.Context, db queryer) (s migrationState, e error) {
	s.applied = map[string]map[int]bool{}
	var tables, version int
	if e = db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE name='schema_migrations'").Scan(&tables); e != nil {
		return
	}
	if tables == 0 {
		if e = db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); e != nil {
			return
		}
		var objects int
		if e = db.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master").Scan(&objects); e != nil {
			return
		}
		switch {
		case version == 0 && objects == 0:
			s.fresh = true
		case version == 1 || version == 2:
			s.legacy = version
		default:
			e = errors.New("missing or incompatible established database")
		}
		return
	}
	rows, e := db.QueryContext(ctx, "SELECT module,version FROM schema_migrations")
	if e != nil {
		return
	}
	defer rows.Close()
	for rows.Next() {
		var m string
		var v int
		if e = rows.Scan(&m, &v); e != nil {
			return
		}
		if s.applied[m] == nil {
			s.applied[m] = map[int]bool{}
		}
		s.applied[m][v] = true
	}
	e = rows.Err()
	return
}

func validateSets(sets []MigrationSet) error {
	seen := map[string]bool{}
	for _, set := range sets {
		if set.Module == "" || seen[set.Module] {
			return fmt.Errorf("duplicate or empty migration owner %q", set.Module)
		}
		seen[set.Module] = true
		for i, m := range set.Migrations {
			if m.Version != i+1 || (m.SQL == "" && m.Func == nil) || m.Legacy < 0 || m.Legacy > 2 {
				return fmt.Errorf("%s migration %d is out of order or empty", set.Module, i+1)
			}
		}
	}
	return nil
}

// pending lists migrations not yet applied, adopting legacy steps first.
func pendingMigrations(s migrationState, sets []MigrationSet) (n int, e error) {
	known := map[string]int{}
	for _, set := range sets {
		known[set.Module] = len(set.Migrations)
		for _, m := range set.Migrations {
			if !s.applied[set.Module][m.Version] && !(s.legacy > 0 && m.Legacy > 0 && m.Legacy <= s.legacy) {
				n++
			}
		}
	}
	for mod, vs := range s.applied {
		for v := range vs {
			if v > known[mod] {
				return 0, fmt.Errorf("database has %s migration %d unknown to this binary", mod, v)
			}
		}
	}
	return n, nil
}

// Migrate brings db to the latest schema of sets in one transaction: it
// adopts a pre-framework database (user_version 1 or 2) by recording its
// existing steps, then applies every pending migration. A failure leaves the
// database exactly as it was, so an adopted legacy database never ends up
// half-migrated at a user_version older binaries still accept. PRAGMA
// user_version equals the number of recorded migrations, which older
// binaries (accepting only 1 or 2) refuse. It returns the applied count.
func Migrate(ctx context.Context, db *sql.DB, sets []MigrationSet, log func(module string, m Migration)) (int, error) {
	if e := validateSets(sets); e != nil {
		return 0, e
	}
	type step struct {
		module string
		m      Migration
	}
	var done []step
	e := writeTx(ctx, db, func(tx *sql.Tx) error {
		done = nil
		return migrateTx(ctx, tx, sets, func(mod string, m Migration) { done = append(done, step{mod, m}) })
	})
	if e != nil {
		return 0, e
	}
	if log != nil {
		for _, d := range done {
			log(d.module, d.m)
		}
	}
	return len(done), nil
}

// migrateTx is Migrate inside the caller's transaction (Initialize also adds
// the bootstrap rows to it). applied is called for each migration run.
func migrateTx(ctx context.Context, tx *sql.Tx, sets []MigrationSet, applied func(string, Migration)) error {
	s, e := readMigrationState(ctx, tx)
	if e != nil {
		return e
	}
	if _, e = pendingMigrations(s, sets); e != nil {
		return e
	}
	now := time.Now().UnixNano()
	if s.fresh || s.legacy > 0 {
		if _, e := tx.ExecContext(ctx, migrationTable); e != nil {
			return e
		}
		for _, set := range sets {
			for _, m := range set.Migrations {
				if s.legacy > 0 && m.Legacy > 0 && m.Legacy <= s.legacy {
					if _, e := tx.ExecContext(ctx, "INSERT INTO schema_migrations VALUES(?,?,?,?)", set.Module, m.Version, m.Name, now); e != nil {
						return e
					}
					if s.applied[set.Module] == nil {
						s.applied[set.Module] = map[int]bool{}
					}
					s.applied[set.Module][m.Version] = true
				}
			}
		}
	}
	for _, set := range sets {
		for _, m := range set.Migrations {
			if s.applied[set.Module][m.Version] {
				continue
			}
			e := func() error {
				if m.SQL != "" {
					if _, e := tx.ExecContext(ctx, m.SQL); e != nil {
						return e
					}
				}
				if m.Func != nil {
					if e := m.Func(ctx, tx); e != nil {
						return e
					}
				}
				_, e := tx.ExecContext(ctx, "INSERT INTO schema_migrations VALUES(?,?,?,?)", set.Module, m.Version, m.Name, time.Now().UnixNano())
				return e
			}()
			if e != nil {
				return fmt.Errorf("%s migration %d (%s): %w", set.Module, m.Version, m.Name, e)
			}
			applied(set.Module, m)
		}
	}
	return setUserVersion(ctx, tx)
}

func setUserVersion(ctx context.Context, tx *sql.Tx) error {
	var n int
	if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM schema_migrations").Scan(&n); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version=%d", n))
	return e
}

func writeTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error {
	tx, e := db.BeginTx(ctx, nil)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	if e = fn(tx); e != nil {
		return e
	}
	return tx.Commit()
}
