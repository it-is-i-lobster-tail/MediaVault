package main

import (
	"bytes"
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/servercmd"
)

// asServer makes the test binary act as mediavault: TestMain runs the
// command line after "--" and exits, so a test can run serve in a process
// of its own and stop it with a signal.
const asServer = "MEDIAVAULT_TEST_AS_SERVER"

// asMain makes the test binary run main itself on the arguments after "--",
// so the dispatch in main (edge first, then servercmd.Main) is what a test
// reaches, not a copy of it.
const asMain = "MEDIAVAULT_TEST_AS_MAIN"

func TestMain(m *testing.M) {
	if os.Getenv(asMain) == "1" {
		for i, a := range os.Args {
			if a == "--" {
				os.Args = append([]string{os.Args[0]}, os.Args[i+1:]...)
				break
			}
		}
		main()
		os.Exit(0)
	}
	if os.Getenv(asServer) == "1" {
		args := os.Args
		for i, a := range args {
			if a == "--" {
				args = args[i+1:]
				break
			}
		}
		os.Exit(servercmd.Main(run, args, os.Getenv, os.Stdout, os.Stderr))
	}
	os.Exit(m.Run())
}

// runMain runs the command line in this process with env as its whole
// environment.
func runMain(env map[string]string, args ...string) (stdout, stderr string, code int) {
	var o, e bytes.Buffer
	code = servercmd.Main(run, args, func(k string) string { return env[k] }, &o, &e)
	return o.String(), e.String(), code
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
	_, stderr, code := runMain(map[string]string{
		"MEDIAVAULT_DATA_DIR": data,
		"MEDIAVAULT_KEY_FILE": testKeyFile(t),
		"MEDIAVAULT_STORE":    "fs", "MEDIAVAULT_STORE_DIR": t.TempDir(),
		"MEDIAVAULT_LISTEN":     "127.0.0.1:0",
		"MEDIAVAULT_LOG_FORMAT": "text",
	}, "serve")
	if code != 1 {
		t.Fatalf("exit %d, want 1; stderr:\n%s", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	last := lines[len(lines)-1]
	want := fmt.Sprintf("mediavault: open database: db: database is at schema version %d but this binary knows only %d; refusing to run an older binary", newer, db.HeadVersion())
	if !strings.HasPrefix(last, want) {
		t.Errorf("last line %q\nwant prefix %q", last, want)
	}
	if strings.Contains(stderr, "mediavault listening") {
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

// TestServeConfigErrors: every bad setting is its own line, prefixed and
// naming its variable, and the exit code is 2; serve takes no arguments.
func TestServeConfigErrors(t *testing.T) {
	_, stderr, code := runMain(map[string]string{
		"MEDIAVAULT_DATA_DIR": t.TempDir(),
		"MEDIAVAULT_KEY_FILE": testKeyFile(t),
		"MEDIAVAULT_STORE":    "fs", "MEDIAVAULT_STORE_DIR": t.TempDir(),
		"MEDIAVAULT_MEDIA_URL": "ftp://worker",
		"MEDIAVAULT_LOG_LEVEL": "loud",
	}, "serve")
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	if code != 2 || len(lines) != 2 {
		t.Fatalf("exit %d, %d lines, want 2 and 2:\n%s", code, len(lines), stderr)
	}
	for i, v := range []string{"MEDIAVAULT_MEDIA_URL", "MEDIAVAULT_LOG_LEVEL"} {
		if !strings.HasPrefix(lines[i], "mediavault: ") || !strings.Contains(stderr, "mediavault: "+v) {
			t.Errorf("no prefixed line for %s:\n%s", v, stderr)
		}
	}
	if _, stderr, code := runMain(nil, "serve", "extra"); code != 2 {
		t.Errorf("serve extra: exit %d %q", code, stderr)
	}
	if stdout, stderr, code := runMain(nil, "serve", "-h"); code != 0 || !strings.Contains(stdout+stderr, "usage: mediavault serve") {
		t.Errorf("serve -h: exit %d %q %q", code, stdout, stderr)
	}
}

// TestServeLogSettings: serve writes text at the level asked for, every
// line naming the service and its version.
func TestServeLogSettings(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^$", "--", "serve")
	cmd.Env = []string{
		asServer + "=1",
		"MEDIAVAULT_DATA_DIR=" + t.TempDir(),
		"MEDIAVAULT_KEY_FILE=" + testKeyFile(t),
		"MEDIAVAULT_STORE=fs", "MEDIAVAULT_STORE_DIR=" + t.TempDir(),
		"MEDIAVAULT_MEDIA_ROOTS=films=" + t.TempDir(),
		"MEDIAVAULT_MEDIA_URL=http://127.0.0.1:1",
		"MEDIAVAULT_LISTEN=" + addr,
		"MEDIAVAULT_VIDEO_WATCH=off",
		"MEDIAVAULT_LOG_FORMAT=text",
		"MEDIAVAULT_LOG_LEVEL=warn",
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	up := false
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !up; time.Sleep(50 * time.Millisecond) {
		if res, err := http.Get("http://" + addr + "/api/v1/healthz"); err == nil {
			res.Body.Close()
			up = res.StatusCode == http.StatusOK
		}
	}
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil || !up {
		t.Fatalf("up %t, exit %v:\n%s", up, err, stderr.String())
	}
	lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
	// No admin yet: the setup code is the warning every start has.
	if len(lines) == 0 || lines[0] == "" {
		t.Fatal("no output: want at least the setup-code warning")
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, "time=") || strings.Contains(l, "level=INFO") || strings.Contains(l, "level=DEBUG") ||
			!strings.Contains(l, " service=mediavault ") || !strings.Contains(l, " version=") {
			t.Errorf("not a warn-level text line of mediavault: %q", l)
		}
	}
}

// TestServeNeverMakesTheKeyFile: a configured key file that is missing
// stops serve with one configuration line and creates nothing. It lives
// here because serve is the shipped binary's.
func TestServeNeverMakesTheKeyFile(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(dir, "keys")
	if err := os.Mkdir(keys, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(keys, "missing")
	_, e, code := runMain(map[string]string{"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_KEY_FILE": p}, "serve")
	if code == 0 || !strings.Contains(e, "MEDIAVAULT_KEY_FILE") {
		t.Fatalf("exit %d: %s", code, e)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatal("serve made the key file")
	}
	if ents, _ := os.ReadDir(keys); len(ents) != 0 {
		t.Fatalf("serve wrote into the key directory: %v", ents)
	}
}
