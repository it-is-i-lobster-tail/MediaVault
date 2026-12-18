// Package backup writes consistent copies of MediaVault's database beside a
// running server: SQLite's VACUUM INTO reads one snapshot inside a read
// transaction, which in WAL mode never blocks the server's writer and is
// never blocked by it. A Postgres database is copied the same way, from one
// repeatable-read snapshot (which blocks no writer either), into a SQLite
// file of the same schema version: every backup is a SQLite file, which
// `mediavault-video restore` loads into either database.
//
// A backup is a plain copy of whatever schema the database has: it runs no
// migration and changes nothing in the data directory. The output file
// name is generated here, never taken from input; the output directory is
// the operator's and every file in it is created, named, checked and
// removed through os.Root.
//
// SQLite alone writes and reads by path: VACUUM INTO and the verifying
// open name a file inside a private work directory that Run makes under a
// random name in the output directory. If the output directory is swapped
// for a link during the run, that path names no directory and SQLite
// fails rather than writing elsewhere; Run also checks before and after
// that the output path still names the directory it opened (through the
// same entry), and cleans up through os.Root. What remains: an output
// directory that is already a link (or swapped) when Run starts and stays
// so is indistinguishable from an operator's symlinked directory, so the
// backup goes to the link's target; and someone who can rename the output
// directory, read its listing and mirror the work directory's random name
// at the link's target within the run could still receive the copy there.
// Only the operator (and the backup's own user) should be able to write
// the output directory's parent.
package backup

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// DefaultKeep is how many backups Run keeps when Options.Keep is 0.
const DefaultKeep = 7

