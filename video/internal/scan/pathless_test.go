package scan

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	scanfw "github.com/it-is-i-lobster-tail/mediavault/shared/scan"
)

// removeArtworkFiles logs a failure to open the data directory and a
// failure to remove a file in it; neither line may carry the data
// directory's path or the artwork file's (MED-105).
func TestRemoveArtworkFailuresLogNoPath(t *testing.T) {
	ids := []string{"01234567-89ab-cdef-0123-456789abcdef"}
	for name, setup := range map[string]func(t *testing.T, dir string){
		// ENOTDIR for the root itself.
		"open": func(t *testing.T, dir string) {
			if err := os.WriteFile(dir, []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		// A file where the artwork directory belongs: Remove fails with
		// ENOTDIR, which is not "does not exist", whoever runs the test.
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
			j := &job{
				Job:  &scanfw.Job{Log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))},
				deps: &Deps{DataDir: dir},
			}
			j.removeArtworkFiles(ids)
			out := logs.String()
			if !strings.Contains(out, "scan: ") {
				t.Fatalf("the failure was not reached; log: %q", out)
			}
			for _, leak := range []string{parent, "datadir-marker", ids[0]} {
				if strings.Contains(out, leak) {
					t.Errorf("log names %q: %q", leak, out)
				}
			}
		})
	}
}
