package playback

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

// The first job or session ID is allocated after the item was authorized,
// before the insert. Revoke there so the hook cannot see the new row.
func TestRevokeBeforeInsert(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []string{"session", "grant"} {
		t.Run(kind, func(t *testing.T) {
			dx := newDLFixture(t, nil)
			dx.f.Access.OnChange(dx.svc.OnAccessChange)
			newID := dx.svc.newID
			var once sync.Once
			dx.svc.newID = func() string {
				once.Do(func() {
					if err := dx.f.Access.Revoke(ctx, access.Actor{UserID: dx.f.AdminID}, dx.f.FilmsShare.ID); err != nil {
						t.Fatal(err)
					}
				})
				return newID()
			}
			if kind == "session" {
				v := dx.create(dx.alice, CreateRequest{})
				id, tok := tokenOf(t, v.URL)
				if _, err := dx.svc.ResolveSigned(ctx, id, tok); !errors.Is(err, ErrNotFound) {
					t.Fatalf("signed: %v", err)
				}
				if n, err := dx.svc.Sweep(ctx); err != nil || n != 1 || dx.row(id).EndedAt == nil {
					t.Fatalf("sweep: %d %v", n, err)
				}
			} else {
				d := dx.createDL(dx.alice, DownloadRequest{})
				id, tok := splitDL(t, d.URL)
				if err := dx.svc.requireLiveDownload(ctx, id); !errors.Is(err, ErrNotFound) {
					t.Fatalf("live: %v", err)
				}
				if n, err := dx.svc.SweepDownloads(ctx); err != nil || n != 1 {
					t.Fatalf("sweep: %d %v", n, err)
				}
				revokedAs(t, dx, dx.alice, id, RevokedAccessRemoved)
				if _, err := dx.svc.ResolveDownload(ctx, id, tok); !errors.Is(err, ErrNotFound) {
					t.Fatalf("signed: %v", err)
				}
			}
		})
	}
}

func TestExpiredShareStopsSignedRequests(t *testing.T) {
	ctx := context.Background()
	dx := newDLFixture(t, nil)
	sh := dx.f.FilmsShare
	expiry := dx.f.Clock.Now().Add(time.Hour).UnixMilli()
	if _, err := dx.f.Access.UpdateShare(ctx, access.Actor{UserID: dx.f.AdminID}, sh.ID, sh.Revision, access.SharePatch{ExpiresAt: &expiry}); err != nil {
		t.Fatal(err)
	}
	d := dx.createDL(dx.alice, DownloadRequest{})
	v := dx.create(dx.alice, CreateRequest{})
	id, tok := tokenOf(t, v.URL)
	dx.f.Clock.Advance(2 * time.Hour)
	if _, err := dx.svc.ResolveSigned(ctx, id, tok); !errors.Is(err, ErrNotFound) {
		t.Fatalf("signed: %v", err)
	}
	if _, err := dx.resolve(d.URL); !errors.Is(err, ErrNotFound) {
		t.Fatalf("download: %v", err)
	}
	revokedAs(t, dx, dx.alice, d.ID, RevokedAccessRemoved)
}
