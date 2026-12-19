package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// A busy writer gate must not stall authentication: the device's last
// seen touch is best effort, bounded, and skipped while the gate is held.
func TestAuthenticateDoesNotWaitForABusyGate(t *testing.T) {
	for _, file := range []bool{false, true} {
		e := newEnv(t, envOpts{file: file})
		ts := e.login("sub-touch", nil, "dev-touch")
		seen := func() int64 {
			var v int64
			if err := e.db.QueryRow(`SELECT last_seen_at FROM devices WHERE id = ?`, ts.DeviceID).Scan(&v); err != nil {
				t.Fatal(err)
			}
			return v
		}
		before := seen()
		e.clk.add(2 * time.Minute) // past the touch throttle
		if _, err := e.s.AuthenticateReadOnly(t.Context(), ts.AccessToken); err != nil || seen() != before {
			t.Fatal("read-only authentication failed or touched device")
		}
		release, err := db.HoldGate(context.Background(), e.db)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		start := time.Now()
		_, err = e.s.Authenticate(ctx, ts.AccessToken)
		took := time.Since(start)
		cancel()
		if err != nil {
			release()
			t.Fatalf("file=%v: authenticate with a busy gate: %v", file, err)
		}
		if took > 3*time.Second {
			t.Errorf("file=%v: authenticate waited %v for a busy gate", file, took)
		}
		if got := seen(); got != before {
			t.Errorf("file=%v: last_seen_at written while the gate was held: %d -> %d", file, before, got)
		}
		release()
		if _, err := e.s.Authenticate(context.Background(), ts.AccessToken); err != nil {
			t.Fatal(err)
		}
		if got := seen(); got == before {
			t.Errorf("file=%v: the skipped touch was not made once the gate was free", file)
		}
	}
}
