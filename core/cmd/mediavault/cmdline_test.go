package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/servercmd"
)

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
		"MEDIAVAULT_DATA_DIR":   data,
		"MEDIAVAULT_KEY_FILE":   testKeyFile(t),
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
		"MEDIAVAULT_DATA_DIR":  t.TempDir(),
		"MEDIAVAULT_KEY_FILE":  testKeyFile(t),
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
