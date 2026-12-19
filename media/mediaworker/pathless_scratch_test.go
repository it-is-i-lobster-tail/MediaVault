package mediaworker

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A job directory that cannot be removed is logged, and the line must name
// neither the scratch directory nor the job directory (MED-105). The test
// swaps the scratch directory for a file while the job runs, so the removal
// fails with an error that is not "does not exist", whoever runs the test.
func TestJobDirRemovalFailureLogsNoPath(t *testing.T) {
	parent := t.TempDir()
	scratch := filepath.Join(parent, "scratchdir-marker")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s := &Server{
		cfg: Config{ScratchDir: scratch, QueueWait: time.Second},
		log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		sem: make(chan struct{}, 1),
	}
	var jobDir string
	err := s.runJobOn(context.Background(), s.sem, time.Minute, func(_ context.Context, dir string) error {
		jobDir = dir
		if err := os.Rename(scratch, scratch+".moved"); err != nil {
			return err
		}
		return os.WriteFile(scratch, []byte("x"), 0o600)
	})
	if err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if !strings.Contains(out, "removing job dir") {
		t.Fatalf("the failure was not reached; log: %q", out)
	}
	for _, leak := range []string{parent, "scratchdir-marker", filepath.Base(jobDir), "job-"} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
}

// The same for an HLS job's own directory, removed when the job ends: the
// scratch directory the job lives in is swapped for a file first.
func TestHLSJobDirRemovalFailureLogsNoPath(t *testing.T) {
	parent := t.TempDir()
	scratch := filepath.Join(parent, "scratchdir-marker")
	if err := os.Mkdir(scratch, 0o700); err != nil {
		t.Fatal(err)
	}
	jobDir := filepath.Join(scratch, "hlsjobdir-marker")
	if err := os.Mkdir(jobDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(scratch, scratch+".moved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(scratch, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	s := &Server{log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
	m := &hlsManager{s: s, jobs: map[string]*hlsJob{}}
	j := &hlsJob{id: "job-id-1", m: m, dir: jobDir, cancel: func() {}, gone: make(chan struct{})}
	m.jobs[j.id] = j
	j.finishClose(nil)
	out := logs.String()
	if !strings.Contains(out, "removing hls job dir") {
		t.Fatalf("the failure was not reached; log: %q", out)
	}
	for _, leak := range []string{parent, "scratchdir-marker", "hlsjobdir-marker"} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
}
