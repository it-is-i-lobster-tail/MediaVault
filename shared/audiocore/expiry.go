package audiocore

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

type listener struct {
	user   string
	expiry int64
	stop   context.CancelFunc
}

func (a *App) accessChanged(ctx context.Context, c access.Change) {
	a.streams.Lock()
	for _, v := range a.listeners {
		if c.Everyone || slices.Contains(c.UserIDs, v.user) {
			v.stop()
		}
	}
	a.streams.Unlock()
	a.checkDownloads(ctx, c)
}

// SweepAccess catches expiry, which changes the effective set without a
// revision bump. For uses the same clock as the original authorization.
func (a *App) SweepAccess(ctx context.Context) {
	a.streams.Lock()
	for _, v := range a.listeners {
		if v.expiry == 0 {
			continue
		}
		sc, e := a.Access.For(ctx, v.user, 0)
		if e != nil || sc.ValidUntil != v.expiry {
			v.stop()
		}
	}
	a.streams.Unlock()
	a.checkDownloads(ctx, access.Change{Everyone: true})
	if err := a.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, "DELETE FROM audio_sync_cursors WHERE expires_at<=?", time.Now().Unix())
		return err
	}); err != nil {
		a.Log.Warn("audio_cursor_cleanup_failed")
	}
}
func (a *App) checkDownloads(ctx context.Context, c access.Change) {
	for _, m := range a.modules {
		if d, ok := m.(interface {
			CheckAccess(context.Context, access.Change) error
		}); ok {
			if d.CheckAccess(ctx, c) != nil {
				a.Log.Warn("audio_download_access_check_failed")
			}
		}
	}
}