// Options says what to back up and where.
type Options struct {
	// DataDir is the server's data directory (absolute).
	DataDir string
	// Database is the database file's name in DataDir (SQLite).
	Database string
	// Postgres, when not empty, is the connection string of the Postgres
	// database to back up instead of the file Database names.
	Postgres string
	// PostgresOptions are passed to db.OpenPostgresExisting with Postgres
	// (the server's post-quantum TLS requirement).
	PostgresOptions []db.PostgresOption
	// KeyFile, when not empty, is the URL-signing key's name in DataDir: it
	// is copied beside the database backup if it exists.
	KeyFile string
	// OutDir is the existing directory the backup goes into (absolute).
	OutDir string
	// Keep is how many backups to keep in OutDir, this one included
	// (0 = DefaultKeep).
	Keep int
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// Result describes a finished backup.
type Result struct {
	// Path is the backup file.
	Path string
	// Size is its size in bytes.
	Size int64
	// SchemaVersion is the newest migration recorded in the backup.
	SchemaVersion int
	// KeyPath is the copy of the URL-signing key, or "" if none was copied.
	KeyPath string
	// Pruned lists the names removed from OutDir: older backups and key
	// copies by retention, and stale temp files of crashed runs.
	Pruned []string
	// Warnings are problems that did not fail the run (existing backups
	// with later times than this one, a stale temp that could not be
	// removed).
	Warnings []string
}

// File names: mediavault-<UTC time>.db and, beside it, the key copy. Only
// names matching this pattern are ever pruned.
const (
	stampLayout = "20060102T150405Z"
	prefix      = "mediavault-"
	dbSuffix    = ".db"
	keySuffix   = ".url-signing.key"
)

var ownName = regexp.MustCompile(`^mediavault-([0-9]{8}T[0-9]{6}Z)(\.db|\.url-signing\.key)$`)

// maxKeyFile bounds the key file read, as the server does.
const maxKeyFile = 64 << 10

// ErrExists is returned when a backup of the same name (the same second)
// is already in OutDir: Run never overwrites a file.
var ErrExists = errors.New("backup already exists")

// Run writes a backup of the database into OutDir, verifies it, copies the
// key, and prunes OutDir to Keep backups.
//
// The result is all or nothing: a run that returns an error leaves no file
// with a backup's name behind (a key copy that cannot be made takes the
// database copy of this run back out). The backup written by this run is
// never pruned by it, even when existing backups carry later times (a
// clock that stepped back); Result.Warnings says so.
func Run(ctx context.Context, o Options) (Result, error) {
	var res Result
	keep := o.Keep
	if keep == 0 {
		keep = DefaultKeep
	}
	switch {
	case keep < 1:
		return res, fmt.Errorf("keep %d: want 1 or more", o.Keep)
	case !filepath.IsAbs(o.DataDir):
		return res, fmt.Errorf("data directory %q is not absolute", o.DataDir)
	case !filepath.IsAbs(o.OutDir):
		return res, fmt.Errorf("output directory %q is not absolute", o.OutDir)
	case (o.Postgres == "" && (o.Database == "" || !filepath.IsLocal(o.Database))) || (o.KeyFile != "" && !filepath.IsLocal(o.KeyFile)):
		return res, errors.New("database and key file must be names inside the data directory")
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	outDir := filepath.Clean(o.OutDir)

	dataRoot, err := os.OpenRoot(o.DataDir)
	if err != nil {
		return res, fmt.Errorf("data directory: %w", err)
	}
	defer dataRoot.Close()
	if o.Postgres == "" {
		st, err := dataRoot.Stat(o.Database)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return res, fmt.Errorf("no database at %s", filepath.Join(o.DataDir, o.Database))
		case err != nil:
			return res, fmt.Errorf("database: %w", err)
		case !st.Mode().IsRegular():
			return res, fmt.Errorf("database %s is not a regular file", filepath.Join(o.DataDir, o.Database))
		}
	}

	outRoot, err := os.OpenRoot(outDir)
	if err != nil {
		return res, fmt.Errorf("output directory: %w", err)
	}
	defer outRoot.Close()
	// stable checks that outDir still names the directory opened as
	// outRoot, through the same entry (the directory itself, or the same
	// link: a link made anew has another identity, or at least another
	// time, even when it points at the same place). It runs before anything is written and
	// again before the backup takes its name: a directory swapped for a
	// link (or a link replaced) during the run fails it, and everything
	// written so far is removed through outRoot.
	entry, err := os.Lstat(outDir)
	if err != nil {
		return res, fmt.Errorf("output directory: %w", err)
	}
	stable := func() error {
		rs, err := outRoot.Stat(".")
		if err != nil {
			return fmt.Errorf("output directory: %w", err)
		}
		ps, err := os.Stat(outDir)
		if err != nil || !os.SameFile(rs, ps) {
			return fmt.Errorf("output directory %s was replaced during the run", outDir)
		}
		ls, err := os.Lstat(outDir)
		if err != nil || !os.SameFile(entry, ls) ||
			(entry.Mode()&fs.ModeSymlink != 0 && !entry.ModTime().Equal(ls.ModTime())) {
			return fmt.Errorf("output directory %s was replaced during the run", outDir)
		}
		return nil
	}
	if err := stable(); err != nil {
		return res, err
	}

	stamp := now().UTC().Format(stampLayout)
	name := prefix + stamp + dbSuffix
	keyName := prefix + stamp + keySuffix
	// Both names are checked before anything is written, so a name that is
	// taken (a backup of the same second, or a key copy an earlier crash
	// left at it) refuses the run without leaving a half.
	for _, n := range []string{name, keyName} {
		if _, err := outRoot.Lstat(n); err == nil {
			return res, fmt.Errorf("%s: %w; refusing to overwrite it", filepath.Join(outDir, n), ErrExists)
		}
	}
	// The key is read before the database is copied: a key that cannot be
	// read fails the run before it writes anything.
	var key []byte
	if o.KeyFile != "" {
		if key, err = readKey(dataRoot, o.KeyFile); err != nil {
			return res, fmt.Errorf("url signing key: %w", err)
		}
	}

	// SQLite writes and reads the copy by path, outside os.Root. The path
	// goes through a private directory made here under a random name, so if
	// the output directory is swapped for a link meanwhile, the path names
	// a directory that does not exist and SQLite fails instead of writing
	// elsewhere.
	work, err := createWorkDir(outRoot, name)
	if err != nil {
		return res, err
	}
	defer func() { _ = outRoot.RemoveAll(work) }()
	inner := path.Join(work, workDB)
	f, err := outRoot.OpenFile(inner, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return res, fmt.Errorf("create backup file: %w", err)
	}
	defer f.Close()
	innerPath := filepath.Join(outDir, work, workDB)

	if o.Postgres != "" {
		err = copyPostgres(ctx, o.Postgres, o.PostgresOptions, innerPath)
	} else {
		err = vacuumInto(ctx, filepath.Join(o.DataDir, o.Database), innerPath)
	}
	if err != nil {
		return res, err
	}
	// Make sure the path still named the file created above.
	if err := sameFile(outRoot, inner, f); err != nil {
		return res, fmt.Errorf("backup file %s %w", innerPath, err)
	}
	if err := f.Chmod(0o600); err != nil {
		return res, err
	}
	if err := f.Sync(); err != nil {
		return res, fmt.Errorf("sync backup: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		return res, err
	}
	res.Size = fi.Size()

	version, err := verify(ctx, innerPath)
	if err != nil {
		return res, err
	}
	if err := sameFile(outRoot, inner, f); err != nil {
		return res, fmt.Errorf("backup file %s %w", innerPath, err)
	}
	res.SchemaVersion = version

	var innerKey string
	if key != nil {
		innerKey = path.Join(work, workKey)
		if err := writeFile(outRoot, innerKey, key); err != nil {
			return res, fmt.Errorf("url signing key: %w", err)
		}
	}

	if err := stable(); err != nil {
		return res, err
	}
	if err := link(outRoot, inner, name); err != nil {
		return res, fmt.Errorf("%s: %w", filepath.Join(outDir, name), err)
	}
	if innerKey != "" {
		if err := link(outRoot, innerKey, keyName); err != nil {
			// All or nothing: take this run's database copy back out.
			if sameFile(outRoot, name, f) == nil {
				_ = outRoot.Remove(name)
			}
			return res, fmt.Errorf("url signing key %s: %w", filepath.Join(outDir, keyName), err)
		}
		res.KeyPath = filepath.Join(outDir, keyName)
	}
	res.Path = filepath.Join(outDir, name)
	if err := syncDir(outRoot); err != nil {
		return res, err
	}

	pruned, warnings, err := prune(outRoot, keep, stamp, time.Now())
	res.Pruned, res.Warnings = pruned, warnings
	if err != nil {
		return res, fmt.Errorf("prune: %w", err)
	}
	if len(pruned) > 0 {
		if err := syncDir(outRoot); err != nil {
			return res, err
		}
	}
	return res, nil
}

// Names inside a run's private work directory.
const (
	workDB  = "backup.db"
	workKey = "url-signing.key"
)

// staleAge is how old a temp file or work directory of this command must be
// before a run removes it as left behind by a crash.
const staleAge = 24 * time.Hour

// tmpName matches the temp files and work directories this command makes
// (and earlier versions made): hidden, never a backup's name.
var tmpName = regexp.MustCompile(`^\.mediavault-[0-9]{8}T[0-9]{6}Z(\.db|\.url-signing\.key)\.[0-9a-f]{16}\.tmp$`)

func tmpSuffix() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go 1.24+)
	return hex.EncodeToString(b[:])
}

