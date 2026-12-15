package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// ErrBackupFilesUnavailable is wrapped by a BackupContributor whose files
// cannot be reached (for example an unconfigured store). A regular snapshot
// fails; the pre-migration snapshot records the module as partial instead.
var ErrBackupFilesUnavailable = errors.New("backup files unavailable")

// Quarantine is part of the snapshot database, not a sidecar that an
// operator could omit while copying the file. Keep all changes in the main
// file before checksumming it, including when the source runs in WAL mode.
func quarantineSnapshot(ctx context.Context, path string) error {
	db, err := sql.Open("sqlite", DSN(path, "rw"))
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	defer db.Close()
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode); err != nil {
		return err
	}
	if mode != "delete" {
		return errors.New("snapshot requires a standalone rollback journal")
	}
	_, err = db.ExecContext(ctx, "CREATE TABLE IF NOT EXISTS neptone_restore_required (marker INTEGER PRIMARY KEY)")
	return err
}

// Backup writes a verified snapshot of the database and module files.
func (a *App) Backup(ctx context.Context) error { return a.backup(ctx, false) }

func (a *App) backup(ctx context.Context, allowPartial bool) error {
	unlock, err := a.LockPodcastStore(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	a.backupMu.Lock()
	defer a.backupMu.Unlock()
	var contributors []BackupContributor
	var names []string
	for _, m := range a.modules {
		if b, ok := m.(BackupContributor); ok {
			contributors = append(contributors, b)
			names = append(names, m.Name())
			defer b.BackupLock()()
		}
	}
	parent := a.C.BackupDir
	staging, e := os.MkdirTemp(parent, ".snapshot-")
	if e != nil {
		return e
	}
	defer os.RemoveAll(staging)
	p := filepath.Join(staging, "neptone.db")
	// Both engines export a standalone SQLite snapshot for offline recovery.
	if e = a.databaseSnapshot(ctx, p); e != nil {
		return e
	}
	if e = os.Chmod(p, 0600); e != nil {
		return e
	}
	if e = quarantineSnapshot(ctx, p); e != nil {
		return e
	}
	b, e := sql.Open("sqlite", DSN(p, "ro"))
	if e != nil {
		return e
	}
	defer b.Close()
	var result string
	var version int
	e = b.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result)
	if e == nil {
		e = b.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version)
	}
	if e != nil || result != "ok" {
		return fmt.Errorf("backup integrity check failed")
	}
	f, e := os.Open(p)
	if e != nil {
		return e
	}
	h := sha256.New()
	_, e = io.Copy(h, f)
	if e == nil {
		e = f.Sync()
	}
	f.Close()
	if e != nil {
		return e
	}
	now := time.Now().UTC()
	manifest := map[string]any{"requires_operator_recovery": true}
	var partial []string
	for i, c := range contributors {
		extra, e := c.BackupFiles(ctx, a, b, staging)
		if e != nil && allowPartial && errors.Is(e, ErrBackupFilesUnavailable) {
			a.Log.Error("backup_files_unavailable", "module", names[i], "reason", e.Error())
			partial = append(partial, names[i])
			continue
		}
		if e != nil {
			return e
		}
		for k, v := range extra {
			manifest[k] = v
		}
	}
	for k, v := range map[string]any{"sha256": hex.EncodeToString(h.Sum(nil)), "schema": version, "created_at": now, "libraries": a.C.Libraries} {
		manifest[k] = v
	}
	if partial != nil {
		manifest["partial_modules"] = partial
	}
	meta, _ := json.Marshal(manifest)
	mf, e := os.OpenFile(filepath.Join(staging, "manifest.json"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if e != nil {
		return e
	}
	_, e = mf.Write(meta)
	if e == nil {
		e = mf.Sync()
	}
	mf.Close()
	if e != nil {
		return e
	}
	if e = SyncDir(staging); e != nil {
		return e
	}
	name := "snapshot-" + now.Format("20060102T150405.000000000Z")
	if e = os.Rename(staging, filepath.Join(parent, name)); e != nil {
		return e
	}
	if e = SyncDir(parent); e != nil {
		return e
	}
	a.backupAt.Store(now.Unix())
	a.Log.Info("backup_completed", "snapshot", name, "schema", version)
	return nil
}
func (a *App) DiscoverBackups() {
	es, _ := os.ReadDir(a.C.BackupDir)
	var names []string
	for _, e := range es {
		if e.IsDir() && strings.HasPrefix(e.Name(), "snapshot-") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	if len(names) > 0 {
		t, e := time.Parse("20060102T150405.000000000Z", strings.TrimPrefix(names[len(names)-1], "snapshot-"))
		if e == nil {
			a.backupAt.Store(t.Unix())
		}
	}
}

// SyncDir fsyncs a directory after a rename or create inside it.
func SyncDir(path string) error {
	f, e := os.Open(path)
	if e != nil {
		return e
	}
	defer f.Close()
	return f.Sync()
}
