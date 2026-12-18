package servercmd

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

const x5Secret = "ZZ-SUPER-SECRET-KEY-MATERIAL-ZZ-0123456789"

func x5Data(t *testing.T, rows int) string {
	t.Helper()
	ctx := context.Background()
	data := t.TempDir()
	d, err := db.Open(ctx, filepath.Join(data, "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for range rows {
		if err := addPair(ctx, d); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(data, "url-signing.key"), []byte(x5Secret), 0o600); err != nil {
		t.Fatal(err)
	}
	return data
}

func x5Dbs(t *testing.T, dir string) []string {
	t.Helper()
	es, _ := os.ReadDir(dir)
	var n []string
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".db") {
			n = append(n, e.Name())
		}
	}
	return n
}

func TestX5BackupFlags(t *testing.T) {
	data := x5Data(t, 1)
	env := map[string]string{"MEDIAVAULT_DATA_DIR": data}
	for _, tc := range []struct {
		name string
		args func(out string) []string
		code int
	}{
		{"keep not a number", func(o string) []string { return []string{"backup", "--out", o, "--keep", "abc"} }, 2},
		{"keep overflow", func(o string) []string { return []string{"backup", "--out", o, "--keep", "99999999999999999999"} }, 2},
		{"keep negative", func(o string) []string { return []string{"backup", "--out", o, "--keep", "-3"} }, 2},
		{"keep zero", func(o string) []string { return []string{"backup", "--out", o, "--keep=0"} }, 2},
		{"keep empty", func(o string) []string { return []string{"backup", "--out", o, "--keep="} }, 2},
		{"out missing value", func(o string) []string { return []string{"backup", "--out"} }, 2},
		{"out empty", func(o string) []string { return []string{"backup", "--out", ""} }, 2},
		{"unknown flag", func(o string) []string { return []string{"backup", "--out", o, "--force"} }, 2},
		{"positional", func(o string) []string { return []string{"backup", o} }, 2},
		{"duplicate out, the last wins", func(o string) []string { return []string{"backup", "--out", "/nonexistent-x5", "--out", o} }, 0},
		{"single dash", func(o string) []string { return []string{"backup", "-out", o, "-keep", "2"} }, 0},
		{"equals form and trailing slash", func(o string) []string { return []string{"backup", "--out=" + o + "/", "--keep=1"} }, 0},
		{"huge keep", func(o string) []string { return []string{"backup", "--out", o, "--keep", "9223372036854775807"} }, 0},
		{"out is a file", func(o string) []string {
			f := filepath.Join(o, "f")
			os.WriteFile(f, nil, 0o600)
			return []string{"backup", "--out", f}
		}, 1},
		{"out missing", func(o string) []string { return []string{"backup", "--out", filepath.Join(o, "nope")} }, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := t.TempDir()
			stdout, stderr, code := runCmd(env, tc.args(out)...)
			if code != tc.code {
				t.Fatalf("exit %d, want %d\nstdout %q\nstderr %q", code, tc.code, stdout, stderr)
			}
			if tc.code != 0 && stdout != "" {
				t.Errorf("stdout on failure: %q", stdout)
			}
			if tc.code == 0 && (len(x5Dbs(t, out)) != 1 || stderr != "") {
				t.Errorf("dbs %v stderr %q", x5Dbs(t, out), stderr)
			}
			if tc.code != 0 && len(x5Dbs(t, out)) != 0 {
				t.Errorf("failed run left %v", x5Dbs(t, out))
			}
			if strings.Contains(stdout+stderr, x5Secret) {
				t.Error("secret printed")
			}
		})
	}
}

func TestX5BackupHelpExit(t *testing.T) {
	stdout, stderr, code := runCmd(map[string]string{}, "backup", "--help")
	if code != 0 && code != 2 {
		t.Errorf("exit %d", code)
	}
	if !strings.Contains(stdout+stderr, "--out") {
		t.Errorf("help does not name --out: %q %q", stdout, stderr)
	}
}

