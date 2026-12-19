package audiocore

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The warm-up opens the state directory; when that fails the warning must
// not carry its path (MED-105).
func TestWarmArtworkOpenFailureLogsNoPath(t *testing.T) {
	parent := t.TempDir()
	state := filepath.Join(parent, "statedir-marker")
	if err := os.WriteFile(state, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	a := &App{
		C:   Config{StateDir: state},
		Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	a.WarmArtwork(context.Background())
	out := logs.String()
	if !strings.Contains(out, "open the state directory") {
		t.Fatalf("the failure was not reached; log: %q", out)
	}
	for _, leak := range []string{parent, "statedir-marker"} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
}
