package db

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
)

// TestPostgresEnv names the Postgres database the tests use instead of
// SQLite, as a postgres:// URL. Unset (the default), every test uses
// SQLite; set, OpenMemory, OpenTest and the end-to-end suite's server use
// a fresh schema of it each.
const TestPostgresEnv = "MEDIAVAULT_TEST_POSTGRES_URL"

// TestPostgresURL is the value of TestPostgresEnv.
func TestPostgresURL() string { return os.Getenv(TestPostgresEnv) }

// OpenTest opens a test database: a fresh Postgres schema when
// TestPostgresEnv is set, else the SQLite file at path (as Open). For
// tests that need a database but not SQLite in particular.
func OpenTest(ctx context.Context, path string) (*sql.DB, error) {
	if TestPostgresURL() != "" {
		return OpenTestPostgres(ctx, 0)
	}
	return Open(ctx, path)
}

// NewTestPostgresSchema creates an empty schema in the TestPostgresEnv
// database and returns a connection string that uses it and a function
// that drops it. For tests (the end-to-end suite gives the string to the
// server it starts).
func NewTestPostgresSchema(ctx context.Context) (dsn string, drop func(), err error) {
	base := TestPostgresURL()
	if base == "" {
		return "", nil, errors.New("db: " + TestPostgresEnv + " is not set")
	}
	return newPostgresSchema(ctx, base)
}

// newPostgresSchema is NewTestPostgresSchema in the database base names.
func newPostgresSchema(ctx context.Context, base string) (dsn string, drop func(), err error) {
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		return "", nil, errors.New("db: " + TestPostgresEnv + " must be a postgres:// URL")
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	schema := "cmtest_" + hex.EncodeToString(b[:])
	admin, err := sql.Open("pgx", base)
	if err != nil {
		return "", nil, err
	}
	defer admin.Close()
	// The schema name is made here from hex digits; it cannot be bound.
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA `+schema); err != nil {
		return "", nil, fmt.Errorf("db: create test schema: %w", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	drop = func() {
		a, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer a.Close()
		_, _ = a.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`)
	}
	return u.String(), drop, nil
}

// OpenTestPostgres opens a fresh schema of the TestPostgresEnv database,
// migrated to version upTo (0: the newest). Closing the handle drops the
// schema.
func OpenTestPostgres(ctx context.Context, upTo int) (*sql.DB, error) {
	dsn, drop, err := NewTestPostgresSchema(ctx)
	if err != nil {
		return nil, err
	}
	c, err := newPGConnector(dsn)
	if err != nil {
		drop()
		return nil, err
	}
	pc := c.(pgConnector)
	pc.onClose = drop
	d, err := openPGConnector(ctx, pc, dsn, upTo)
	if err != nil {
		drop()
		return nil, err
	}
	return d, nil
}

// Tables lists MediaVault's tables in d, sorted by name: on SQLite without
// its own tables, and on both without search_changes, the in-memory search
// indexes' change feed. Tests walk the schema with it.
func Tables(ctx context.Context, d *sql.DB) ([]string, error) {
	q := `SELECT name FROM pragma_table_list WHERE schema = 'main' AND type IN ('table', 'virtual')
  AND name NOT LIKE 'sqlite\_%' ESCAPE '\' AND name <> 'search_changes' ORDER BY name`
	if DialectOf(d) == Postgres {
		q = `SELECT table_name FROM information_schema.tables
WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'
  AND table_name <> 'search_changes' ORDER BY table_name`
	}
	rows, err := d.QueryContext(ctx, q)
	if err != nil {
		return nil, fmt.Errorf("db: list tables: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Sort(out) // one order whatever the collation
	return out, nil
}
