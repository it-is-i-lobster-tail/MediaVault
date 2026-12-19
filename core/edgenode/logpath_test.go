package edgenode

import (
	"context"
	"crypto/tls"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// A credential that cannot be saved ends the rotation with an error, which
// Run logs and retries. The line is made by logging.New (the one schema:
// service, version, "error"), at debug level, and names neither the data
// directory nor the other directories the edge was given (MED-105).
func TestRotationSaveFailureLogsNoPath(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	d := newEdgeDirs(t, core.code(t))
	n := mustStart(t, d.environ(core), &logBuffer{})
	watch(t, n, d).drop = "before"
	if err := n.rotate(context.Background()); err == nil {
		t.Fatal("a failed rotation reported success")
	}
	n.close() // leaves the rotation marked, so Run's first pass is due

	// The temporary file the save writes first is a non-empty directory:
	// the save fails whoever runs the test.
	tmp := filepath.Join(d.base, "data", "edge.json.tmp")
	if err := os.MkdirAll(filepath.Join(tmp, "inner"), 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := LoadSettings(d.environ(core))
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, s, "test", logging.New(logs, slog.LevelDebug, "json", "mediavault-edge")) }()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(logs.String(), "credential rotation failed") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	out := logs.String()
	if !strings.Contains(out, "credential rotation failed") {
		t.Fatalf("the save failure was not logged; log: %q", out)
	}
	// The base name as a path element: a bare "002" (t.TempDir's numbering)
	// also turns up in a timestamp's nanoseconds.
	for _, leak := range []string{d.base, "/" + filepath.Base(d.base), filepath.Base(d.base) + "/", "/data", "/hot", "/cold", "inner"} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		if !strings.Contains(line, `"service":"mediavault-edge"`) || !strings.Contains(line, `"version":`) {
			t.Errorf("a line without the schema's service and version: %s", line)
		}
		if strings.Contains(line, `"err":`) {
			t.Errorf("a line logs the error under err, not error: %s", line)
		}
	}
}

// A rotation that cannot reach the core logs the transport's error, which
// quotes the request's URL: the core's own origin and the fixed route,
// never a query, a user, a credential or a code. The line names no
// directory, and no credential or enrolment code is in the log (MED-105).
func TestRotationLinkFailureLogsOnlyTheCoreOrigin(t *testing.T) {
	core := newTestCore(t, tls.X25519MLKEM768)
	code := core.code(t)
	d := newEdgeDirs(t, code)
	n := mustStart(t, d.environ(core), &logBuffer{})
	watch(t, n, d).drop = "before"
	if err := n.rotate(context.Background()); err == nil {
		t.Fatal("a failed rotation reported success")
	}
	cred := readDisk(t, d).Credential
	n.close()

	// The core's address now refuses connections.
	core.ts.Close()
	s, err := LoadSettings(d.environ(core))
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, s, "test", logging.New(logs, slog.LevelDebug, "json", "mediavault-edge")) }()
	deadline := time.Now().Add(20 * time.Second)
	for !strings.Contains(logs.String(), "credential rotation failed") && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	out := logs.String()
	var failed string
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "credential rotation failed") {
			failed = line
		}
	}
	if failed == "" {
		t.Fatalf("the failure was not logged; log: %q", out)
	}
	t.Log(failed)
	for _, leak := range []string{d.base, "?", "@", cred, code} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
}
