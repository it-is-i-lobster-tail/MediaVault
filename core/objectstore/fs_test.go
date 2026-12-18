package objectstore

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func newTestFS(t *testing.T, dir string) *FS {
	t.Helper()
	s, err := NewFS(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestFSStore(t *testing.T) {
	dir := t.TempDir()
	testStore(t, newTestFS(t, dir), 3000)
	// Failed Puts left no temporary file behind.
	if ents, err := os.ReadDir(filepath.Join(dir, tmpDir)); err != nil || len(ents) != 0 {
		t.Errorf("temporary directory holds %v, %v", ents, err)
	}
}

func TestFSModes(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	dir := filepath.Join(t.TempDir(), "store")
	s := newTestFS(t, dir)
	if err := s.Put(t.Context(), "b/ab/abcdef", strings.NewReader("hello"), 5, nil); err != nil {
		t.Fatal(err)
	}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if info.Mode().Perm() != want {
			t.Errorf("%s has mode %v, want %v", p, info.Mode().Perm(), want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A link inside the store that points outside it is not followed by any
// call: os.Root refuses the path.
func TestFSLinkOutsideRoot(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	s := newTestFS(t, dir)
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := s.Put(ctx, "b/new", strings.NewReader("x"), 1, nil); err == nil {
		t.Error("Put through a link out of the store succeeded")
	}
	if _, err := os.Stat(filepath.Join(outside, "new")); err == nil {
		t.Error("Put wrote outside the store")
	}
	if rc, err := s.Get(ctx, "b/secret", 0, -1); err == nil {
		rc.Close()
		t.Error("Get through a link out of the store succeeded")
	}
	if _, err := s.Head(ctx, "b/secret"); err == nil {
		t.Error("Head through a link out of the store succeeded")
	}
	if err := s.Delete(ctx, "b/secret"); err == nil {
		if _, serr := os.Stat(filepath.Join(outside, "secret")); serr != nil {
			t.Error("Delete removed a file outside the store")
		}
	}
	if es, _, err := s.List(ctx, "", "", 10); err != nil || len(es) != 0 {
		t.Errorf("List follows the link: %v, %v", es, err)
	}
}

// Opening a store discards what an earlier process left unfinished, and
// nothing in the temporary directory is ever listed.
func TestFSClearsUnfinished(t *testing.T) {
	dir := t.TempDir()
	s := newTestFS(t, dir)
	if err := os.WriteFile(filepath.Join(dir, tmpDir, "leftover"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if es, _, err := s.List(t.Context(), "", "", 10); err != nil || len(es) != 0 {
		t.Errorf("List shows %v, %v", es, err)
	}
	s.Close()
	newTestFS(t, dir)
	if _, err := os.Stat(filepath.Join(dir, tmpDir, "leftover")); err == nil {
		t.Error("leftover survived reopening")
	}
}

func TestFSPutReplacesWhole(t *testing.T) {
	s := newTestFS(t, t.TempDir())
	ctx := t.Context()
	if err := s.Put(ctx, "k", bytes.NewReader(bytes.Repeat([]byte("a"), 100)), 100, nil); err != nil {
		t.Fatal(err)
	}
	// A failed replacement keeps the old object.
	if err := s.Put(ctx, "k", strings.NewReader("short"), 100, nil); err == nil {
		t.Fatal("short Put succeeded")
	}
	if n, err := s.Head(ctx, "k"); err != nil || n != 100 {
		t.Fatalf("after a failed replacement Head = %d, %v", n, err)
	}
}
