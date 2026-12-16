//go:build !linux

package podfeed

import (
	"os"
	"path/filepath"
	"testing"
)

func TestUnsupportedWorkerRefusesRegularFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "feed.xml"), []byte("<rss/>"), 0600); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	f, err := OpenRegular(root, "feed.xml")
	if f != nil {
		f.Close()
		t.Fatal("worker opened a file without Linux confinement")
	}
	if err == nil || err.Error() != "podcast_workers_require_linux" {
		t.Fatalf("unexpected refusal: %v", err)
	}
}
