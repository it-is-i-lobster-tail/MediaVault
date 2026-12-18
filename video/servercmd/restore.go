package servercmd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/backup"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/server"
)

const restoreLine = "restore --from FILE"

// restoreCmd loads a backup (a SQLite file written by `mediavault-video backup`,
// from either database) into the configured database, then migrates it to
// this binary's schema. The target must be empty: a SQLite file that does
// not exist yet, or a Postgres database without MediaVault's tables (or with
// them all empty at the backup's schema version, as a failed restore
// leaves them). Nothing is ever overwritten. Run it with the server
// stopped.
func restoreCmd(args []string, getenv func(string) string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("restore", flag.ContinueOnError)
	fs.SetOutput(stderr)
	from := fs.String("from", "", "backup file to load (required)")
	if err := parseFlags(fs, args, restoreLine); err != nil {
		return err
	}
	switch {
	case fs.NArg() > 0:
		return usageError{msg: "restore takes no arguments; usage: " + prog + " " + restoreLine}
	case *from == "":
		return usageError{msg: "restore: --from is required; usage: " + prog + " " + restoreLine}
	}
	src, err := filepath.Abs(*from)
	if err != nil {
		return usageError{msg: fmt.Sprintf("restore: --from %q: %v", *from, err)}
	}
	server.RestrictUmask()
	cfg, err := loadBackupConfig(getenv)
	if err != nil {
		return configError{err}
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()

	version, err := backup.Verify(ctx, src)
	if err != nil {
		return fmt.Errorf("restore: %s: %w", src, err)
	}
	if version > db.HeadVersion() {
		return fmt.Errorf("restore: %s is at schema version %d but this binary knows only %d: restore it with a newer release", src, version, db.HeadVersion())
	}
	in, err := db.OpenReadOnly(ctx, src)
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	defer in.Close()

	target, err := openRestoreTarget(ctx, cfg, version)
	if err != nil {
		return fmt.Errorf("restore: %w", err)
	}
	res, err := db.Copy(ctx, in, db.SQLite, target.db)
	target.db.Close()
	if err != nil {
		return fmt.Errorf("restore: %w (nothing was copied; the target keeps only an empty schema, which a new restore may use)", err)
	}
	// Bring the restored database to this binary's schema, as the server
	// would at its start.
	head, err := migrateRestored(ctx, cfg)
	if err != nil {
		return fmt.Errorf("restore: the rows are in, but migrating them failed: %w", err)
	}
	fmt.Fprintf(stdout, "restore: loaded %d rows from %s (schema version %d) into %s, now at schema version %d; %s\n",
		res.Total(), src, version, target.name, head, restoreKey(cfg, src))
	return nil
}

type restoreTarget struct {
	db   *sql.DB
	name string
}

// openRestoreTarget opens the configured database at the backup's schema
// version, refusing one that holds anything (or another schema version)
// before it changes a thing.
func openRestoreTarget(ctx context.Context, cfg backupConfig, version int) (restoreTarget, error) {
	if cfg.Database.Kind == config.DatabasePostgres {
		dsn := cfg.Database.PostgresURL.Reveal()
		probe, err := db.OpenPostgresExisting(ctx, dsn, server.PGOptions(cfg.Database)...)
		if err != nil {
			return restoreTarget{}, err
		}
		v, err := db.SchemaVersion(ctx, probe)
		probe.Close()
		if err != nil {
			return restoreTarget{}, err
		}
		if v != 0 && v != version {
			return restoreTarget{}, fmt.Errorf("the postgres database already holds MediaVault's schema (version %d); restore loads only into an empty database", v)
		}
		d, err := db.OpenPostgresAt(ctx, dsn, version, server.PGOptions(cfg.Database)...)
		return restoreTarget{db: d, name: "the postgres database"}, err
	}
	path := config.Server{DataDir: cfg.DataDir}.DBPath()
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return restoreTarget{}, fmt.Errorf("MEDIAVAULT_DATA_DIR: %w", err)
	}
	switch st, err := os.Lstat(path); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return restoreTarget{}, err
	case !st.Mode().IsRegular():
		return restoreTarget{}, fmt.Errorf("%s is not a regular file", path)
	default:
		probe, err := db.OpenExisting(ctx, path)
		if err != nil {
			return restoreTarget{}, fmt.Errorf("%s exists and is not a database; move it away first: %w", path, err)
		}
		v, err := db.SchemaVersion(ctx, probe)
		probe.Close()
		if err != nil {
			return restoreTarget{}, err
		}
		if v != version {
			return restoreTarget{}, fmt.Errorf("%s already exists (schema version %d); restore loads only into a new file: move it away first", path, v)
		}
	}
	d, err := db.OpenAt(ctx, path, version)
	return restoreTarget{db: d, name: path}, err
}

// migrateRestored opens the restored database normally, which applies the
// migrations this binary has beyond the backup's, and returns its version.
func migrateRestored(ctx context.Context, cfg backupConfig) (int, error) {
	var d *sql.DB
	var err error
	if cfg.Database.Kind == config.DatabasePostgres {
		d, err = db.OpenPostgres(ctx, cfg.Database.PostgresURL.Reveal(), server.PGOptions(cfg.Database)...)
	} else {
		d, err = db.Open(ctx, config.Server{DataDir: cfg.DataDir}.DBPath())
	}
	if err != nil {
		return 0, err
	}
	defer d.Close()
	return db.SchemaVersion(ctx, d)
}

// restoreKey puts the backup's copy of the generated URL-signing key
// (mediavault-<time>.url-signing.key beside the file) into the data
// directory when the data directory has none, and says what it did. The
// key only signs play-session URLs, which live 24 hours: without it the
// server makes a new one and only URLs handed out before the backup stop
// working.
func restoreKey(cfg backupConfig, src string) string {
	if cfg.KeyFile == "" {
		return "the url-signing key is configured outside the data directory, not restored"
	}
	keyCopy := strings.TrimSuffix(src, ".db") + ".url-signing.key"
	key, err := os.ReadFile(keyCopy)
	if err != nil {
		return "no url-signing key copy beside the backup"
	}
	root, err := os.OpenRoot(cfg.DataDir)
	if err != nil {
		return fmt.Sprintf("url-signing key not restored: %v", err)
	}
	defer root.Close()
	if cur, err := root.ReadFile(cfg.KeyFile); err == nil {
		if bytes.Equal(cur, key) {
			return "url-signing key already in place"
		}
		return "kept the url-signing key already in the data directory"
	}
	f, err := root.OpenFile(cfg.KeyFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Sprintf("url-signing key not restored: %v", err)
	}
	_, werr := f.Write(key)
	cerr := f.Close()
	if werr != nil || cerr != nil {
		return fmt.Sprintf("url-signing key not restored: %v", errors.Join(werr, cerr))
	}
	return "url-signing key restored to " + filepath.Join(cfg.DataDir, cfg.KeyFile)
}
