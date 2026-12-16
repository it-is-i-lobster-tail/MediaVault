//go:build postgres18 && pg_integration

package contracttest

import (
	"context"
	"database/sql"
	"errors"
	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
	"github.com/it-is-i-lobster-tail/mediavault/audio/server"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	var seq atomic.Int32
	selectStorage = func(c *server.Config) {
		dir := os.Getenv("NEPTONE_TEST_PG_DIR")
		if dir == "" {
			panic("requires isolated PostgreSQL harness")
		}
		prefix := "neptone"
		if os.Getenv("NEPTONE_TEST_ACTIVE_ACTIVE") == "1" {
			prefix = "active"
		}
		c.Storage = pgstore.Config{Engine: "postgresql", Host: "localhost", Port: 5432, Database: prefix + strconv.Itoa(int(seq.Add(1))), User: "reviewer", RootCA: dir + "/ca.crt", Certificate: dir + "/reviewer.crt", Key: dir + "/reviewer.key"}
	}
}

// TestPostgresOwnership uses independent state directories and real
// connections to a single disposable primary. Lose the writer session
// without shutting down the original app, then verify a fresh owner.
func TestPostgresOwnership(t *testing.T) {
	f := startServer(t)
	c := f.cfg
	c.StateDir = t.TempDir()
	c.Storage.Standby = true
	ctx := t.Context()
	if other, err := server.Open(c); !errors.Is(err, pgstore.ErrInUse) {
		if other != nil {
			other.Close()
		}
		t.Fatalf("second owner: %v", err)
	}
	if _, err := f.app.Read().ExecContext(ctx, "DELETE FROM accounts WHERE false"); err == nil {
		t.Fatal("read pool accepted write")
	}
	var pid int
	must(t, f.app.Write(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT pg_backend_pid()").Scan(&pid)
	}))
	var stopped bool
	must(t, f.app.Read().QueryRowContext(ctx, "SELECT pg_terminate_backend(?,5000)", pid).Scan(&stopped))
	if !stopped {
		t.Fatal("test could not close the disposable writer session")
	}
	if f.app.Healthy(ctx) {
		t.Fatal("lost owner remained ready")
	}
	select {
	case <-f.app.Fenced():
	case <-time.After(2 * time.Second):
		t.Fatal("loss was not signaled")
	}
	if response := f.serve(f.operator, httptest.NewRequest("GET", "/v1/admin/status", nil)); response.Code != 503 {
		t.Fatalf("lost owner served request: %d", response.Code)
	}
	next, err := server.Open(c)
	must(t, err)
	defer next.Close()
	var audit int
	must(t, next.Write(ctx, func(tx *sql.Tx) error {
		return tx.QueryRow("SELECT count(*) FROM audit WHERE operation='bootstrap'").Scan(&audit)
	}))
	if audit != 1 {
		t.Fatalf("lost bootstrap history %d", audit)
	}
	if err := f.app.Write(ctx, func(*sql.Tx) error { t.Fatal("old owner entered a write transaction"); return nil }); err == nil {
		t.Fatal("lost writer reconnected")
	}
}

// Exercise the real pool, including cancellation, identity checks and
// TLS-backed reads after a connection has been discarded.
func TestPostgresPool(t *testing.T) {
	f := startServer(t)
	ctx := t.Context()
	rd := f.app.Read()
	sc := f.cfg.Storage
	if rd.Stats().MaxOpenConnections != 4 {
		t.Fatal("unbounded reader pool")
	}
	refuse := func(c pgstore.Config) {
		t.Helper()
		if db, err := pgstore.Open(ctx, c, true, nil); err == nil {
			db.Close()
			t.Fatal("accepted invalid PostgreSQL transport")
		}
	}
	bad := sc
	bad.Host = "127.0.0.1"
	refuse(bad)
	bad = sc
	bad.Certificate = sc.Certificate + ".missing"
	refuse(bad)
	bad = sc
	bad.RootCA = sc.Certificate
	refuse(bad)
	t.Run("no environment fallback", func(t *testing.T) { t.Setenv("PGSSLMODE", "prefer"); refuse(sc) })
	short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	if _, err := rd.ExecContext(short, "SELECT pg_sleep(5)"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("cancellation: %v", err)
	}
	must(t, rd.PingContext(ctx))
	write, stop := context.WithCancel(ctx)
	defer stop()
	err := f.app.Write(write, func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO libraries VALUES('cancelled')"); err != nil {
			return err
		}
		stop()
		return write.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled write: %v", err)
	}
	must(t, f.app.Write(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRow("SELECT count(*) FROM libraries WHERE id='cancelled'").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			t.Fatal("cancelled write was committed")
		}
		return nil
	}))
	if f.app.IsFenced() {
		t.Fatal("request cancellation lost writer ownership")
	}
}
