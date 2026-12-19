package auth_test

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

func TestSecRefreshRotatesBothTokens(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts := e.login("u1", nil, "")
	e.clk.add(time.Minute)
	ts2, err := e.s.Refresh(ctx, ts.RefreshToken, "198.51.100.1")
	if err != nil {
		t.Fatal(err)
	}
	if ts2.AccessToken == ts.AccessToken || ts2.RefreshToken == ts.RefreshToken {
		t.Fatal("refresh must rotate both tokens")
	}
	if ts2.SessionID != ts.SessionID || ts2.DeviceID != ts.DeviceID || ts2.UserID != ts.UserID {
		t.Fatalf("identity changed on rotation: %+v vs %+v", ts, ts2)
	}
	if ts2.AccessExpiresAt != e.clk.now().Add(auth.AccessTTL).UnixMilli() || ts2.RefreshExpiresAt != e.clk.now().Add(auth.RefreshTTL).UnixMilli() {
		t.Fatalf("expiries not extended from refresh time: %+v", ts2)
	}
	// The old access token lives on only for the grace
	// (TestSecPreviousAccessTokenGrace), not for its remaining minutes.
	e.clk.add(auth.AccessGrace)
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("old access token survived rotation: %v", err)
	}
	if _, err := e.s.Authenticate(ctx, ts2.AccessToken); err != nil {
		t.Fatal(err)
	}
	if evs := e.revokedEvents(); len(evs) != 0 {
		t.Fatalf("plain rotation fired the revoke hook: %v", evs)
	}
	// IP recorded on the device.
	devs, err := e.s.ListDevices(ctx, ts.UserID)
	if err != nil || len(devs) != 1 || devs[0].LastIP != "198.51.100.1" {
		t.Fatalf("devices = %+v, %v", devs, err)
	}
}

// After a refresh the replaced access token stays accepted until the earlier
// of its own expiry and AccessGrace later, and only until the next refresh,
// so at most two access tokens ever work for one session.
func TestSecPreviousAccessTokenGrace(t *testing.T) {
	ctx := context.Background()
	refresh := func(e *env, ts auth.TokenSet) auth.TokenSet {
		t.Helper()
		next, err := e.s.Refresh(ctx, ts.RefreshToken, "")
		if err != nil {
			t.Fatal(err)
		}
		return next
	}
	accepted := func(e *env, label, tok string, want bool) {
		t.Helper()
		_, err := e.s.Authenticate(ctx, tok)
		if want && err != nil {
			t.Fatalf("%s: refused: %v", label, err)
		}
		if !want && !errors.Is(err, auth.ErrUnauthenticated) {
			t.Fatalf("%s: accepted (%v)", label, err)
		}
	}

	t.Run("grace", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts1 := e.login("u1", nil, "")
		ts2 := refresh(e, ts1)
		accepted(e, "right after refresh", ts1.AccessToken, true)
		e.clk.add(auth.AccessGrace - time.Millisecond)
		accepted(e, "last ms of the grace", ts1.AccessToken, true)
		e.clk.add(time.Millisecond)
		accepted(e, "end of the grace", ts1.AccessToken, false)
		accepted(e, "new token", ts2.AccessToken, true)
	})

	t.Run("own expiry inside the grace", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts1 := e.login("u1", nil, "")
		e.clk.add(auth.AccessTTL - 3*time.Second)
		refresh(e, ts1)
		e.clk.t = time.UnixMilli(ts1.AccessExpiresAt - 1)
		accepted(e, "1 ms before its expiry", ts1.AccessToken, true)
		e.clk.t = time.UnixMilli(ts1.AccessExpiresAt)
		accepted(e, "at its expiry", ts1.AccessToken, false)
	})

	t.Run("second refresh retires the first token", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts1 := e.login("u1", nil, "")
		ts2 := refresh(e, ts1)
		ts3 := refresh(e, ts2)
		accepted(e, "first token", ts1.AccessToken, false)
		accepted(e, "second token", ts2.AccessToken, true)
		accepted(e, "third token", ts3.AccessToken, true)
	})

	t.Run("reuse ends both", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts1 := e.login("u1", nil, "")
		ts2 := refresh(e, ts1)
		if _, err := e.s.Refresh(ctx, ts1.RefreshToken, ""); !errors.Is(err, auth.ErrTokenReused) {
			t.Fatalf("reuse: %v", err)
		}
		accepted(e, "previous token", ts1.AccessToken, false)
		accepted(e, "current token", ts2.AccessToken, false)
	})

	t.Run("sign-out ends both", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts1 := e.login("u1", nil, "")
		ts2 := refresh(e, ts1)
		if err := e.s.SignOut(ctx, e.principal(ts1)); err != nil {
			t.Fatal(err)
		}
		accepted(e, "previous token", ts1.AccessToken, false)
		accepted(e, "current token", ts2.AccessToken, false)
	})

	t.Run("disabling the user ends both", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts1 := e.login("u1", nil, "")
		ts2 := refresh(e, ts1)
		disabled := true
		if _, err := e.s.UpdateUser(ctx, ts1.UserID, auth.UserPatch{Disabled: &disabled}); err != nil {
			t.Fatal(err)
		}
		accepted(e, "previous token", ts1.AccessToken, false)
		accepted(e, "current token", ts2.AccessToken, false)
	})
}

