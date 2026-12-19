package api

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// removeArtwork logs a failure to open the data directory and a failure to
// remove a file in it; neither line may carry the data directory's path
// (MED-105).
func TestRemoveArtworkFailuresLogNoPath(t *testing.T) {
	id := "01234567-89ab-cdef-0123-456789abcdef"
	for name, setup := range map[string]func(t *testing.T, dir string){
		"open": func(t *testing.T, dir string) {
			if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		// A file where the artwork directory belongs: ENOTDIR, which is
		// not "does not exist", whoever runs the test.
		"remove": func(t *testing.T, dir string) {
			if err := os.Mkdir(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "artwork"), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dir := filepath.Join(parent, "datadir-marker")
			setup(t, dir)
			var logs bytes.Buffer
			s := &Server{
				d:   Deps{DataDir: dir},
				log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
			}
			s.removeArtwork(context.Background(), []string{id})
			out := logs.String()
			if !strings.Contains(out, "api: ") {
				t.Fatalf("the failure was not reached; log: %q", out)
			}
			for _, leak := range []string{parent, "datadir-marker"} {
				if strings.Contains(out, leak) {
					t.Errorf("log names %q: %q", leak, out)
				}
			}
		})
	}
}
