package watch

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// errCode reaches a log line, so it must never carry an error's text.
func TestErrCodeIsPathless(t *testing.T) {
	const secret = "Secret Show (2024)"
	missing := filepath.Join(t.TempDir(), secret, "Season 01")
	_, openErr := os.Open(missing)
	if openErr == nil {
		t.Fatal("opening a missing directory succeeded")
	}
	enoent := strconv.Itoa(int(syscall.ENOENT))
	for _, c := range []struct {
		name string
		err  error
		want string
	}{
		{"path error", openErr, enoent},
		{"wrapped", fmt.Errorf("walk %s: %w", missing, openErr), enoent},
		{"nested", &fs.PathError{Op: "readdir", Path: missing, Err: &fs.PathError{Op: "open", Path: missing, Err: syscall.EACCES}}, strconv.Itoa(int(syscall.EACCES))},
		{"no errno", &fs.PathError{Op: "open", Path: missing, Err: &fs.PathError{Op: "open", Path: missing, Err: errors.New("broken " + missing)}}, "other"},
		{"plain", errors.New("cannot read " + missing), "other"},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := errCode(c.err)
			if strings.Contains(got, secret) {
				t.Errorf("errCode(%q) = %q, names the path", c.err, got)
			}
			if got != c.want {
				t.Errorf("errCode(%q) = %q, want %q", c.err, got, c.want)
			}
		})
	}
}