func TestSecRefreshReuseRevokesEverything(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts1 := e.login("u1", nil, "")
	ts2, err := e.s.Refresh(ctx, ts1.RefreshToken, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.Refresh(ctx, ts1.RefreshToken, "203.0.113.5")
	if !errors.Is(err, auth.ErrTokenReused) {
		t.Fatalf("reuse: %v", err)
	}
	if !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatal("ErrTokenReused must also match ErrUnauthenticated for handlers that only know kinds")
	}
	if evs := e.revokedEvents(); len(evs) != 1 || evs[0].session != ts1.SessionID || evs[0].device != ts1.DeviceID {
		t.Fatalf("hook events = %v", evs)
	}
	if _, err := e.s.Authenticate(ctx, ts2.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("new access token alive after reuse: %v", err)
	}
	// The legitimate holder's refresh now fails with the plain error, not
	// "reused" (the session is gone), and nothing fires twice.
	_, err = e.s.Refresh(ctx, ts2.RefreshToken, "")
	if !errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrTokenReused) {
		t.Fatalf("refresh of revoked session: %v", err)
	}
	// Replaying the stolen one again is just unknown now.
	if _, err := e.s.Refresh(ctx, ts1.RefreshToken, ""); errors.Is(err, auth.ErrTokenReused) || !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("second replay: %v", err)
	}
	if n := len(e.revokedEvents()); n != 1 {
		t.Fatalf("hook fired %d times", n)
	}
	// The device row survives so the user can sign in again on it.
	if devs, _ := e.s.ListDevices(ctx, ts1.UserID); len(devs) != 1 || devs[0].SignedIn {
		t.Fatalf("devices after reuse revoke = %+v", devs)
	}
	// Garbage is plain unauthenticated, never "reused".
	if _, err := e.s.Refresh(ctx, "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ""); errors.Is(err, auth.ErrTokenReused) || !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("unknown token: %v", err)
	}
}

// A token two generations old is no longer remembered: it is rejected, but it
// does not trip the reuse alarm and the live session survives. This pins
// current behaviour (see report): only one previous hash is kept.
func TestSecRefreshTwoGenerationsOld(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	r0 := e.login("u1", nil, "")
	r1, _ := e.s.Refresh(ctx, r0.RefreshToken, "")
	r2, err := e.s.Refresh(ctx, r1.RefreshToken, "")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.Refresh(ctx, r0.RefreshToken, "")
	if !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("two-generation-old token: %v", err)
	}
	if errors.Is(err, auth.ErrTokenReused) {
		t.Log("two-generation-old token now trips reuse detection")
	}
	// Whatever the detection policy, the old token must never mint tokens.
	if _, err := e.s.Authenticate(ctx, r0.AccessToken); err == nil {
		t.Fatal("generation-0 access token works")
	}
	if errors.Is(err, auth.ErrTokenReused) {
		return
	}
	if _, err := e.s.Authenticate(ctx, r2.AccessToken); err != nil {
		t.Fatalf("live session killed by an ancient token: %v", err)
	}
}

func TestSecRefreshExpiryBoundary(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		delta int64
		ok    bool
	}{{"1ms before", -1, true}, {"at expiry", 0, false}, {"after", 1, false}, {"a year later", 365 * 24 * 3600 * 1000, false}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{})
			ts := e.login("u1", nil, "")
			e.clk.t = time.UnixMilli(ts.RefreshExpiresAt + tc.delta)
			_, err := e.s.Refresh(ctx, ts.RefreshToken, "")
			if tc.ok && err != nil {
				t.Fatalf("refresh: %v", err)
			}
			if !tc.ok && !errors.Is(err, auth.ErrUnauthenticated) {
				t.Fatalf("refresh after expiry: %v", err)
			}
			if !tc.ok {
				if _, err := e.s.Authenticate(ctx, ts.AccessToken); err == nil {
					t.Fatal("access token valid past its refresh token's death")
				}
			}
		})
	}
}

