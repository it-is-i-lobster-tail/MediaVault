package auth_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey/passkeytest"
)

// TestRefreshConcurrentPresentations: many goroutines present the current
// token and a token two generations old at once. At most one rotation wins,
// the old one never signs in, and a loser that ran after the winner always
// ends the session (the rotated-out token is a replay).
func TestRefreshConcurrentPresentations(t *testing.T) {
	ctx := context.Background()
	for round := range 15 {
		e := newEnv(t, envOpts{file: true})
		t0 := e.login("race", nil, "")
		t1, err := e.s.Refresh(ctx, t0.RefreshToken, "192.0.2.1")
		if err != nil {
			t.Fatal(err)
		}
		type out struct {
			ts  auth.TokenSet
			err error
			old bool
		}
		res := make(chan out, 50)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := range 50 {
			old := i%2 == 1
			tok := t1.RefreshToken
			if old {
				tok = t0.RefreshToken
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				ts, err := e.s.Refresh(ctx, tok, "192.0.2.1")
				res <- out{ts, err, old}
			}()
		}
		close(start)
		wg.Wait()
		close(res)
		wins, reused := 0, 0
		var winner auth.TokenSet
		for r := range res {
			switch {
			case r.err == nil:
				wins++
				winner = r.ts
				if r.old {
					t.Fatalf("round %d: a token that was already rotated out signed in", round)
				}
			case errors.Is(r.err, auth.ErrTokenReused):
				reused++
			case !errors.Is(r.err, auth.ErrUnauthenticated):
				t.Fatalf("round %d: unexpected error %v", round, r.err)
			}
		}
		if wins > 1 {
			t.Fatalf("round %d: %d rotations won", round, wins)
		}
		sessions := e.count(`SELECT COUNT(*) FROM sessions`)
		_, authErr := e.s.Authenticate(ctx, winner.AccessToken)
		switch {
		case reused > 0 && (sessions != 0 || (wins == 1 && authErr == nil)):
			t.Fatalf("round %d: %d replays answered as reuse but %d sessions remain, winner still valid: %v", round, reused, sessions, authErr == nil)
		case reused == 0 && wins == 1 && (sessions != 1 || authErr != nil):
			t.Fatalf("round %d: no replay seen, the winner should hold the one session (sessions %d, err %v)", round, sessions, authErr)
		case wins == 0 && sessions != 0 && reused == 0:
			t.Fatalf("round %d: nobody won and nothing was revoked", round)
		}
	}
}

// TestRefreshReplayRevokesEvenAfterPreRead: a replayed token (known only as
// a previous hash) takes the transaction path and revokes, and the newest
// token then fails.
func TestRefreshReplayRevokesEvenAfterPreRead(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	t0 := e.login("replay", nil, "")
	t1, err := e.s.Refresh(ctx, t0.RefreshToken, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Refresh(ctx, t0.RefreshToken, "192.0.2.1"); !errors.Is(err, auth.ErrTokenReused) {
		t.Fatalf("replay: %v, want ErrTokenReused", err)
	}
	if _, err := e.s.Refresh(ctx, t1.RefreshToken, "192.0.2.1"); !errors.Is(err, auth.ErrUnauthenticated) || errors.Is(err, auth.ErrTokenReused) {
		t.Fatalf("newest token after a revoke: %v, want plain ErrUnauthenticated", err)
	}
	if n := e.count(`SELECT COUNT(*) FROM sessions`); n != 0 {
		t.Fatalf("%d sessions after a replay", n)
	}
}

// TestRefreshDeadTokensNeverSignIn: a disabled user's live token, a signed
// out one and an expired one are refused, whichever of the pre-read or the
// transaction sees them.
func TestRefreshDeadTokensNeverSignIn(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	e.adminLogin("boss")
	a := e.login("a", nil, "")
	b := e.login("b", nil, "")
	c := e.login("c", nil, "")
	dis := true
	if _, err := e.s.UpdateUser(ctx, a.UserID, auth.UserPatch{Disabled: &dis}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.SignOut(ctx, e.principal(b)); err != nil {
		t.Fatal(err)
	}
	e.clk.add(auth.RefreshTTL + 1)
	for name, tok := range map[string]string{"disabled": a.RefreshToken, "signed out": b.RefreshToken, "expired": c.RefreshToken} {
		if _, err := e.s.Refresh(ctx, tok, "192.0.2.1"); !errors.Is(err, auth.ErrUnauthenticated) {
			t.Errorf("%s token: %v, want ErrUnauthenticated", name, err)
		}
	}
}

// TestPasskeyUVRefusalsAreUniformAndWriteNothing: each way the UV rule can
// refuse a sign-in (assertion without UV on a credential stored with UV;
// assertion with UV on a credential stored without) ends in the same error
// text as an unrelated failure, starts no session, leaves the stored counter
// and last-used time alone, and logs neither the credential id nor the user.
func TestPasskeyUVRefusalsAreUniformAndWriteNothing(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	a, _ := registerPasskey(t, e.s, pa)
	var base string
	{
		bad := *a
		bad.Origin = "https://evil.test"
		_, err := passkeySignIn(e.s, &bad)
		if !errors.Is(err, auth.ErrPasskeyFailed) {
			t.Fatalf("baseline failure: %v", err)
		}
		base = err.Error()
	}
	state := func() (n int64, used any, sessions int) {
		if err := e.d.QueryRow(`SELECT sign_count, last_used_at FROM passkeys`).Scan(&n, &used); err != nil {
			t.Fatal(err)
		}
		return n, used, e.count(t, `SELECT COUNT(*) FROM sessions`)
	}
	n0, used0, s0 := state()
	mark := len(e.logs.String())
	try := func(name string, flags byte, soften, storedUV bool) {
		t.Helper()
		if _, err := e.d.Exec(`UPDATE passkeys SET user_verified = ?`, map[bool]int{true: 1, false: 0}[storedUV]); err != nil {
			t.Fatal(err)
		}
		id, opts, err := e.s.PasskeySignInStart(ctx, "192.0.2.1")
		if err != nil {
			t.Fatal(err)
		}
		if soften {
			softenCeremony(t, e)
		}
		a.Flags = flags
		as, err := a.Get(opts.RPID, opts.Challenge)
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("tv"), "192.0.2.9")
		if !errors.Is(err, auth.ErrPasskeyFailed) || err.Error() != base {
			t.Errorf("%s: %v, want the same error as any other failure (%q)", name, err, base)
		}
	}
	try("no UV, stored UV, ceremony required", 0, false, true)
	try("no UV, stored UV, ceremony preferred", 0, true, true)
	try("UV, stored without UV", passkeytest.FlagUV, false, false)
	try("no UV, stored without UV", 0, true, false)
	n1, used1, s1 := state()
	if n1 != n0 || used1 != used0 || s1 != s0 {
		t.Errorf("refusals wrote: sign_count %d->%d, last_used %v->%v, sessions %d->%d", n0, n1, used0, used1, s0, s1)
	}
	logs := e.logs.String()[mark:]
	for _, leak := range []string{passkeytest.B64(a.CredentialID), pa.UserID} {
		if leak != "" && strings.Contains(logs, leak) {
			t.Errorf("the log names a credential id or user (%q):\n%s", leak, logs)
		}
	}
	if !strings.Contains(logs, "passkey sign-in refused") {
		t.Errorf("the refusals were not logged:\n%s", logs)
	}
}