// createWorkDir creates a new private directory beside final under a name
// no backup or prune pattern matches.
func createWorkDir(root *os.Root, final string) (string, error) {
	dir := "." + final + "." + tmpSuffix() + ".tmp"
	if err := root.Mkdir(dir, 0o700); err != nil {
		return "", fmt.Errorf("create work directory: %w", err)
	}
	// Explicitly, whatever the umask.
	if err := root.Chmod(dir, 0o700); err != nil {
		_ = root.Remove(dir)
		return "", err
	}
	return dir, nil
}

// sameFile checks that name in root is (still) the regular file f.
func sameFile(root *os.Root, name string, f *os.File) error {
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	li, err := root.Lstat(name)
	if err != nil || !li.Mode().IsRegular() || !os.SameFile(fi, li) {
		return errors.New("was replaced while it was written")
	}
	return nil
}

// vacuumInto copies the live database at src into the empty file dst. The
// statement text is fixed; dst is a bound parameter.
func vacuumInto(ctx context.Context, src, dst string) error {
	d, err := db.OpenExisting(ctx, src)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer d.Close()
	if _, err := d.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return fmt.Errorf("vacuum into backup: %w", err)
	}
	return d.Close()
}

// copyPostgres copies the Postgres database at dsn into the empty SQLite
// file dst, from one read-only repeatable-read snapshot, so the copy is
// consistent and no writer waits for it. The file gets the schema of the
// same version and every row (db.Copy, which compares the row counts), and
// is left in rollback-journal mode, as VACUUM INTO leaves its output.
func copyPostgres(ctx context.Context, dsn string, opts []db.PostgresOption, dst string) error {
	src, err := db.OpenPostgresExisting(ctx, dsn, opts...)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer src.Close()
	return db.Snapshot(ctx, src, func(tx *sql.Tx) error {
		version, err := db.SchemaVersionOf(ctx, tx, db.Postgres)
		switch {
		case err != nil:
			return fmt.Errorf("read schema version: %w", err)
		case version == 0:
			return errors.New("the postgres database has no schema_migrations table: not a MediaVault database")
		case version > db.HeadVersion():
			return fmt.Errorf("the postgres database is at schema version %d but this binary knows only %d: back it up with the release that migrated it", version, db.HeadVersion())
		}
		out, err := db.OpenAt(ctx, dst, version)
		if err != nil {
			return fmt.Errorf("create backup: %w", err)
		}
		defer out.Close()
		if _, err := db.Copy(ctx, tx, db.Postgres, out); err != nil {
			return fmt.Errorf("copy into backup: %w", err)
		}
		out.SetMaxOpenConns(1)
		if _, err := out.ExecContext(ctx, `PRAGMA journal_mode = DELETE`); err != nil {
			return fmt.Errorf("finish backup: %w", err)
		}
		return out.Close()
	})
}

