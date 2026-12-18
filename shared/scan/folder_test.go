package scan

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// testNames is a kind whose originals are .mkv files and whose sidecars
// are .nfo files; names starting with a dot and "sample" files are ignored.
type testNames struct{}

func (testNames) Class(name string) Class {
	switch filepath.Ext(name) {
	case ".mkv":
		return ClassMedia
	case ".nfo":
		return "nfo"
	}
	return ""
}

func (testNames) Ignored(name string) bool {
	return strings.HasPrefix(name, ".") || testNames{}.Sample(name)
}

func (testNames) Sample(name string) bool { return strings.Contains(strings.ToLower(name), "sample") }

// mediaFiles lists every original of a tree.
func mediaFiles(d *Dir) []*File {
	var out []*File
	for _, f := range d.Files {
		if f.Class == ClassMedia {
			out = append(out, f)
		}
	}
	for _, c := range d.Dirs {
		out = append(out, mediaFiles(c)...)
	}
	return out
}

func entryCodes(r *Report) []string {
	var out []string
	for _, e := range r.Entries() {
		out = append(out, e.Code)
	}
	return out
}

func ttDeepTree(t *testing.T, levels int, seg string) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	rel := ""
	for i := 1; i <= levels; i++ {
		if rel == "" {
			rel = seg
		} else {
			rel += "/" + seg
		}
		if err := root.Mkdir(rel, 0o755); err != nil {
			t.Fatalf("mkdir depth %d: %v", i, err)
		}
		f, err := root.Create(rel + "/v.mkv")
		if err != nil {
			t.Fatalf("create depth %d: %v", i, err)
		}
		f.WriteString("v")
		f.Close()
	}
	return root, dir
}

func TestWalkDepthLimit(t *testing.T) {
	root, _ := ttDeepTree(t, maxDepth+8, "d")
	rep := &Report{}
	tree, stats, err := walkTree(context.Background(), root, testNames{}, rep)
	if err != nil {
		t.Fatal(err)
	}
	got := len(mediaFiles(tree))
	if got != maxDepth {
		t.Errorf("videos found = %d, want %d (depths 1..%d)", got, maxDepth, maxDepth)
	}
	if stats.Media != got {
		t.Errorf("stats.Media %d != tree videos %d", stats.Media, got)
	}
	found := false
	for _, x := range rep.Entries() {
		found = found || x.Code == CodeTooDeep
	}
	if !found {
		t.Errorf("too_deep not reported for the folders below depth %d", maxDepth)
	}
}

func TestWalkPathLongerThanPathMax(t *testing.T) {
	const levels = 25
	root, _ := ttDeepTree(t, levels, strings.Repeat("d", 200)) // 25 x 201 = 5 KB
	rep := &Report{}
	tree, _, err := walkTree(context.Background(), root, testNames{}, rep)
	if err != nil {
		t.Fatal(err)
	}
	got := len(mediaFiles(tree))
	if got != levels && len(rep.Entries()) == 0 {
		t.Errorf("%d of %d videos below a path longer than PATH_MAX were silently skipped with no report entry", levels-got, levels)
	}
}

func TestWalkHugeDirectory(t *testing.T) {
	if testing.Short() {
		t.Skip("creates 25k files")
	}
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	// The real cap is 100,000 entries; the test lowers it to keep the file
	// count down.
	old := maxDirEntries
	maxDirEntries = 20000
	t.Cleanup(func() { maxDirEntries = old })
	mk := func(prefix string, n int) {
		for i := 0; i < n; i++ {
			f, err := root.Create(fmt.Sprintf("%s%05d.mkv", prefix, i))
			if err != nil {
				t.Fatal(err)
			}
			f.WriteString("v")
			f.Close()
		}
	}
	mk("f", 19900)
	rep := &Report{}
	tree1, _, err := walkTree(context.Background(), root, testNames{}, rep)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(tree1.Files); n != 19900 {
		t.Fatalf("first walk found %d of 19900", n)
	}
	mk("g", 5100) // 25,000 entries now
	rep = &Report{}
	start := time.Now()
	tree2, stats, err := walkTree(context.Background(), root, testNames{}, rep)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("walk of 25k entries took %v", time.Since(start).Round(time.Millisecond))
	if len(tree2.Files) != maxDirEntries || stats.Media != maxDirEntries {
		t.Errorf("walk kept %d files (stats %d), want the cap %d", len(tree2.Files), stats.Media, maxDirEntries)
	}
	found := false
	for _, x := range rep.Entries() {
		found = found || x.Code == CodeDirTruncated
	}
	if !found {
		t.Errorf("dir_truncated not reported")
	}
	if !stats.UnderIncomplete("f00001.mkv") {
		t.Errorf("a truncated folder is not marked incomplete: its unlisted files would be marked missing")
	}
	have := map[string]bool{}
	for _, f := range tree2.Files {
		have[f.Name] = true
	}
	lost := 0
	for _, f := range tree1.Files {
		if !have[f.Name] {
			lost++
		}
	}
	// Files dropped by the cut (directory order) are not marked missing:
	// the folder is incomplete, checked above.
	t.Logf("INFO: %d recorded files fell past the cut", lost)
}

// TestSidecarFIFOSwap: a sidecar that is a regular file at walk time and a
// FIFO when the classifier reads it must not hang the scan.
func TestSidecarFIFOSwap(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "movie.nfo")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skipf("mkfifo: %v", err)
	}
	src := NewFolderSource(map[string]string{"m": dir}, Folder{Root: "m", Path: "."})
	defer src.Close()
	if _, _, err := src.Tree(context.Background(), testNames{}, &Report{}); err != nil {
		t.Fatal(err)
	}
	res := make(chan error, 1)
	go func() {
		_, err := src.Read("movie.nfo", 1<<20)
		res <- err
	}()
	select {
	case err := <-res:
		if err == nil {
			t.Errorf("read of a FIFO succeeded")
		}
	case <-time.After(2 * time.Second):
		// Unblock the reader so the goroutine ends, then fail.
		if w, err := os.OpenFile(fifo, os.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
			w.Close()
		}
		<-res
		t.Error("FolderSource.Read blocked on a FIFO")
	}
}

func TestWalkLimits(t *testing.T) {
	dir := t.TempDir()
	deep := dir
	for range maxDepth + 2 {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(deep, "x.mkv"), []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a.mkv"), []byte("v"), 0o644); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	rep := &Report{}
	tree, stats, err := walkTree(context.Background(), root, testNames{}, rep)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Media != 1 || len(tree.Files) != 1 {
		t.Errorf("videos = %d", stats.Media)
	}
	if !strings.Contains(strings.Join(entryCodes(rep), "\n"), CodeTooDeep) {
		t.Errorf("too_deep not reported: %v", entryCodes(rep))
	}
}
