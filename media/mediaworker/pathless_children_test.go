package mediaworker

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A job directory that has vanished before a child starts makes exec fail
// with "chdir <dir>: ...". Log lines that carry the start error of a child
// must not name that directory (MED-105).
func TestHEVCConfigStartFailureLogsNoPath(t *testing.T) {
	needTools(t)
	parent := t.TempDir()
	gone := filepath.Join(parent, "scratchdir-marker", "job-gone")
	f, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var logs bytes.Buffer
	s := &Server{
		cfg: Config{FFprobePath: "/usr/bin/ffprobe"},
		log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	if _, err := s.hevcConfig(context.Background(), gone, f, 0); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if !strings.Contains(out, "hevc configuration unreadable") {
		t.Fatalf("the failure was not reached; log: %q", out)
	}
	for _, leak := range []string{parent, "scratchdir-marker", "job-gone"} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
}