func TestX5BackupRelativeOut(t *testing.T) {
	data := x5Data(t, 1)
	wd, _ := os.Getwd()
	base := t.TempDir()
	if err := os.Chdir(base); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(wd)
	os.Mkdir("rel", 0o700)
	os.Mkdir("rel2", 0o700)
	stdout, stderr, code := runCmd(map[string]string{"MEDIAVAULT_DATA_DIR": data}, "backup", "--out", "rel")
	if code != 0 {
		t.Fatalf("exit %d %q %q", code, stdout, stderr)
	}
	if len(x5Dbs(t, filepath.Join(base, "rel"))) != 1 {
		t.Errorf("not in rel: %v", stdout)
	}
	if !regexp.MustCompile(`backup: ` + regexp.QuoteMeta(base) + `|backup: /.*/rel/mediavault-`).MatchString(stdout) {
		t.Errorf("path in output is not absolute: %q", stdout)
	}
	// ".." and the data directory spelled with a trailing slash and a link.
	link := filepath.Join(t.TempDir(), "d")
	os.Symlink(data, link)
	_, stderr, code = runCmd(map[string]string{"MEDIAVAULT_DATA_DIR": link + "/"}, "backup", "--out", "../"+filepath.Base(base)+"/rel2")
	if code != 0 {
		t.Errorf("symlinked data dir with a trailing slash: exit %d %q", code, stderr)
	}
}

func TestX5BackupNeverPrintsTheKey(t *testing.T) {
	data := x5Data(t, 3)
	out := t.TempDir()
	env := map[string]string{
		"MEDIAVAULT_DATA_DIR":                data,
		"MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": filepath.Join(data, "url-signing.key"),
		"MEDIAVAULT_URL_SIGNING_KEY_FILE":    filepath.Join(data, "url-signing.key"),
	}
	for _, args := range [][]string{{"backup", "--out", out}, {"backup", "--out", out}, {"backup", "--out", filepath.Join(out, "no")}, {"backup", "--keep", "x", "--out", out}} {
		stdout, stderr, _ := runCmd(env, args...)
		if strings.Contains(stdout+stderr, x5Secret) {
			t.Errorf("%v printed the key: %q %q", args, stdout, stderr)
		}
	}
	// The explicit key file inside the data directory is copied.
	if es, _ := os.ReadDir(out); len(es) < 2 {
		t.Errorf("key copy missing: %v", es)
	}
}

// SIGTERM at any moment: exit non-zero with nothing under a backup name,
// or exit 0 with a complete verified backup.
func TestX5BackupSIGTERM(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: starts processes")
	}
	ctx := context.Background()
	data := x5Data(t, 1)
	d, err := db.Open(ctx, filepath.Join(data, "mediavault.db"))
	if err != nil {
		t.Fatal(err)
	}
	for range 6 {
		db.Tx(ctx, d, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(ctx, `INSERT INTO people (id, name, name_key, sort_name) SELECT hex(randomblob(16)), hex(randomblob(64)), hex(randomblob(16)), '' FROM (WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c LIMIT 20000) SELECT x FROM c)`)
			return err
		})
	}
	d.Close()
	for _, delay := range []time.Duration{20 * time.Millisecond, 60 * time.Millisecond, 120 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond} {
		out := t.TempDir()
		cmd := exec.Command(os.Args[0], "-test.run=^$", "--", "backup", "--out", out)
		cmd.Env = []string{helperEnv + "=1", "MEDIAVAULT_DATA_DIR=" + data}
		var se bytes.Buffer
		cmd.Stderr = &se
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		time.AfterFunc(delay, func() { cmd.Process.Signal(syscall.SIGTERM) })
		err := cmd.Wait()
		dbs := x5Dbs(t, out)
		all, _ := os.ReadDir(out)
		if err != nil {
			if len(dbs) != 0 {
				t.Errorf("delay %v: failed (%v) but left %v", delay, err, dbs)
			}
			for _, e := range all {
				if strings.HasSuffix(e.Name(), ".tmp") {
					t.Errorf("delay %v: temp file %s left", delay, e.Name())
				}
			}
			if strings.Contains(se.String(), x5Secret) {
				t.Error("secret printed")
			}
			continue
		}
		if len(dbs) != 1 {
			t.Errorf("delay %v: exit 0 with %v", delay, dbs)
		}
	}
}
