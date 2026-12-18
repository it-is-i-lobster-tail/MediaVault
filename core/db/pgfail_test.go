package db

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// The tests in this file are about Postgres's own failure paths and
// connection settings; SQLite has none of them.
func postgresOnly(t *testing.T) {
	t.Helper()
	if TestPostgresURL() == "" {
		t.Skip(TestPostgresEnv + " not set: a test of Postgres behaviour")
	}
}

// countingConn counts the writes of a connection: pgx sends each
// statement's messages in one write and waits for the answer, so a write
// is a round trip. pgx's liveness ping is not counted (it pings a
// connection idle for over a second when the pool hands it out, which a
// loaded machine can make happen at any point).
type countingConn struct {
	net.Conn
	writes *atomic.Int64
}

func (c countingConn) Write(b []byte) (int, error) {
	if !bytes.Contains(b, []byte("-- ping")) {
		c.writes.Add(1)
	}
	return c.Conn.Write(b)
}

func TestPostgresWriteRoundTrips(t *testing.T) {
	postgresOnly(t)
	ctx := context.Background()
	dsn, drop, err := NewTestPostgresSchema(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer drop()
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	var writes atomic.Int64
	var dialer net.Dialer
	cfg.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := dialer.DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return countingConn{Conn: c, writes: &writes}, nil
	}
	d, err := openPGConnector(ctx, connectorFor(cfg, pgOptions{}), dsn, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	d.SetMaxOpenConns(1)
	empty := func(*sql.Tx) error { return nil }
	// The first write on the connection also prepares the setup statement.
	if err := Tx(ctx, d, empty); err != nil {
		t.Fatal(err)
	}
	before := writes.Load()
	if err := Tx(ctx, d, empty); err != nil {
		t.Fatal(err)
	}
	if n := writes.Load() - before; n != 3 {
		t.Errorf("an empty write took %d round trips, want 3 (begin, the timeout and the writer lock, commit)", n)
	}
}

func TestPostgresConnectionSettings(t *testing.T) {
	postgresOnly(t)
	ctx := context.Background()
	d, err := OpenTestPostgres(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	var idle string
	if err := d.QueryRowContext(ctx, `SHOW idle_in_transaction_session_timeout`).Scan(&idle); err != nil {
		t.Fatal(err)
	}
	if idle != "1min" {
		t.Errorf("idle_in_transaction_session_timeout = %q, want 1min", idle)
	}
	var lockTimeout, inside string
	if err := Tx(ctx, d, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SHOW lock_timeout`).Scan(&inside)
	}); err != nil {
		t.Fatal(err)
	}
	if err := d.QueryRowContext(ctx, `SHOW lock_timeout`).Scan(&lockTimeout); err != nil {
		t.Fatal(err)
	}
	if inside != "5s" || lockTimeout != "0" {
		t.Errorf("lock_timeout is %q in a write and %q after it, want 5s and 0 (set for the transaction only)", inside, lockTimeout)
	}
}

// secondHandle opens another handle on d's schema, with its own writer
// gate: another process, as far as d can tell.
func secondHandle(t *testing.T, ctx context.Context, d *sql.DB) *sql.DB {
	t.Helper()
	var schema string
	if err := d.QueryRowContext(ctx, `SELECT current_schema()`).Scan(&schema); err != nil {
		t.Fatal(err)
	}
	cfg, err := pgx.ParseConfig(TestPostgresURL())
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["search_path"] = schema
	o := sql.OpenDB(connectorFor(cfg, pgOptions{}))
	t.Cleanup(func() { o.Close() })
	return o
}

func TestPostgresWriterLockTimeout(t *testing.T) {
	postgresOnly(t)
	ctx := context.Background()
	d, err := OpenTestPostgres(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	other := secondHandle(t, ctx, d)
	hold, err := other.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hold.ExecContext(ctx, `SELECT pg_advisory_xact_lock(?, hashtext(current_schema()))`, writerLockClass); err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	err = Tx(ctx, d, func(*sql.Tx) error {
		t.Error("the write ran while another process held the writer lock")
		return nil
	})
	took := time.Since(began)
	if !errors.Is(err, ErrWriterLockTimeout) {
		t.Errorf("Tx with the writer lock held elsewhere = %v, want ErrWriterLockTimeout", err)
	}
	if took < 4*time.Second || took > 15*time.Second {
		t.Errorf("Tx gave up after %v, want about the 5 s lock timeout", took)
	}
	if err := hold.Rollback(); err != nil {
		t.Fatal(err)
	}
	if err := Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `CREATE TABLE after_timeout (k TEXT)`)
		return err
	}); err != nil {
		t.Errorf("the write after the lock was released: %v", err)
	}
}

func TestPostgresBackendEndedMidTransaction(t *testing.T) {
	postgresOnly(t)
	ctx := context.Background()
	d, err := OpenTestPostgres(ctx, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	other := secondHandle(t, ctx, d)
	if _, err := d.ExecContext(ctx, `CREATE TABLE w (k TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- Tx(ctx, d, func(tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, `INSERT INTO w (k) VALUES ('lost')`); err != nil {
				return err
			}
			var pid int64
			if err := tx.QueryRowContext(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
				return err
			}
			// Waits (up to 5 s) until the backend has exited.
			var ended bool
			if err := other.QueryRowContext(ctx, `SELECT pg_terminate_backend(CAST(? AS int4), 5000)`, pid).Scan(&ended); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO w (k) VALUES ('after')`)
			return err
		})
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("a write whose backend was ended committed")
		}
		t.Logf("the write whose backend was ended: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("a write whose backend was ended did not return")
	}
	if err := Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO w (k) VALUES ('next')`)
		return err
	}); err != nil {
		t.Fatalf("the write after a backend was ended: %v", err)
	}
	var keys []string
	rows, err := d.QueryContext(ctx, `SELECT k FROM w ORDER BY k`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	if len(keys) != 1 || keys[0] != "next" {
		t.Errorf("rows after the ended write = %v, want only next", keys)
	}
}
