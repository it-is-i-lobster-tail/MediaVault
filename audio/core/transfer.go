package core

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
)

// TransferSQLite creates a new PostgreSQL catalog from a stopped installation.
// Both state locks are held through the PostgreSQL commit. We deliberately
// roll back the SQLite transaction even on success: pending upgrades are
// visible to the copy but never committed to the operator's fallback database.
func TransferSQLite(ctx context.Context, c Config, sourceDir string, mods ...Module) error {
	if !c.Storage.PostgreSQL() || c.Storage.Standby || c.Storage.ActiveActive || c.BootstrapFile != "" {
		return errors.New("transfer requires a PostgreSQL primary configuration without bootstrap credentials")
	}
	if !filepath.IsAbs(sourceDir) || filepath.Clean(sourceDir) != sourceDir || sourceDir == "/" || sourceDir == c.StateDir {
		return errors.New("use a distinct, absolute SQLite state directory")
	}
	if err := c.Storage.Validate(); err != nil {
		return err
	}
	sourceLock, err := acquire(sourceDir)
	if err != nil {
		return fmt.Errorf("SQLite state lock: %w", err)
	}
	defer sourceLock.Close()
	targetLock, err := acquire(c.StateDir)
	if err != nil {
		return fmt.Errorf("PostgreSQL state lock: %w", err)
	}
	defer targetLock.Close()
	if _, err = os.Lstat(filepath.Join(c.StateDir, "neptone.db")); !os.IsNotExist(err) {
		return errors.New("PostgreSQL state directory contains a SQLite database or cannot be checked")
	}
	path := filepath.Join(sourceDir, "neptone.db")
	if st, e := os.Lstat(path); e != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		return errors.New("expected a regular, established SQLite database")
	}
	db, err := sql.Open("sqlite", DSN(path, "rw")+"&_txlock=immediate")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	src, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("reserve SQLite writer: %w", err)
	}
	defer src.Rollback()
	if err = prepareTransfer(ctx, src, c, mods); err != nil {
		return err
	}
	target, err := pgstore.Open(ctx, c.Storage, false, nil)
	if err != nil {
		return err
	}
	defer target.Close()
	return writeTx(ctx, target, func(dst *sql.Tx) error {
		var used bool
		if err := dst.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname='neptone')
   OR EXISTS(SELECT 1 FROM pg_catalog.pg_class c JOIN pg_catalog.pg_namespace n ON n.oid=c.relnamespace
   WHERE n.nspname NOT LIKE 'pg\_%' AND n.nspname<>'information_schema')`).Scan(&used); err != nil {
			return err
		}
		if used {
			return errors.New("transfer requires a fresh, dedicated PostgreSQL database")
		}
		if err := pgstore.Install(ctx, dst); err != nil {
			return err
		}
		if _, err := verifyPostgres(ctx, dst, mods); err != nil {
			return err
		}
		if err := copyCatalog(ctx, src, dst, true); err != nil {
			return err
		}
		_, err := verifyPostgres(ctx, dst, mods)
		return err
	})
}

func prepareTransfer(ctx context.Context, src *sql.Tx, c Config, mods []Module) error {
	var quarantined bool
	if err := src.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='neptone_restore_required')").Scan(&quarantined); err != nil {
		return err
	}
	if quarantined {
		return ErrRestoreRequired
	}
	state, err := readMigrationState(ctx, src)
	if err != nil || state.fresh {
		return errors.New("missing or incompatible established SQLite database")
	}
	sets := migrationSets(mods)
	if err := validateSets(sets); err != nil {
		return err
	}
	if err := migrateTx(ctx, src, sets, func(string, Migration) {}); err != nil {
		return err
	}
	// The two engines share a logical migration ledger.
	if _, err := verifyPostgres(ctx, src, mods); err != nil {
		return err
	}
	if err := checkTransferSQLite(ctx, src); err != nil {
		return err
	}
	for library := range c.Libraries {
		var one int
		if err := src.QueryRowContext(ctx, "SELECT 1 FROM libraries WHERE id=?", library).Scan(&one); err != nil {
			return errors.New("configured library missing from SQLite source")
		}
	}
	return nil
}

func checkTransferSQLite(ctx context.Context, tx *sql.Tx) error {
	var result string
	if err := tx.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil || result != "ok" {
		return errors.New("SQLite integrity check failed")
	}
	var invalid bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)").Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return errors.New("SQLite foreign key check failed")
	}
	return checkTables(ctx, tx, false)
}

// databaseSnapshot writes into Backup's private staging directory. The caller
// quarantines and checks the standalone SQLite file, gathers module files,
// fsyncs and publishes the snapshot only after this method succeeds.
func (a *App) databaseSnapshot(ctx context.Context, path string) error {
	if !a.C.Storage.PostgreSQL() {
		_, err := a.db.ExecContext(ctx, "VACUUM INTO ?", path)
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	db, err := sql.Open("sqlite", DSN(path, "rw"))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	if _, err = Migrate(ctx, db, migrationSets(a.modules), nil); err != nil {
		return err
	}
	// pgstore begins read-only transactions at REPEATABLE READ. Use the
	// reader pool to leave the writer lease available throughout the copy.
	src, err := a.rd.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer src.Rollback()
	if _, err = verifyPostgres(ctx, src, a.modules); err != nil {
		return err
	}
	if err = writeTx(ctx, db, func(dst *sql.Tx) error {
		if err := copyCatalog(ctx, src, dst, false); err != nil {
			return err
		}
		return checkTransferSQLite(ctx, dst)
	}); err != nil {
		return err
	}
	return src.Commit()
}
