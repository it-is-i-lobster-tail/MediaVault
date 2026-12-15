package core

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
)

// Filesystem jobs span multiple transactions and filesystem operations. Use
// stable lock files on the shared backup volume, never the pod's state volume.
// Locks disappear on process exit. Never unlink a lock file while serving.
func (a *App) fileGuard(ctx context.Context, name string, shared, wait bool) (func(), error) {
	if !a.C.Storage.ActiveActive {
		return func() {}, nil
	}
	f, err := os.OpenFile(filepath.Join(a.C.BackupDir, ".neptone-"+name+".lock"), os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	mode := unix.LOCK_EX
	if shared {
		mode = unix.LOCK_SH
	}
	for {
		if err = ctx.Err(); err != nil {
			break
		}
		err = unix.Flock(int(f.Fd()), mode|unix.LOCK_NB)
		if err == nil {
			return func() { _ = f.Close() }, nil
		}
		if !wait || !errors.Is(err, unix.EWOULDBLOCK) {
			break
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
	f.Close()
	return nil, err
}

// LockPodcastStore serializes reconciliation, ingestion and snapshot copies.
func (a *App) LockPodcastStore(ctx context.Context) (func(), error) {
	return a.fileGuard(ctx, "snapshot", false, true)
}

// GuardPodcastPlayback keeps retention from unlinking a peer's source.
// Playback waits for a running eviction. Eviction skips a busy store.
func (a *App) GuardPodcastPlayback(ctx context.Context, playback bool) (func(), error) {
	unlock, err := a.fileGuard(ctx, "retention", playback, playback)
	if !playback && errors.Is(err, unix.EWOULDBLOCK) {
		return nil, nil
	}
	return unlock, err
}

func (a *App) lockImport(ctx context.Context, lib string) (func(), error) {
	return a.fileGuard(ctx, fmt.Sprintf("scan-%x", sha256.Sum256([]byte(lib))), false, true)
}

// ScheduledBackup coalesces replicas' startup and periodic snapshots. A
// deliberate Backup call still always writes a new snapshot.
func (a *App) ScheduledBackup(ctx context.Context) error {
	if !a.C.Storage.ActiveActive {
		return a.Backup(ctx)
	}
	unlock, err := a.fileGuard(ctx, "schedule", false, true)
	if err != nil {
		return err
	}
	defer unlock()
	a.DiscoverBackups()
	last := a.backupAt.Load()
	if elapsed := time.Now().Unix() - last; last > 0 && elapsed >= 0 && elapsed < int64(a.C.BackupIntervalSeconds) {
		return nil
	}
	return a.Backup(ctx)
}
