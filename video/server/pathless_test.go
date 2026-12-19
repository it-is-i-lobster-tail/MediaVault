package server

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// The artwork warm-up opens the data directory through a root; when that
// fails the warning must not carry the directory's path (MED-105). The
// start-up line that names data_dir on purpose is a different line.
func TestArtworkWarmOpenFailureLogsNoPath(t *testing.T) {
	parent := t.TempDir()
	// A regular file where the directory is expected: OpenRoot refuses it
	// (ENOTDIR) whoever runs the test.
	dataDir := filepath.Join(parent, "datadir-marker")
	if err := os.WriteFile(dataDir, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	cfg := config.Server{DataDir: dataDir}
	cfg.ArtworkWarm.Bytes = 1 << 20
	startArtworkWarm(context.Background(), cfg, log)()
	out := logs.String()
	if !strings.Contains(out, "open the data directory") {
		t.Fatalf("the failure was not reached; log: %q", out)
	}
	for _, leak := range []string{parent, "datadir-marker"} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
}