func TestSecRefreshDisabledAndDeletedUser(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	ts := e.login("u1", nil, "")

	// Disabled behind the service's back (no session revocation): refresh
	// and authenticate must still refuse.
	e.exec(`UPDATE users SET disabled = 1 WHERE id = ?`, ts.UserID)
	if _, err := e.s.Refresh(ctx, ts.RefreshToken, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("refresh for disabled user: %v", err)
	}
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("authenticate for disabled user: %v", err)
	}
	// Re-enabled: the failed refresh must not have rotated or burned tokens.
	e.exec(`UPDATE users SET disabled = 0 WHERE id = ?`, ts.UserID)
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); err != nil {
		t.Fatalf("re-enabled user's token: %v", err)
	}

	// Deleted through the service.
	e2 := newEnv(t, envOpts{})
	admin, _ := e2.adminLogin("admin")
	_ = admin
	victim := e2.login("victim", nil, "")
	if err := e2.s.DeleteUser(ctx, victim.UserID); err != nil {
		t.Fatal(err)
	}
	if _, err := e2.s.Refresh(ctx, victim.RefreshToken, ""); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("refresh for deleted user: %v", err)
	}
	if _, err := e2.s.Authenticate(ctx, victim.AccessToken); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("authenticate for deleted user: %v", err)
	}
}

func TestSecConcurrentRefreshNeverTwoValidSets(t *testing.T) {
	for _, file := range []bool{false, true} {
		name := "memory"
		if file {
			name = "file"
		}
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			for round := 0; round < 5; round++ {
				e := newEnv(t, envOpts{file: file})
				ts := e.login("u1", nil, "")
				const n = 20
				var (
					wg      sync.WaitGroup
					mu      sync.Mutex
					wins    []auth.TokenSet
					reused  int
					unauth  int
					other   []error
					startCh = make(chan struct{})
				)
				for i := 0; i < n; i++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-startCh
						got, err := e.s.Refresh(ctx, ts.RefreshToken, "")
						mu.Lock()
						defer mu.Unlock()
						switch {
						case err == nil:
							wins = append(wins, got)
						case errors.Is(err, auth.ErrTokenReused):
							reused++
						case errors.Is(err, auth.ErrUnauthenticated):
							unauth++
						default:
							other = append(other, err)
						}
					}()
				}
				close(startCh)
				wg.Wait()
				if len(wins) > 1 {
					t.Fatalf("%d goroutines got tokens from one refresh token", len(wins))
				}
				for _, err := range other {
					t.Errorf("concurrent refresh returned an internal error (client would see 500): %v", err)
				}
				// Count token sets that authenticate afterwards.
				valid := 0
				for _, w := range wins {
					if _, err := e.s.Authenticate(ctx, w.AccessToken); err == nil {
						valid++
					}
				}
				if valid > 1 {
					t.Fatalf("%d valid token sets", valid)
				}
				if len(wins) == 1 && reused == 0 && valid != 1 {
					t.Fatalf("winner has no valid tokens and nobody saw reuse (valid=%d)", valid)
				}
				// Reuse (if any) fires the hook exactly once for the session.
				evs := e.revokedEvents()
				if reused > 0 && len(evs) != 1 {
					t.Fatalf("reuse detected %d times, hook fired %d times", reused, len(evs))
				}
				if reused == 0 && len(evs) != 0 {
					t.Fatalf("hook fired %d times without reuse", len(evs))
				}
			}
		})
	}
}

