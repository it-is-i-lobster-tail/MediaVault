package playback

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The subtitle cache is an optimisation: its failures are logged, and the
// line must carry neither the data directory's path nor a cache directory
// or file name (MED-105). Each case breaks a different step.
func TestSubtitleCacheFailuresLogNoPath(t *testing.T) {
	cases := map[string]struct {
		setup func(t *testing.T, dataDir string)
		want  string
	}{
		"open data dir": {
			setup: func(t *testing.T, d string) {
				if err := os.WriteFile(d, []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "open data dir",
		},
		"create directory": {
			setup: func(t *testing.T, d string) {
				if err := os.Mkdir(d, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(d, "subtitles"), []byte("x"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			want: "create directory",
		},
		// The final name is a directory that is not empty: the rename fails.
		"rename file": {
			setup: func(t *testing.T, d string) {
				full := filepath.Join(d, "subtitles", "dirkey-marker", "name-marker.vtt", "inner")
				if err := os.MkdirAll(full, 0o700); err != nil {
					t.Fatal(err)
				}
			},
			want: "rename file",
		},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			dataDir := filepath.Join(parent, "datadir-marker")
			c.setup(t, dataDir)
			var logs bytes.Buffer
			s := &Service{dataDir: dataDir, log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))}
			s.writeCache(context.Background(), "subtitles/dirkey-marker", "prefix-marker.", "name-marker.vtt", []byte("WEBVTT\n"))
			out := logs.String()
			if !strings.Contains(out, c.want) {
				t.Fatalf("the %q failure was not reached; log: %q", c.want, out)
			}
			for _, leak := range []string{parent, "datadir-marker", "dirkey-marker", "name-marker", "prefix-marker"} {
				if strings.Contains(out, leak) {
					t.Errorf("log names %q: %q", leak, out)
				}
			}
		})
	}
}
