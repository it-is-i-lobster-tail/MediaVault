package logging

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestPathless(t *testing.T) {
	const secret = "Secret Film (2024)"
	dir := t.TempDir()
	missing := filepath.Join(dir, secret, "film.mkv")
	_, openErr := os.Open(missing)
	if openErr == nil {
		t.Fatal("opening a missing file succeeded")
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	_, rootErr := r.Open(secret + "/film.mkv")
	linkErr := os.Rename(missing, filepath.Join(dir, secret+" moved"))

	cases := []struct {
		name string
		err  error
		is   error
	}{
		{"open", openErr, fs.ErrNotExist},
		{"root open", rootErr, fs.ErrNotExist},
		{"wrapped", fmt.Errorf("open %q: %w", missing, openErr), fs.ErrNotExist},
		{"nested", &fs.PathError{Op: "read", Path: missing, Err: &fs.PathError{Op: "open", Path: missing, Err: syscall.EACCES}}, fs.ErrPermission},
		{"link", linkErr, fs.ErrNotExist},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Pathless(c.err)
			if strings.Contains(got.Error(), secret) || strings.Contains(got.Error(), dir) {
				t.Errorf("Pathless(%q) = %q, still names the path", c.err, got)
			}
			if !errors.Is(got, c.is) {
				t.Errorf("errors.Is(Pathless(%q), %v) = false", c.err, c.is)
			}
			var errno syscall.Errno
			if !errors.As(got, &errno) {
				t.Errorf("Pathless(%q) lost its errno", c.err)
			}
		})
	}
	if Pathless(nil) != nil {
		t.Error("Pathless(nil) is not nil")
	}
	plain := errors.New("plain")
	if Pathless(plain) != plain {
		t.Error("an error without a path changed")
	}
}
