package auth_test

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
)

// hookRecorder is a SessionEndHook that records, for every call, the
// sessions and whether their rows were still there inside the
// transaction, and counts the after functions that ran.
type hookRecorder struct {
	mu     sync.Mutex
	calls  [][]string
	inTx   []bool
	afters int
	fail   error
}

func (h *hookRecorder) hook(ctx context.Context, tx *sql.Tx, ids []string) (func(), error) {
	all := true
	for _, id := range ids {
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sessions WHERE id = ?`, id).Scan(&n); err != nil || n != 1 {
			all = false
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls = append(h.calls, slices.Clone(ids))
	h.inTx = append(h.inTx, all)
	if h.fail != nil {
		return nil, h.fail
	}
	return func() { h.mu.Lock(); h.afters++; h.mu.Unlock() }, nil
}

// take returns and clears what was recorded.
func (h *hookRecorder) take() (calls [][]string, inTx []bool, afters int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	calls, inTx, afters = h.calls, h.inTx, h.afters
	h.calls, h.inTx, h.afters = nil, nil, 0
	return
}

// TestSecSessionEndHook: every way an auth session ends tells the hook
// inside the deleting transaction, while the rows still exist, and runs
// its after function once the transaction has committed.
func TestSecSessionEndHook(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	h := &hookRecorder{}
	e.s.BeforeSessionsEnd(h.hook)
	want := func(label string, ids ...string) {
		t.Helper()
		calls, inTx, afters := h.take()
		var got []string
		for _, c := range calls {
			got = append(got, c...)
		}
		slices.Sort(got)
		slices.Sort(ids)
		if !slices.Equal(got, ids) {
			t.Errorf("%s: hook saw %v, want %v", label, got, ids)
		}
		for i, ok := range inTx {
			if !ok {
				t.Errorf("%s: call %d ran after the session rows were gone", label, i)
			}
		}
		if afters != len(calls) {
			t.Errorf("%s: %d after functions ran for %d calls", label, afters, len(calls))
		}
	}

	// Sign-out.
	ts := e.login("u1", nil, "")
	if err := e.s.SignOut(ctx, e.principal(ts)); err != nil {
		t.Fatal(err)
	}
	want("sign-out", ts.SessionID)

	// A new sign-in on the same device replaces the session.
	ts = e.login("u1", nil, "")
	ts2 := e.login("u1", nil, ts.DeviceID)
	want("replacement", ts.SessionID)

	// Refresh-token reuse ends the session.
	if _, err := e.s.Refresh(ctx, ts2.RefreshToken, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Refresh(ctx, ts2.RefreshToken, ""); !errors.Is(err, auth.ErrTokenReused) {
		t.Fatalf("reuse: %v", err)
	}
	calls, _, _ := h.take()
	if len(calls) == 0 || !slices.Contains(slices.Concat(calls...), ts2.SessionID) {
		t.Errorf("reuse: hook saw %v, want %s", calls, ts2.SessionID)
	}

	// Device revoke by the owner.
	ts = e.login("u1", nil, "dev-2")
	p := e.principal(ts)
	if err := e.s.RevokeDevice(ctx, p, p.DeviceID); err != nil {
		t.Fatal(err)
	}
	want("device revoke", ts.SessionID)

	// Disabling and deleting a user end all their sessions.
	e.adminLogin("root")
	a := e.login("u2", nil, "dev-a")
	b := e.login("u2", nil, "dev-b")
	h.take()
	yes := true
	if _, err := e.s.UpdateUser(ctx, a.UserID, auth.UserPatch{Disabled: &yes}); err != nil {
		t.Fatal(err)
	}
	want("disable", a.SessionID, b.SessionID)
	c := e.login("u3", nil, "dev-c")
	h.take()
	if err := e.s.DeleteUser(ctx, c.UserID); err != nil {
		t.Fatal(err)
	}
	want("delete", c.SessionID)

	// Expired sessions are purged through the hook too.
	d := e.login("u4", nil, "dev-d")
	h.take()
	e.clk.add(auth.RefreshTTL + time.Minute)
	if err := e.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
	calls, _, afters := h.take()
	if !slices.Contains(slices.Concat(calls...), d.SessionID) || afters != len(calls) {
		t.Errorf("purge: hook saw %v (%d afters), want %s among them", calls, afters, d.SessionID)
	}
}

// TestSecSessionEndHookErrorRollsBack: a failing hook keeps the session.
func TestSecSessionEndHookErrorRollsBack(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	h := &hookRecorder{fail: errors.New("hook failed")}
	e.s.BeforeSessionsEnd(h.hook)
	ts := e.login("u1", nil, "")
	if err := e.s.SignOut(ctx, e.principal(ts)); err == nil {
		t.Fatal("sign-out succeeded with a failing hook")
	}
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); err != nil {
		t.Fatalf("the session went despite the rollback: %v", err)
	}
	if _, _, afters := h.take(); afters != 0 {
		t.Fatalf("%d after functions ran for a rolled-back end", afters)
	}
}
