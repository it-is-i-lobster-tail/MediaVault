package core

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// Capture before resolving media. A revocation on a different server cannot
// reach the local stream registry. Check the primary, including key rotation,
// account disablement and changes to the complete grant set.
func (a *App) streamAuthority(ctx context.Context, p Principal) (string, error) {
	var authority string
	err := a.rd.QueryRowContext(ctx, `SELECT d.fingerprint || ':' ||
        coalesce((SELECT json_agg(library_id ORDER BY library_id)::text FROM grants WHERE account_id=d.account_id),'[]')
        FROM devices d LEFT JOIN account_profiles ap ON ap.account_id=d.account_id
        WHERE d.id=? AND d.account_id=? AND d.active=1 AND coalesce(ap.disabled,0)=0`, p.DeviceID, p.AccountID).Scan(&authority)
	if errors.Is(err, sql.ErrNoRows) {
		return "", Problem{403, "device_denied"}
	}
	return authority, err
}

func (a *App) watchAuthority(ctx context.Context, p Principal, authority string, stop func()) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(500 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-a.fenced:
				stop()
				return
			case <-ticker.C:
				probe, cancel := context.WithTimeout(ctx, 2*time.Second)
				next, err := a.streamAuthority(probe, p)
				cancel()
				if ctx.Err() != nil {
					return
				}
				if err != nil || next != authority {
					stop()
					return
				}
			}
		}
	}()
	return done
}
