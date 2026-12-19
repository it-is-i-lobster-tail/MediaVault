package audiocore

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

var mediaKinds = map[string]string{"music": KindMusic, "audiobooks": KindAudiobook, "podcasts": KindPodcast}

func (a *App) folderStep(kind, root, path string) access.LibraryStep {
	return func(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
		f := catalog.Folder{Root: root, Path: path}
		dir, e := f.Resolve(a.C.MediaRoots)
		if e != nil {
			return nil, access.ErrInvalid
		}
		r, e := os.OpenRoot(dir)
		if e != nil {
			return nil, access.ErrInvalid
		}
		defer r.Close()
		marker, e := catalog.Marker(r)
		if e != nil {
			return nil, access.ErrInvalid
		}
		rows, e := tx.QueryContext(ctx, "SELECT path FROM library_folders WHERE root=?", root)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		for rows.Next() {
			var other string
			if e = rows.Scan(&other); e != nil {
				return nil, e
			}
			if path == "." || other == "." || strings.HasPrefix(path+"/", other+"/") || strings.HasPrefix(other+"/", path+"/") {
				return nil, access.ErrConflict
			}
		}
		if e = rows.Err(); e != nil {
			return nil, e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO library_folders(id,library_id,root,path,marker) VALUES(?,?,?,?,?)", db.NewID(), id, root, path, marker)
		return nil, e
	}
}

// RefreshInventory serializes the database snapshot and rename together.
// The minute sweep retries a failed publication even without a later change.
func (a *App) RefreshInventory(ctx context.Context) error {
	a.inventoryMu.Lock()
	defer a.inventoryMu.Unlock()
	rows, e := a.db.QueryContext(ctx, `SELECT l.id,l.kind,coalesce(f.root,''),coalesce(f.path,''),coalesce(f.marker,'') FROM libraries l LEFT JOIN library_folders f ON f.library_id=l.id WHERE l.kind IN ('music','audiobooks','podcasts') ORDER BY l.id`)
	if e != nil {
		return e
	}
	defer rows.Close()
	all := map[string]catalog.Folder{}
	scans := []catalog.Folder{}
	for rows.Next() {
		var f catalog.Folder
		if e = rows.Scan(&f.ID, &f.Kind, &f.Root, &f.Path, &f.Marker); e != nil {
			return e
		}
		f.Kind = mediaKinds[f.Kind]
		all[f.ID] = f
		if f.Marker != "" {
			scans = append(scans, f)
		}
	}
	if e = rows.Err(); e != nil {
		return e
	}
	a.inventory.Store(&all)
	if a.C.ExchangeDir == "" {
		return nil
	}
	dest := filepath.Join(a.C.ExchangeDir, catalog.InventoryFile)
	temp, e := os.CreateTemp(a.C.ExchangeDir, ".inventory-*")
	if e != nil {
		return e
	}
	defer os.Remove(temp.Name())
	e = json.NewEncoder(temp).Encode(scans)
	if ce := temp.Close(); e == nil {
		e = ce
	}
	if e != nil {
		return e
	}
	return os.Rename(temp.Name(), dest)
}
func (a *App) refresh(ctx context.Context) {
	if a.RefreshInventory(ctx) != nil {
		a.Log.Warn("audio_inventory_update_failed")
	}
}
func (a *App) Folders() map[string]catalog.Folder { return *a.inventory.Load() }
func (a *App) LibraryRoot(id, kind string) string {
	f := a.Folders()[id]
	if f.Kind != kind {
		return ""
	}
	dir, _ := f.Resolve(a.C.MediaRoots)
	return dir
}
func (a *App) VerifyLibrary(ctx context.Context, tx *sql.Tx, id, kind string) error {
	var k string
	if e := tx.QueryRowContext(ctx, "SELECT kind FROM libraries WHERE id=?", id).Scan(&k); e != nil {
		return e
	}
	if mediaKinds[k] != kind {
		return ErrInvalid
	}
	return nil
}
