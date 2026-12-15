package core_test

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/audio/core/coretest"
	"github.com/it-is-i-lobster-tail/mediavault/audio/pgstore"
	"github.com/it-is-i-lobster-tail/mediavault/audio/server"
)

// Run source preparation without the optional PostgreSQL build. The target
// has deliberately absent credentials: the last possible step is key validation.
func TestTransferSourceValidation(t *testing.T) {
	ctx := t.Context()
	f := coretest.New(t, server.Modules)
	c := f.Config
	c.StateDir = t.TempDir()
	c.Storage = pgstore.Config{Engine: "postgresql", Host: "localhost", Port: 5432, Database: "target", User: "reviewer", Key: c.StateDir + "/absent.key", Certificate: c.StateDir + "/absent.crt", RootCA: c.StateDir + "/ca.crt"}
	attempt := func() error { return core.TransferSQLite(ctx, c, f.Config.StateDir, server.Modules()...) }
	reject := func(reason string) {
		t.Helper()
		if err := attempt(); err == nil || !strings.Contains(err.Error(), reason) {
			t.Fatalf("expected %q, got %v", reason, err)
		}
	}
	reject("SQLite state lock")
	f.App.Close()
	reject("PostgreSQL key")
	path := filepath.Join(f.Config.StateDir, "neptone.db")
	db, err := sql.Open("sqlite", core.DSN(path, "rw"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	run := func(q string) {
		t.Helper()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	run("CREATE TABLE neptone_restore_required(marker INTEGER PRIMARY KEY)")
	if err := attempt(); !errors.Is(err, core.ErrRestoreRequired) {
		t.Fatalf("quarantine bypassed: %v", err)
	}
	run("DROP TABLE neptone_restore_required; CREATE TABLE unexpected(id INTEGER)")
	reject("inventory")
	run("DROP TABLE unexpected; PRAGMA foreign_keys=OFF; INSERT INTO grants VALUES('unregistered','demo')")
	reject("foreign key check")
	run("DELETE FROM grants; PRAGMA foreign_keys=ON; DROP TABLE creation_keys; DELETE FROM schema_migrations WHERE module='core' AND version=9")
	reject("PostgreSQL key")
	var count int
	if err := db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='creation_keys'").Scan(&count); err != nil || count != 0 {
		t.Fatalf("source upgrade persisted: %v, count %d", err, count)
	}
}
