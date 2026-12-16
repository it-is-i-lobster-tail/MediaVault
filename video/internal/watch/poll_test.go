package watch

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// tree is a temp media root "m" with helpers.
type tree struct {
	t     *testing.T
	root  string
	roots map[string]string
}

func newTree(t *testing.T) *tree {
	root := t.TempDir()
	return &tree{t: t, root: root, roots: map[string]string{"m": root}}
}

func (tr *tree) abs(rel string) string { return filepath.Join(tr.root, filepath.FromSlash(rel)) }

func (tr *tree) put(rel, content string) {
	tr.t.Helper()
	p := tr.abs(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		tr.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *tree) mkdir(rel string) {
	tr.t.Helper()
	if err := os.MkdirAll(tr.abs(rel), 0o755); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *tree) mv(from, to string) {
	tr.t.Helper()
	if err := os.Rename(tr.abs(from), tr.abs(to)); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *tree) rm(rel string) {
	tr.t.Helper()
	if err := os.RemoveAll(tr.abs(rel)); err != nil {
		tr.t.Fatal(err)
	}
}

func (tr *tree) snap(folders ...library.Folder) snapshot {
	tr.t.Helper()
	if len(folders) == 0 {
		folders = []library.Folder{{Root: "m", Path: "lib"}}
	}
	s, err := takeSnapshot(context.Background(), tr.roots, folders)
	if err != nil {
		tr.t.Fatal(err)
	}
	return s
}

// changes runs fn and reports whether the snapshot saw a change.
func (tr *tree) changes(fn func()) bool {
	tr.t.Helper()
	before := tr.snap()
	fn()
	return !before.equal(tr.snap())
}

func TestPollSeesChanges(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/Film (2001)/Film (2001).mkv", "x")
	tr.mkdir("lib/Show/Season 01")

	steps := []struct {
		name string
		fn   func()
		want bool
	}{
		{"nothing", func() {}, false},
		{"create", func() { tr.put("lib/New (2020).mkv", "new") }, true},
		{"modify size", func() { tr.put("lib/New (2020).mkv", "newer") }, true},
		{"modify mtime", func() {
			if err := os.Chtimes(tr.abs("lib/New (2020).mkv"), time.Now(), time.Now().Add(-time.Hour)); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"nested create", func() { tr.put("lib/Show/Season 01/Show S01E01.mkv", "e") }, true},
		{"new nested directories", func() { tr.mkdir("lib/Show/Season 02/extras") }, true},
		{"file in a new deep directory", func() { tr.put("lib/Show/Season 02/extras/a.mkv", "a") }, true},
		{"rename file", func() { tr.mv("lib/New (2020).mkv", "lib/Renamed (2020).mkv") }, true},
		{"rename directory", func() { tr.mv("lib/Show/Season 02", "lib/Show/Season 03") }, true},
		{"delete file", func() { tr.rm("lib/Renamed (2020).mkv") }, true},
		{"delete tree", func() { tr.rm("lib/Show/Season 03") }, true},
		// The scanner skips these names, so they are no change.
		{"hidden file", func() { tr.put("lib/.partial.mkv", "p") }, false},
		{"hidden file grows", func() { tr.put("lib/.partial.mkv", "pp") }, false},
		{"NAS folder", func() { tr.put("lib/@eaDir/thumb.jpg", "t") }, false},
		// An ignore marker matters by being there; below it nothing does.
		{"ignore marker", func() { tr.put("lib/Show/.ignore", "") }, true},
		{"below a marker", func() { tr.put("lib/Show/Season 01/Show S01E02.mkv", "e") }, false},
	}
	for _, s := range steps {
		if got := tr.changes(s.fn); got != s.want {
			t.Errorf("%s: change = %v, want %v", s.name, got, s.want)
		}
	}
}

func TestPollNewest(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/a.mkv", "a")
	old := time.Now().Add(-48 * time.Hour)
	for _, p := range []string{"lib/a.mkv", "lib"} {
		if err := os.Chtimes(tr.abs(p), old, old); err != nil {
			t.Fatal(err)
		}
	}
	if s := tr.snap(); s.newest != old.UnixMilli() {
		t.Fatalf("newest = %d, want %d", s.newest, old.UnixMilli())
	}
	newer := old.Add(time.Hour)
	tr.put("lib/b.mkv", "b")
	if err := os.Chtimes(tr.abs("lib/b.mkv"), newer, newer); err != nil {
		t.Fatal(err)
	}
	// The directory's own mtime moved with the new entry.
	if s := tr.snap(); s.newest < newer.UnixMilli() {
		t.Fatalf("newest = %d, want at least %d", s.newest, newer.UnixMilli())
	}
}

func TestPollSymlinkOutOfRootNotFollowed(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/a.mkv", "a")
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x.mkv"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, tr.abs("lib/out")); err != nil {
		t.Skipf("symlinks: %v", err)
	}
	if err := os.Symlink(filepath.Join(outside, "x.mkv"), tr.abs("lib/link.mkv")); err != nil {
		t.Fatal(err)
	}
	// Inside the root, a link to a directory is not followed either.
	tr.mkdir("lib/real")
	if err := os.Symlink("real", tr.abs("lib/alias")); err != nil {
		t.Fatal(err)
	}
	s := tr.snap()
	for k := range s.dirs {
		if k == "0\x00out" || k == "0\x00alias" {
			t.Fatalf("followed a link into %q", k)
		}
	}
	changed := tr.changes(func() {
		if err := os.WriteFile(filepath.Join(outside, "y.mkv"), []byte("y"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(outside, "x.mkv"), []byte("xx longer"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	if changed {
		t.Fatal("a change outside the root through a link counted")
	}
	// The link itself is an entry: replacing it is a change.
	if !tr.changes(func() { tr.rm("lib/link.mkv") }) {
		t.Fatal("removing a link is no change")
	}
}

func TestPollUnreadableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no permission bits")
	}
	if os.Geteuid() == 0 {
		t.Skip("running as root: permissions are not enforced")
	}
	tr := newTree(t)
	tr.put("lib/locked/a.mkv", "a")
	tr.put("lib/open/b.mkv", "b")
	if err := os.Chmod(tr.abs("lib/locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(tr.abs("lib/locked"), 0o755) })
	s1, s2 := tr.snap(), tr.snap()
	if !s1.equal(s2) {
		t.Fatal("an unreadable directory changes every poll")
	}
	// The rest of the tree is still watched.
	if !tr.changes(func() { tr.put("lib/open/c.mkv", "c") }) {
		t.Fatal("a change beside an unreadable directory was missed")
	}
	// Becoming readable is a change (the scan can now see it).
	if !tr.changes(func() { os.Chmod(tr.abs("lib/locked"), 0o755) }) {
		t.Fatal("a directory becoming readable is no change")
	}
}

func TestPollFolderUnavailable(t *testing.T) {
	tr := newTree(t)
	f := library.Folder{Root: "m", Path: "gone"}
	s1 := tr.snap(f)
	if len(s1.dirs) != 1 {
		t.Fatalf("missing folder: %v", s1.dirs)
	}
	if !s1.equal(tr.snap(f)) {
		t.Fatal("a missing folder changes every poll")
	}
	tr.put("gone/a.mkv", "a")
	if s1.equal(tr.snap(f)) {
		t.Fatal("a folder appearing is no change")
	}
	// An unknown root is a folder that cannot be opened, not an error.
	if s := tr.snap(library.Folder{Root: "nope", Path: "."}); len(s.dirs) != 1 {
		t.Fatalf("unknown root: %v", s.dirs)
	}
	// Several folders, the whole root among them.
	if s := tr.snap(library.Folder{Root: "m", Path: "."}, f); len(s.dirs) < 2 {
		t.Fatalf("two folders: %v", s.dirs)
	}
}

func TestPollCancelled(t *testing.T) {
	tr := newTree(t)
	tr.put("lib/a/b.mkv", "b")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := takeSnapshot(ctx, tr.roots, []library.Folder{{Root: "m", Path: "lib"}}); err == nil {
		t.Fatal("a cancelled snapshot succeeded")
	}
}
