package contracttest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

func TestScanInventory(t *testing.T) {
	ctx := context.Background()
	f := startServer(t)
	a := f.app.Access
	admin := access.Actor{UserID: f.operator.UserID, IsAdmin: true}
	base := t.TempDir()
	f.cfg.MediaRoots["extra"] = base
	dir := filepath.Join(base, "selected")
	must(t, os.Mkdir(dir, 0700))
	must(t, os.Symlink(t.TempDir(), filepath.Join(base, "escape")))
	create := func(root, path string) (access.Library, error) {
		return a.CreateLibrary(ctx, admin, access.LibraryInput{Name: "Do not publish", Kind: "music", NativeFolder: true, FolderRoot: root, FolderPath: path})
	}
	marker := filepath.Join(dir, catalog.Sentinel)
	for _, bad := range []string{"", " \n", strings.Repeat("x", 129)} {
		if bad != "" {
			must(t, os.WriteFile(marker, []byte(bad), 0600))
		}
		if _, e := create("extra", "selected"); e == nil {
			t.Fatal("accepted an invalid marker")
		}
	}
	for _, bad := range []catalog.Folder{{Root: "unknown", Path: "."}, {Root: "extra", Path: "../outside"}, {Root: "extra", Path: "/absolute"}, {Root: "extra", Path: "escape"}, {Root: "extra", Path: "missing"}} {
		if _, err := bad.Resolve(f.cfg.MediaRoots); err == nil {
			t.Fatal("unsafe indexer binding")
		}
		if _, err := create(bad.Root, bad.Path); err == nil {
			t.Fatal("unsafe server binding")
		}
	}
	must(t, os.WriteFile(marker, []byte("operator disk\n"), 0600))
	lib, e := create("extra", "selected")
	must(t, e)
	child := filepath.Join(dir, "sub")
	must(t, os.Mkdir(child, 0700))
	must(t, os.WriteFile(filepath.Join(child, catalog.Sentinel), []byte("disk"), 0600))
	if _, e = a.CreateLibrary(ctx, admin, access.LibraryInput{Name: "Nested", Kind: "audiobooks", NativeFolder: true, FolderRoot: "extra", FolderPath: "selected/sub"}); e == nil {
		t.Fatal("overlapping binding")
	}
	inventory := func() catalog.Folder {
		raw, e := os.ReadFile(filepath.Join(f.cfg.ExchangeDir, catalog.InventoryFile))
		must(t, e)
		if strings.Contains(string(raw), base) || strings.Contains(string(raw), lib.Name) {
			t.Fatal("inventory contains private metadata")
		}
		entries, e := catalog.ReadInventory(f.cfg.ExchangeDir)
		must(t, e)
		for _, entry := range entries {
			if entry.ID == lib.ID {
				return entry
			}
		}
		return catalog.Folder{}
	}
	entry := inventory()
	if entry.Kind != "music" || entry.Path != "selected" || entry.Root != "extra" {
		t.Fatal("inventory not published")
	}
	root, e := os.OpenRoot(dir)
	must(t, e)
	defer root.Close()
	must(t, catalog.CheckSentinel(root, entry.Marker))
	must(t, os.WriteFile(marker, []byte("operator disk"), 0600))
	if catalog.CheckSentinel(root, entry.Marker) == nil {
		t.Fatal("changed marker accepted")
	}
	must(t, a.DeleteLibrary(ctx, admin, lib.ID))
	if inventory().ID != "" {
		t.Fatal("deleted library still published")
	}
	b, e := os.ReadFile(marker)
	must(t, e)
	if string(b) != "operator disk" {
		t.Fatal("mount changed")
	}
}
