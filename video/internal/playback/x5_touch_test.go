package playback

import (
	"context"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
)

// A busy writer gate must not stall a signed media request or a session
// read: their activity touches are best effort and bounded.
func TestTouchesDoNotWaitForABusyGate(t *testing.T) {
	fx := newFixture(t)
	v := fx.create(fx.alice, CreateRequest{})
	psid, tok := tokenOf(t, v.URL)
	lastSeen := func() (seen, api int64) {
		if err := fx.f.DB.QueryRow(`SELECT last_seen_at, last_api_at FROM play_sessions WHERE id = ?`, v.ID).Scan(&seen, &api); err != nil {
			t.Fatal(err)
		}
		return seen, api
	}
	seen0, api0 := lastSeen()
	fx.clock.Add(5 * time.Minute) // past the touch throttle
	release, err := db.HoldGate(context.Background(), fx.f.DB)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	for name, call := range map[string]func() error{
		"signed media request": func() error { _, err := fx.svc.ResolveSigned(ctx, psid, tok); return err },
		"session get":          func() error { _, err := fx.svc.Get(ctx, fx.alice, v.ID); return err },
	} {
		start := time.Now()
		err := call()
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("%s waited %v for a busy gate", name, took)
		}
		if err != nil {
			release()
			t.Fatalf("%s with a busy gate: %v", name, err)
		}
	}
	if seen, api := lastSeen(); seen != seen0 || api != api0 {
		t.Errorf("touched while the gate was held: seen %d -> %d, api %d -> %d", seen0, seen, api0, api)
	}
	release()
	if _, err := fx.svc.ResolveSigned(ctx, psid, tok); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.svc.Get(ctx, fx.alice, v.ID); err != nil {
		t.Fatal(err)
	}
	if seen, api := lastSeen(); seen == seen0 || api == api0 {
		t.Errorf("skipped touches not made once the gate was free: seen %d -> %d, api %d -> %d", seen0, seen, api0, api)
	}
}
