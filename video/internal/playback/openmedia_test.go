package playback

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A failed open must not name the file or the root's directory: the error
// travels up to handlers and could one day reach a log line.
func TestOpenMediaErrorsArePathless(t *testing.T) {
	const secret = "Secret Film (2024)"
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, secret), 0o700); err != nil {
		t.Fatal(err)
	}
	gone := filepath.Join(t.TempDir(), "gone root")
	s := &Service{roots: map[string]string{"films": dir, "gone": gone}}

	for _, c := range []struct {
		name, root, folder, rel string
	}{
		{"missing file", "films", secret, secret + ".mkv"},
		{"missing root directory", "gone", secret, secret + ".mkv"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, _, err := s.openMedia(c.root, c.folder, c.rel)
			if err == nil {
				t.Fatal("open succeeded")
			}
			msg := err.Error()
			if strings.Contains(msg, secret) || strings.Contains(msg, dir) || strings.Contains(msg, gone) {
				t.Errorf("error %q names the path", msg)
			}
			if !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("errors.Is(%q, fs.ErrNotExist) = false", msg)
			}
			if !errors.Is(err, ErrNotFound) {
				t.Errorf("errors.Is(%q, ErrNotFound) = false", msg)
			}
		})
	}
}