func TestSecRevocationHooksFireExactlyOnce(t *testing.T) {
	ctx := context.Background()

	type scenario struct {
		name string
		run  func(e *env) (want []revokedEv)
	}
	scenarios := []scenario{
		{"sign-out", func(e *env) []revokedEv {
			ts := e.login("u1", nil, "")
			if err := e.s.SignOut(ctx, e.principal(ts)); err != nil {
				t.Fatal(err)
			}
			return []revokedEv{{ts.SessionID, ts.DeviceID}}
		}},
		{"device revoke by owner", func(e *env) []revokedEv {
			ts := e.login("u1", nil, "")
			if err := e.s.RevokeDevice(ctx, e.principal(ts), ts.DeviceID); err != nil {
				t.Fatal(err)
			}
			return []revokedEv{{ts.SessionID, ts.DeviceID}}
		}},
		{"device revoke by admin", func(e *env) []revokedEv {
			_, admin := e.adminLogin("admin")
			ts := e.login("u1", nil, "")
			if err := e.s.RevokeDevice(ctx, admin, ts.DeviceID); err != nil {
				t.Fatal(err)
			}
			return []revokedEv{{ts.SessionID, ts.DeviceID}}
		}},
		{"reuse detection", func(e *env) []revokedEv {
			ts := e.login("u1", nil, "")
			if _, err := e.s.Refresh(ctx, ts.RefreshToken, ""); err != nil {
				t.Fatal(err)
			}
			if _, err := e.s.Refresh(ctx, ts.RefreshToken, ""); !errors.Is(err, auth.ErrTokenReused) {
				t.Fatal(err)
			}
			return []revokedEv{{ts.SessionID, ts.DeviceID}}
		}},
		{"user disabled", func(e *env) []revokedEv {
			e.adminLogin("admin")
			ts := e.login("u1", nil, "")
			ts2 := e.login("u1", nil, "") // second device
			tr := true
			if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{Disabled: &tr}); err != nil {
				t.Fatal(err)
			}
			return []revokedEv{{ts.SessionID, ts.DeviceID}, {ts2.SessionID, ts2.DeviceID}}
		}},
		{"user deleted", func(e *env) []revokedEv {
			e.adminLogin("admin")
			ts := e.login("u1", nil, "")
			if err := e.s.DeleteUser(ctx, ts.UserID); err != nil {
				t.Fatal(err)
			}
			return []revokedEv{{ts.SessionID, ts.DeviceID}}
		}},
		{"replaced by sign-in on same device", func(e *env) []revokedEv {
			ts := e.login("u1", nil, "")
			ts2 := e.login("u1", nil, ts.DeviceID)
			_ = ts2
			return []revokedEv{{ts.SessionID, ts.DeviceID}}
		}},
	}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{})
			want := sc.run(e)
			evs := e.revokedEvents()
			if !sameEvents(evs, want) {
				t.Fatalf("hook events = %v, want exactly %v", evs, want)
			}
		})
	}

	t.Run("rotation and device-less revoke fire nothing", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts := e.login("u1", nil, "")
		for i := 0; i < 3; i++ {
			var err error
			if ts, err = e.s.Refresh(ctx, ts.RefreshToken, ""); err != nil {
				t.Fatal(err)
			}
		}
		if evs := e.revokedEvents(); len(evs) != 0 {
			t.Fatalf("rotation fired %v", evs)
		}
		// Signed-out device has no session: revoking it fires nothing.
		p := e.principal(ts)
		if err := e.s.SignOut(ctx, p); err != nil {
			t.Fatal(err)
		}
		e.resetRevoked()
		if err := e.s.RevokeDevice(ctx, p, ts.DeviceID); err != nil {
			t.Fatal(err)
		}
		if evs := e.revokedEvents(); len(evs) != 0 {
			t.Fatalf("revoking a device with no session fired %v", evs)
		}
	})

	t.Run("sign-out twice", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		ts := e.login("u1", nil, "")
		p := e.principal(ts)
		if err := e.s.SignOut(ctx, p); err != nil {
			t.Fatal(err)
		}
		// e.g. a retried request holding a stale Principal: idempotent.
		if err := e.s.SignOut(ctx, p); err != nil {
			t.Fatalf("second sign-out: %v", err)
		}
		if n := len(e.revokedEvents()); n != 1 {
			t.Fatalf("sign-out twice fired %d events, want 1", n)
		}
	})
}

func sameEvents(got, want []revokedEv) bool {
	if len(got) != len(want) {
		return false
	}
	used := make([]bool, len(want))
	for _, g := range got {
		found := false
		for i, w := range want {
			if !used[i] && g == w {
				used[i], found = true, true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// TestRefreshUnknownTokenSkipsWriteGate: a malformed or unknown refresh token
// is answered from a plain read while a writer holds the write gate, so a
// flood of guesses does not queue behind writers; a live token still waits
// for its turn and rotates.
func TestRefreshUnknownTokenSkipsWriteGate(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{file: true}) // a file, so reads have connections of their own
	live := e.login("u1", nil, "")
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- db.Tx(ctx, e.db, func(*sql.Tx) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	for _, tok := range []string{strings.Repeat("A", 43), "short"} {
		c, cancel := context.WithTimeout(ctx, 2*time.Second)
		_, err := e.s.Refresh(c, tok, "198.51.100.1")
		cancel()
		if !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("refresh with %q while the gate is held: %v, want ErrUnauthenticated at once", tok, err)
		}
	}
	got := make(chan error, 1)
	go func() {
		_, err := e.s.Refresh(ctx, live.RefreshToken, "198.51.100.1")
		got <- err
	}()
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil {
		t.Fatalf("live token after the writer finished: %v", err)
	}
}