// Verify checks a finished backup file as Run does (integrity check, a
// MediaVault schema) and returns its schema version. `mediavault-video restore` runs
// it before it loads a file.
func Verify(ctx context.Context, path string) (int, error) { return verify(ctx, path) }

// verify opens the finished file read-only and checks it.
func verify(ctx context.Context, path string) (int, error) {
	d, err := db.OpenReadOnly(ctx, path)
	if err != nil {
		return 0, fmt.Errorf("verify backup: %w", err)
	}
	defer d.Close()
	rows, err := d.QueryContext(ctx, `PRAGMA integrity_check`)
	if err != nil {
		return 0, fmt.Errorf("verify backup: %w", err)
	}
	var problems []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			rows.Close()
			return 0, fmt.Errorf("verify backup: %w", err)
		}
		if s != "ok" {
			problems = append(problems, s)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("verify backup: %w", err)
	}
	if len(problems) > 0 {
		if len(problems) > 3 {
			problems = append(problems[:3], "...")
		}
		return 0, fmt.Errorf("verify backup: integrity check failed: %s", strings.Join(problems, "; "))
	}
	v, err := db.SchemaVersion(ctx, d)
	if err != nil {
		return 0, fmt.Errorf("verify backup: %w", err)
	}
	if v == 0 {
		return 0, errors.New("verify backup: no schema_migrations table: not a MediaVault database")
	}
	return v, nil
}

// link gives tmp the name final without ever replacing a file of that
// name (a rename would).
func link(root *os.Root, tmp, final string) error {
	err := root.Link(tmp, final)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%w; refusing to overwrite it", ErrExists)
	}
	return err
}

