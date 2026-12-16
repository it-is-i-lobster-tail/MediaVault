package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
)

// Each serving replica pins its own PostgreSQL backend session. It never
// reacquires the lease after an interrupted connection or failed commit.
func (a *App) Fenced() <-chan struct{} { return a.fenced }
func (a *App) IsFenced() bool {
	select {
	case <-a.fenced:
		return true
	default:
		return false
	}
}

func initializePostgres(c Config, b Enrollment, mods []Module) error {
	if c.Storage.ActiveActive || c.Storage.Standby {
		return errors.New("PostgreSQL initialization requires exclusive storage settings")
	}
	if _, err := os.Lstat(filepath.Join(c.StateDir, "neptone.db")); !os.IsNotExist(err) {
		return errors.New("use a new PostgreSQL state directory")
	}
	ctx := context.Background()
	db, err := pgstore.Open(ctx, c.Storage, false, nil)
	if err != nil {
		return err
	}
	defer db.Close()
	return writeTx(ctx, db, func(tx *sql.Tx) error {
		if err := pgstore.Install(ctx, tx); err != nil {
			return err
		}
		if _, err := verifyPostgres(ctx, tx, mods); err != nil {
			return err
		}
		return bootstrap(tx, c, b)
	})
}

func verifyPostgres(ctx context.Context, q queryer, mods []Module) (int, error) {
	sets := migrationSets(mods)
	if e := validateSets(sets); e != nil {
		return 0, e
	}
	expected := map[string]string{}
	for _, set := range sets {
		for _, m := range set.Migrations {
			expected[fmt.Sprint(set.Module, "/", m.Version)] = m.Name
		}
	}
	rows, err := q.QueryContext(ctx, "SELECT module,version,name FROM schema_migrations")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	count := len(expected)
	for rows.Next() {
		var module, name string
		var version int
		if err := rows.Scan(&module, &version, &name); err != nil {
			return 0, err
		}
		k := fmt.Sprint(module, "/", version)
		if n, ok := expected[k]; !ok || n != name {
			return 0, fmt.Errorf("incompatible PostgreSQL migration %s", k)
		}
		delete(expected, k)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if len(expected) > 0 {
		return 0, errors.New("PostgreSQL requires offline schema upgrade")
	}
	return count, nil
}

func openPostgres(c Config, recovery bool, mods []Module) (*App, error) {
	if recovery && (c.Storage.ActiveActive || c.Storage.Standby) {
		return nil, errors.New("recovery requires exclusive PostgreSQL access")
	}
	ctx := context.Background()
	lock, err := acquire(c.StateDir)
	if err != nil {
		return nil, err
	}
	fenced := make(chan struct{})
	a := &App{C: c, Log: slog.Default(), Metrics: NewMetrics(), lock: lock, modules: mods, active: map[string]map[uint64]context.CancelFunc{}, scanFailure: map[string]string{}, seen: map[string]time.Time{}, fenced: fenced}
	fail := func(e error) (*App, error) { a.Close(); return nil, e }
	a.db, err = pgstore.Open(ctx, c.Storage, false, func() { close(fenced) })
	if err != nil {
		return fail(err)
	}
	if a.schema, err = verifyPostgres(ctx, a.db, mods); err != nil {
		return fail(err)
	}
	if recovery {
		return a, nil
	}
	if _, err := os.Lstat(filepath.Join(c.StateDir, "neptone.db")); err == nil || !os.IsNotExist(err) {
		return fail(errors.New("use an empty PostgreSQL state directory, keep the SQLite source fenced"))
	}
	if a.syncKey, err = serverKey(a.db, "sync_cursor"); err != nil {
		return fail(err)
	}
	for lib := range c.Libraries {
		var one int
		if err := a.db.QueryRowContext(ctx, "SELECT 1 FROM libraries WHERE id=?", lib).Scan(&one); err != nil {
			return fail(errors.New("unregistered configured library"))
		}
	}
	a.rd, err = pgstore.Open(ctx, c.Storage, true, nil)
	if err != nil {
		return fail(err)
	}
	for _, m := range mods {
		if err = m.Open(a); err != nil {
			return fail(err)
		}
	}
	a.Log.Info("database_opened", "engine", "postgresql", "schema", a.schema)
	return a, nil
}
