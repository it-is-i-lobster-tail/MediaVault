package warmcache

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A walk that fails for a reason other than a missing directory logs a
// warning, and the warning must name neither the root's absolute path nor
// any directory component the test made (MED-105).
func TestWalkFailureLogsNoPath(t *testing.T) {
	parent := t.TempDir()
	outside := filepath.Join(parent, "outsidedir-marker")
	rootDir := filepath.Join(parent, "rootdir-marker")
	for _, d := range []string{outside, rootDir} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// The artwork directory is a link out of the root: the root refuses it
	// with an error that is not "does not exist", whoever runs the test.
	if err := os.Symlink(outside, filepath.Join(rootDir, "artdir-marker")); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	Warm(context.Background(), openRoot(t, rootDir), Options{
		Label: "video artwork", Dir: "artdir-marker", Suffixes: []string{"-s.jpg"}, Budget: DefaultBudget,
		Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	})
	out := logs.String()
	if !strings.Contains(out, "warm-up: walk") {
		t.Fatalf("the walk failure was not reached; log: %q", out)
	}
	for _, leak := range []string{parent, "outsidedir-marker", "rootdir-marker", "artdir-marker"} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
}
