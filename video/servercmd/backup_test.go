package servercmd

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// helperEnv makes the test binary act as MediaVault: TestMain runs the
// command line after "--" and exits, so a test can run the real
// subcommand in a process of its own.
const helperEnv = "MEDIAVAULT_TEST_AS_VIDEO"

func TestMain(m *testing.M) {
	if os.Getenv(helperEnv) == "1" {
		args := os.Args
		for i, a := range args {
			if a == "--" {
				args = args[i+1:]
				break
			}
		}
		os.Exit(run(args, os.Getenv, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// videoProcess runs `mediavault-video args...` as a separate process with env
// as its whole environment.
func videoProcess(ctx context.Context, env []string, args ...string) (stdout, stderr string, code int, err error) {
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^$", "--"}, args...)...)
	cmd.Env = append([]string{helperEnv + "=1"}, env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return o.String(), e.String(), ee.ExitCode(), nil
	}
	return o.String(), e.String(), 0, err
}

func runCmd(env map[string]string, args ...string) (string, string, int) {
	var o, e bytes.Buffer
	code := run(args, func(k string) string { return env[k] }, &o, &e)
	return o.String(), e.String(), code
}

func addPair(ctx context.Context, d *sql.DB) error {
	return db.Tx(ctx, d, func(tx *sql.Tx) error {
		id := db.NewID()
		if _, err := tx.ExecContext(ctx, `INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES (?, ?, 'movies', 1, 1)`, id, id); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO library_folders (id, library_id, root, path) VALUES (?, ?, 'films', ?)`, db.NewID(), id, id)
		return err
	})
}

var backupOut = regexp.MustCompile(`^backup: (/\S+/mediavault-[0-9]{8}T[0-9]{6}Z\.db) \(\d+ bytes, schema version (\d+), integrity ok\); url-signing key copied to \S+; pruned (\d+)\n$`)

// TestBackupProcessBesideServer is the deployment's case: the server's
// connection pool keeps writing in this process while `mediavault-video backup`
// runs in another process on the same data directory (the CronJob's pod
// beside the server's). Each backup must be a verified, consistent
// snapshot, the writers must not fail, and retention must hold.
func TestBackupProcessBesideServer(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: starts processes")
	}
	ctx := context.Background()
	data, out := t.TempDir(), t.TempDir()
	// The server's own open, as `mediavault-video serve` does it (WAL mode).
	d, err := db.Open(ctx, filepath.Join(data, "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if err := os.WriteFile(filepath.Join(data, "url-signing.key"), bytes.Repeat([]byte("k"), 32), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2000 {
		if err := addPair(ctx, d); err != nil {
			t.Fatal(err)
		}
	}

	var (
		stop    atomic.Bool
		wg      sync.WaitGroup
		commits atomic.Int64
		errc    = make(chan error, 2)
	)
	for range 2 {
		wg.Go(func() {
			for !stop.Load() {
				if err := addPair(ctx, d); err != nil {
					errc <- err
					return
				}
				commits.Add(1)
				time.Sleep(2 * time.Millisecond)
			}
		})
	}
	// Settings the backup does not use, including a secret file that is not
	// mounted in the backup's pod, must not stop it.
	env := []string{
		"MEDIAVAULT_DATA_DIR=" + data,
		"MEDIAVAULT_OIDC_ISSUER=https://id.example.com",
		"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE=/nonexistent/secret",
		"MEDIAVAULT_MEDIA_ROOTS=films=/nonexistent/films",
	}
	var backups []string
	for i := range 4 {
		before := commits.Load()
		stdout, stderr, code, err := videoProcess(ctx, env, "backup", "--out", out, "--keep", "3")
		if err != nil || code != 0 {
			stop.Store(true)
			wg.Wait()
			t.Fatalf("backup %d: exit %d, %v\nstdout: %s\nstderr: %s", i, code, err, stdout, stderr)
		}
		m := backupOut.FindStringSubmatch(stdout)
		if m == nil {
			t.Fatalf("backup %d output %q", i, stdout)
		}
		if m[2] != fmt.Sprint(db.HeadVersion()) {
			t.Errorf("schema version %s", m[2])
		}
		if n := pairs(t, m[1]); n < 2000+int(before) {
			t.Errorf("backup %d holds %d pairs; %d were committed before it started", i, n, 2000+before)
		}
		backups = append(backups, m[1])
		if i < 3 {
			// A new second, so the next backup gets a new name.
			time.Sleep(1100 * time.Millisecond)
		}
	}
	stop.Store(true)
	wg.Wait()
	close(errc)
	for err := range errc {
		t.Fatalf("server writer failed beside the backup process: %v", err)
	}
	if commits.Load() == 0 {
		t.Fatal("nothing was written during the backups")
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if len(names) != 6 { // three backups, three key copies
		t.Errorf("after --keep 3: %v", names)
	}
	if _, err := os.Stat(backups[0]); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("oldest backup %s not pruned", backups[0])
	}
	// The server still opens its database and goes on.
	if err := addPair(ctx, d); err != nil {
		t.Fatal(err)
	}
}

// pairs checks a backup's integrity and consistency and returns its row
// count.
func pairs(t *testing.T, path string) int {
	t.Helper()
	b, err := db.OpenReadOnly(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	var ok string
	var libs, folders int
	if err := b.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Fatalf("%s: integrity %q, %v", path, ok, err)
	}
	if err := b.QueryRow(`SELECT (SELECT count(*) FROM libraries), (SELECT count(*) FROM library_folders)`).Scan(&libs, &folders); err != nil {
		t.Fatal(err)
	}
	if libs != folders {
		t.Fatalf("%s: torn snapshot: %d libraries, %d folders", path, libs, folders)
	}
	return libs
}

func TestBackupCommandErrors(t *testing.T) {
	data, out := t.TempDir(), t.TempDir()
	for _, tc := range []struct {
		name string
		env  map[string]string
		args []string
		code int
		want string
	}{
		{"no out", map[string]string{"MEDIAVAULT_DATA_DIR": data}, []string{"backup"}, 2, "mediavault-video: backup: --out is required"},
		{"bad keep", map[string]string{"MEDIAVAULT_DATA_DIR": data}, []string{"backup", "--out", out, "--keep", "0"}, 2, "mediavault-video: backup: --keep 0: want 1 or more"},
		{"extra arg", map[string]string{"MEDIAVAULT_DATA_DIR": data}, []string{"backup", "--out", out, "x"}, 2, "mediavault-video: backup takes no arguments"},
		{"no data dir", map[string]string{}, []string{"backup", "--out", out}, 2, "mediavault-video: MEDIAVAULT_DATA_DIR: required"},
		{"relative data dir", map[string]string{"MEDIAVAULT_DATA_DIR": "data"}, []string{"backup", "--out", out}, 2, `mediavault-video: MEDIAVAULT_DATA_DIR: "data" is not an absolute path`},
		{"no database", map[string]string{"MEDIAVAULT_DATA_DIR": data}, []string{"backup", "--out", out}, 1, "mediavault-video: backup: no database at " + filepath.Join(data, "mediavault.db")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stdout, stderr, code := runCmd(tc.env, tc.args...)
			if code != tc.code || !strings.HasPrefix(stderr, tc.want) || stdout != "" {
				t.Errorf("exit %d stdout %q stderr %q; want exit %d, stderr starting %q", code, stdout, stderr, tc.code, tc.want)
			}
			if tc.code == 1 && strings.Count(stderr, "\n") != 1 {
				t.Errorf("want a one-line error, got %q", stderr)
			}
		})
	}
	if entries, _ := os.ReadDir(data); len(entries) != 0 {
		t.Errorf("failed backups changed the data directory: %d entries", len(entries))
	}
	if entries, _ := os.ReadDir(out); len(entries) != 0 {
		t.Errorf("failed backups left %d files", len(entries))
	}
}

func TestBackupKeyOutsideDataDir(t *testing.T) {
	ctx := context.Background()
	data, out, secrets := t.TempDir(), t.TempDir(), t.TempDir()
	d, err := db.Open(ctx, filepath.Join(data, "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	d.Close()
	keyPath := filepath.Join(secrets, "key")
	if err := os.WriteFile(keyPath, bytes.Repeat([]byte("s"), 40), 0o600); err != nil {
		t.Fatal(err)
	}
	// Also a stale generated key in the data directory: the configured key
	// is the one in use, so neither is copied.
	if err := os.WriteFile(filepath.Join(data, "url-signing.key"), bytes.Repeat([]byte("g"), 32), 0o600); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := runCmd(map[string]string{"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_URL_SIGNING_KEY_FILE": keyPath}, "backup", "--out", out)
	if code != 0 || !strings.Contains(stdout, "url-signing key is configured outside the data directory, not copied") {
		t.Fatalf("exit %d stdout %q stderr %q", code, stdout, stderr)
	}
	if strings.Contains(stdout+stderr, "sss") {
		t.Error("the key was printed")
	}
	entries, _ := os.ReadDir(out)
	if len(entries) != 1 || !strings.HasSuffix(entries[0].Name(), ".db") {
		t.Errorf("output %v", entries)
	}
}

// TestServeRefusesNewerSchema pins what the server does when started on a
// database a newer release has migrated (a rollback without restoring the
// backup): it exits 1 before listening, with one line saying why, and
// leaves the database as it was.
func TestServeRefusesNewerSchema(t *testing.T) {
	ctx := context.Background()
	data := t.TempDir()
	path := filepath.Join(data, "mediavault.db")
	d, err := db.Open(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	newer := db.HeadVersion() + 1
	if _, err := d.Exec(`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, 'from_a_newer_release.sql', 1)`, newer); err != nil {
		t.Fatal(err)
	}
	d.Close()
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	_, stderr, code := runCmd(map[string]string{
		"MEDIAVAULT_DATA_DIR":   data,
		"MEDIAVAULT_LISTEN":     "127.0.0.1:0",
		"MEDIAVAULT_LOG_FORMAT": "text",
	}, "serve")
	if code != 1 {
		t.Fatalf("exit %d, want 1; stderr:\n%s", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	last := lines[len(lines)-1]
	want := fmt.Sprintf("mediavault-video: open database: db: database is at schema version %d but this binary knows only %d; refusing to run an older binary", newer, db.HeadVersion())
	if !strings.HasPrefix(last, want) {
		t.Errorf("last line %q\nwant prefix %q", last, want)
	}
	if strings.Contains(stderr, "mediavault-video listening") {
		t.Error("the server listened")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("the database changed")
	}
}

func TestLoadBackupConfigKeyPlace(t *testing.T) {
	for _, tc := range []struct{ keyFile, want string }{
		{"", "url-signing.key"},
		{"/data/secrets/key.txt", "secrets/key.txt"},
		{"/elsewhere/key", ""},
		{"/data/../data2/key", ""},
		{"relative/key", ""},
	} {
		c, err := loadBackupConfig(func(k string) string {
			return map[string]string{"MEDIAVAULT_DATA_DIR": "/data", "MEDIAVAULT_URL_SIGNING_KEY_FILE": tc.keyFile}[k]
		})
		if err != nil || c.KeyFile != tc.want {
			t.Errorf("key file %q: copied as %q, %v; want %q", tc.keyFile, c.KeyFile, err, tc.want)
		}
	}
}
