package playback

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Real failures (missing, a directory, unreadable, a dangling symlink, an
// escaping symlink) never name the file, the folder or the root directory
// in the error text, in any print format.
func TestOpenMediaRealFailuresNameNoPath(t *testing.T) {
	const secret = "Zq Secret Title (2031)"
	dir := t.TempDir()
	sub := filepath.Join(dir, secret)
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(sub, secret+".dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	unread := filepath.Join(sub, secret+" unread.mkv")
	if err := os.WriteFile(unread, []byte("x"), 0o000); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/nonexistent/"+secret, filepath.Join(sub, secret+" dangling.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../../"+secret, filepath.Join(sub, secret+" escape.mkv")); err != nil {
		t.Fatal(err)
	}
	s := &Service{roots: map[string]string{"films": dir}}
	for _, rel := range []string{"missing.mkv", secret + ".dir", secret + " unread.mkv", secret + " dangling.mkv", secret + " escape.mkv"} {
		_, _, err := s.openMedia("films", secret, rel)
		if err == nil {
			if os.Getuid() != 0 && strings.Contains(rel, "unread") {
				t.Errorf("%s: opened an unreadable file", rel)
			}
			continue
		}
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: not ErrNotFound: %v", rel, err)
		}
		for _, f := range []string{"%v", "%+v", "%#v", "%s", "%q"} {
			for e := error(err); e != nil; e = errors.Unwrap(e) {
				out := fmt.Sprintf(f, e)
				if strings.Contains(out, "Secret") || strings.Contains(out, dir) || strings.Contains(out, "missing.mkv") {
					t.Errorf("%s: %s leaks: %s", rel, f, out)
				}
			}
		}
		if strings.Contains(rel, "unread") && os.Getuid() != 0 && !errors.Is(err, fs.ErrPermission) {
			t.Errorf("unreadable: lost ErrPermission: %v", err)
		}
	}
}