// readKey reads the key file, if there is one (nil otherwise).
func readKey(src *os.Root, name string) ([]byte, error) {
	in, err := src.Open(name)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer in.Close()
	key, err := io.ReadAll(io.LimitReader(in, maxKeyFile+1))
	if err != nil {
		return nil, err
	}
	if len(key) > maxKeyFile {
		return nil, fmt.Errorf("%s is larger than 64 KiB", name)
	}
	if key == nil {
		key = []byte{}
	}
	return key, nil
}

// writeFile writes data to the new private file name.
func writeFile(root *os.Root, name string, data []byte) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return f.Close()
}

func syncDir(root *os.Root) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	if err := d.Sync(); err != nil {
		return fmt.Errorf("sync output directory: %w", err)
	}
	return nil
}

// prune keeps the newest keep backups (by the time in their names) and
// removes the older ones with their key copies. The backup of this run
// (own) is always kept: with backups of later times in the directory (the
// clock stepped back) nothing newer is removed for it, so the directory
// holds one more than keep, and a warning says so. Files whose names do
// not match ownName are never touched, except this command's own temp
// files and work directories older than staleAge (by modification time
// against wall, the real clock), which a crash left.
func prune(root *os.Root, keep int, own string, wall time.Time) (removed, warnings []string, err error) {
	d, err := root.Open(".")
	if err != nil {
		return nil, nil, err
	}
	entries, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return nil, nil, err
	}
	byStamp := map[string][]string{}
	var stamps []string
	var errs []error
	for _, e := range entries {
		if tmpName.MatchString(e.Name()) {
			switch gone, w := removeStale(root, e, wall); {
			case gone:
				removed = append(removed, e.Name())
			case w != "":
				warnings = append(warnings, w)
			}
			continue
		}
		m := ownName.FindStringSubmatch(e.Name())
		if m == nil || !e.Type().IsRegular() {
			continue
		}
		if m[2] == dbSuffix {
			stamps = append(stamps, m[1])
		}
		byStamp[m[1]] = append(byStamp[m[1]], e.Name())
	}
	// The stamp layout sorts in time order.
	slices.Sort(stamps)
	kept := map[string]bool{own: true}
	oldestKept := own
	for _, s := range stamps[max(0, len(stamps)-keep):] {
		kept[s] = true
		oldestKept = min(oldestKept, s)
	}
	if later := len(stamps) - 1 - slices.Index(stamps, own); slices.Contains(stamps, own) && later > 0 {
		warnings = append(warnings, fmt.Sprintf("%d existing backup(s) carry a later time than this one (newest %s): is the clock behind? This backup is kept regardless, so the directory may hold one more than the number to keep",
			later, stamps[len(stamps)-1]))
	}
	for stamp, names := range byStamp {
		// A key copy without its database is pruned once it is older than
		// every kept backup.
		if kept[stamp] || stamp >= oldestKept {
			continue
		}
		for _, n := range names {
			if err := root.Remove(n); err != nil {
				errs = append(errs, err)
				continue
			}
			removed = append(removed, n)
		}
	}
	slices.Sort(removed)
	return removed, warnings, errors.Join(errs...)
}

// removeStale removes e, one of this command's temp files or work
// directories, when it is older than staleAge. A failure is a warning, not
// an error: the backup itself is fine.
func removeStale(root *os.Root, e fs.DirEntry, wall time.Time) (gone bool, warning string) {
	info, err := e.Info()
	if err != nil || wall.Sub(info.ModTime()) <= staleAge {
		return false, ""
	}
	switch {
	case e.Type().IsRegular():
		err = root.Remove(e.Name())
	case e.IsDir():
		err = root.RemoveAll(e.Name())
	default:
		return false, ""
	}
	if err != nil {
		return false, fmt.Sprintf("could not remove stale temp %s: %v", e.Name(), err)
	}
	return true, ""
}
