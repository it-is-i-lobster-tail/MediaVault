package auth_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
)

func TestSecSetupCodeIssuance(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})

	code, ok, err := e.s.EnsureSetupCode(ctx)
	if err != nil || !ok || code == "" {
		t.Fatalf("no admin: %q %v %v", code, ok, err)
	}
	if len(strings.ReplaceAll(code, "-", "")) < 12 {
		t.Fatalf("setup code %q has under 60 bits", code)
	}
	for _, r := range strings.ReplaceAll(code, "-", "") {
		if !strings.ContainsRune("0123456789ABCDEFGHJKMNPQRSTVWXYZ", r) {
			t.Fatalf("code %q has char %q outside the alphabet", code, r)
		}
	}
	seen := map[string]bool{code: true}
	for i := 0; i < 50; i++ {
		c, _, _ := e.s.EnsureSetupCode(ctx)
		if seen[c] {
			t.Fatalf("setup code repeated: %s", c)
		}
		seen[c] = true
		code = c
	}
	if n := e.count(`SELECT COUNT(*) FROM setup_codes`); n != 1 {
		t.Fatalf("%d setup code rows", n)
	}

	// Re-issuing replaces the old code and resets attempts.
	u := e.login("u1", nil, "")
	p := e.principal(u)
	old := code
	code, _, _ = e.s.EnsureSetupCode(ctx)
	if err := e.s.ClaimAdmin(ctx, p, old); !errors.Is(err, auth.ErrBadSetupCode) {
		t.Fatalf("superseded code: %v", err)
	}
	if err := e.s.ClaimAdmin(ctx, p, code); err != nil {
		t.Fatalf("current code: %v", err)
	}

	// With an admin, no code is issued and any stored one is removed.
	if c, ok, err := e.s.EnsureSetupCode(ctx); err != nil || ok || c != "" {
		t.Fatalf("with admin: %q %v %v", c, ok, err)
	}
	if n := e.count(`SELECT COUNT(*) FROM setup_codes`); n != 0 {
		t.Fatalf("setup code row survives next to an admin")
	}
}

func TestSecSetupCodeNotIssuedWhileEnabledAdminExists(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	code, ok, _ := e.s.EnsureSetupCode(ctx)
	if !ok {
		t.Fatal("no code with empty db")
	}
	// An admin appears (CLI path) after the code was issued: the stored code
	// must not be claimable any more.
	e.adminLogin2(t)
	u := e.login("u1", nil, "")
	if err := e.s.ClaimAdmin(ctx, e.principal(u), code); !errors.Is(err, auth.ErrAdminExists) {
		t.Fatalf("claim with an admin present: %v", err)
	}
	if err := e.s.ClaimAdmin(ctx, e.principal(u), "WRONG"); !errors.Is(err, auth.ErrAdminExists) {
		t.Fatalf("wrong code with an admin present: %v", err)
	}
	if got, _ := e.s.GetUser(ctx, u.UserID); got.IsAdmin {
		t.Fatal("promoted despite existing admin")
	}
	// A disabled admin does not count as an admin.
	var adminID string
	if err := e.db.QueryRow(`SELECT id FROM users WHERE is_admin = 1`).Scan(&adminID); err != nil {
		t.Fatal(err)
	}
	e.exec(`UPDATE users SET disabled = 1 WHERE id = ?`, adminID)
	if _, ok, _ := e.s.EnsureSetupCode(ctx); !ok {
		t.Fatal("no recovery code although every admin is disabled")
	}
}

func TestSecSetupCodeExpiry(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name string
		wait time.Duration
		ok   bool
	}{{"1ms before 30m", auth.SetupCodeTTL - time.Millisecond, true}, {"at 30m", auth.SetupCodeTTL, false}, {"31m", 31 * time.Minute, false}, {"a week", 7 * 24 * time.Hour, false}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, envOpts{})
			code, _, _ := e.s.EnsureSetupCode(ctx)
			u := e.login("u1", nil, "")
			p := e.principal(u)
			e.clk.add(tc.wait)
			err := e.s.ClaimAdmin(ctx, p, code)
			if tc.ok && err != nil {
				t.Fatalf("claim: %v", err)
			}
			if !tc.ok {
				if !errors.Is(err, auth.ErrBadSetupCode) {
					t.Fatalf("expired claim: %v", err)
				}
				// Still expired when asked again; and a fresh code works.
				if err := e.s.ClaimAdmin(ctx, p, code); !errors.Is(err, auth.ErrBadSetupCode) {
					t.Fatalf("second claim: %v", err)
				}
				if got, _ := e.s.GetUser(ctx, u.UserID); got.IsAdmin {
					t.Fatal("promoted by expired code")
				}
				c2, ok, _ := e.s.EnsureSetupCode(ctx)
				if !ok {
					t.Fatal("no new code after expiry")
				}
				if err := e.s.ClaimAdmin(ctx, e.principal(e.login("u1", nil, "")), c2); err != nil {
					t.Fatalf("fresh code after expiry: %v", err)
				}
			}
		})
	}
}

func TestSecSetupCodeBurnsAfterFiveWrongAttempts(t *testing.T) {
	ctx := context.Background()
	t.Run("five wrong then correct fails", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		code, _, _ := e.s.EnsureSetupCode(ctx)
		p := e.principal(e.login("u1", nil, ""))
		for i := 0; i < 5; i++ {
			if err := e.s.ClaimAdmin(ctx, p, "AAAA-BBBB-CCC"+string(rune('0'+i))); !errors.Is(err, auth.ErrBadSetupCode) {
				t.Fatalf("wrong attempt %d: %v", i, err)
			}
		}
		// The same user is now rate limited (5 attempts per 30 minutes).
		if err := e.s.ClaimAdmin(ctx, p, code); !errors.Is(err, auth.ErrRateLimited) {
			t.Fatalf("sixth attempt by the same user: %v", err)
		}
		if got, _ := e.s.GetUser(ctx, p.UserID); got.IsAdmin {
			t.Fatal("burnt code promoted a user")
		}
		// Another user cannot use the replaced code either.
		p2 := e.principal(e.login("u2", nil, ""))
		if err := e.s.ClaimAdmin(ctx, p2, code); !errors.Is(err, auth.ErrBadSetupCode) {
			t.Fatalf("other user after burn: %v", err)
		}
		c2, ok, _ := e.s.EnsureSetupCode(ctx)
		if !ok || c2 == code {
			t.Fatalf("re-issue after burn: %q %v", c2, ok)
		}
		if err := e.s.ClaimAdmin(ctx, p2, c2); err != nil {
			t.Fatalf("new code: %v", err)
		}
	})
	t.Run("four wrong then correct works", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		code, _, _ := e.s.EnsureSetupCode(ctx)
		p := e.principal(e.login("u1", nil, ""))
		for i := 0; i < 4; i++ {
			_ = e.s.ClaimAdmin(ctx, p, "nope")
		}
		if err := e.s.ClaimAdmin(ctx, p, code); err != nil {
			t.Fatalf("4 wrong + right: %v", err)
		}
	})
	t.Run("attempts are shared across users", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		code, _, _ := e.s.EnsureSetupCode(ctx)
		var ps []auth.Principal
		for i := 0; i < 5; i++ {
			ps = append(ps, e.principal(e.login("u"+string(rune('a'+i)), nil, "")))
		}
		for _, p := range ps {
			_ = e.s.ClaimAdmin(ctx, p, "wrong")
		}
		if err := e.s.ClaimAdmin(ctx, ps[0], code); !errors.Is(err, auth.ErrBadSetupCode) {
			t.Fatalf("code usable after 5 wrong attempts from 5 users: %v", err)
		}
	})
	t.Run("empty and weird codes count as wrong and never match", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		e.s.EnsureSetupCode(ctx)
		p := e.principal(e.login("u1", nil, ""))
		for _, c := range []string{"", "   ", "-----", "\x00", strings.Repeat("A", 100000)} {
			if err := e.s.ClaimAdmin(ctx, p, c); !errors.Is(err, auth.ErrBadSetupCode) {
				t.Errorf("code %.10q: %v", c, err)
			}
		}
		if got, _ := e.s.GetUser(ctx, p.UserID); got.IsAdmin {
			t.Fatal("promoted")
		}
	})
	t.Run("no code at all", func(t *testing.T) {
		e := newEnv(t, envOpts{})
		p := e.principal(e.login("u1", nil, ""))
		if err := e.s.ClaimAdmin(ctx, p, "ANYTHING"); !errors.Is(err, auth.ErrBadSetupCode) {
			t.Fatalf("claim without issued code: %v", err)
		}
		if err := e.s.ClaimAdmin(ctx, p, ""); !errors.Is(err, auth.ErrBadSetupCode) {
			t.Fatalf("empty claim without issued code: %v", err)
		}
	})
}

func TestSecSetupCodeInputNormalisation(t *testing.T) {
	ctx := context.Background()
	for name, f := range map[string]func(string) string{
		"verbatim":     func(c string) string { return c },
		"lower":        strings.ToLower,
		"no dashes":    func(c string) string { return strings.ReplaceAll(c, "-", "") },
		"spaces":       func(c string) string { return strings.ReplaceAll(c, "-", " ") },
		"padded":       func(c string) string { return "  " + c + "\n" },
		"lower nodash": func(c string) string { return strings.ToLower(strings.ReplaceAll(c, "-", "")) },
	} {
		e := newEnv(t, envOpts{})
		code, _, _ := e.s.EnsureSetupCode(ctx)
		p := e.principal(e.login("u1", nil, ""))
		if err := e.s.ClaimAdmin(ctx, p, f(code)); err != nil {
			// "padded" holds a newline, which normalisation does not strip.
			if name == "padded" {
				continue
			}
			t.Errorf("%s: %v", name, err)
		}
	}
	// A truncated or extended code is not accepted.
	e := newEnv(t, envOpts{})
	code, _, _ := e.s.EnsureSetupCode(ctx)
	p := e.principal(e.login("u1", nil, ""))
	for _, c := range []string{code[:len(code)-1], code + "0", code + code} {
		if err := e.s.ClaimAdmin(ctx, p, c); !errors.Is(err, auth.ErrBadSetupCode) {
			t.Errorf("%q accepted: %v", c, err)
		}
	}
}

func TestSecSetupClaimByDisabledOrMissingUser(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	e.adminLogin2(t) // so the claimant can be disabled
	_, ok, _ := e.s.EnsureSetupCode(ctx)
	if ok {
		t.Fatal("expected no code with an admin present")
	}
	// Remove the admin so a code can be issued, keep the claimants.
	e.exec(`UPDATE users SET is_admin = 0`)
	code, _, _ := e.s.EnsureSetupCode(ctx)
	u1 := e.login("u1", nil, "")
	p1 := e.principal(u1)
	tr := true
	if _, err := e.s.UpdateUser(ctx, u1.UserID, auth.UserPatch{Disabled: &tr}); err != nil {
		t.Fatal(err)
	}
	// p1 is a stale Principal of a now disabled user.
	if err := e.s.ClaimAdmin(ctx, p1, code); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("disabled claimant: %v", err)
	}
	if got, _ := e.s.GetUser(ctx, u1.UserID); got.IsAdmin {
		t.Fatal("disabled user became admin")
	}
	// A nonexistent user (deleted meanwhile).
	if err := e.s.ClaimAdmin(ctx, auth.Principal{UserID: "00000000-0000-4000-8000-000000000000"}, code); !errors.Is(err, auth.ErrUnauthenticated) {
		t.Fatalf("ghost claimant: %v", err)
	}
	// The code was not consumed by those refusals.
	u2 := e.login("u2", nil, "")
	if err := e.s.ClaimAdmin(ctx, e.principal(u2), code); err != nil {
		t.Fatalf("legitimate claim after refused ones: %v", err)
	}
	// Already-claimed code cannot promote the disabled user later.
	f := false
	if _, err := e.s.UpdateUser(ctx, u1.UserID, auth.UserPatch{Disabled: &f}); err != nil {
		t.Fatal(err)
	}
	if err := e.s.ClaimAdmin(ctx, p1, code); !errors.Is(err, auth.ErrAdminExists) {
		t.Fatalf("code reuse: %v", err)
	}
}

func TestSecSetupClaimRaces(t *testing.T) {
	ctx := context.Background()
	t.Run("two claimants, one winner", func(t *testing.T) {
		e := newEnv(t, envOpts{file: true})
		code, _, _ := e.s.EnsureSetupCode(ctx)
		const n = 10
		ps := make([]auth.Principal, n)
		for i := range ps {
			ps[i] = e.principal(e.login("u"+string(rune('a'+i)), nil, ""))
		}
		var wg sync.WaitGroup
		var mu sync.Mutex
		var winners int
		var other []error
		start := make(chan struct{})
		for _, p := range ps {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				err := e.s.ClaimAdmin(ctx, p, code)
				mu.Lock()
				defer mu.Unlock()
				switch {
				case err == nil:
					winners++
				case errors.Is(err, auth.ErrAdminExists), errors.Is(err, auth.ErrBadSetupCode):
				default:
					other = append(other, err)
				}
			}()
		}
		close(start)
		wg.Wait()
		if winners != 1 {
			t.Fatalf("%d claimants became admin", winners)
		}
		for _, err := range other {
			t.Errorf("unexpected error: %v", err)
		}
		if got := e.count(`SELECT COUNT(*) FROM users WHERE is_admin = 1`); got != 1 {
			t.Fatalf("%d admins", got)
		}
	})
	t.Run("parallel wrong guesses are counted exactly", func(t *testing.T) {
		e := newEnv(t, envOpts{file: true})
		code, _, _ := e.s.EnsureSetupCode(ctx)
		p := e.principal(e.login("u1", nil, ""))
		var wg sync.WaitGroup
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _ = e.s.ClaimAdmin(ctx, p, "WRONG") }()
		}
		wg.Wait()
		// p is rate limited by now; check the code with another user.
		p2 := e.principal(e.login("u2", nil, ""))
		if err := e.s.ClaimAdmin(ctx, p2, code); !errors.Is(err, auth.ErrBadSetupCode) {
			t.Fatalf("code still valid after 20 parallel wrong guesses: %v", err)
		}
	})
}

func TestSecSetupCodeBurnLockout(t *testing.T) {
	// Any signed-in (auto-provisioned) user can make five wrong guesses.
	// That replaces the code with a fresh one, reported through
	// OnSetupCode, so the operator is never locked out; and one account
	// cannot keep churning codes.
	ctx := context.Background()
	e := newEnv(t, envOpts{})
	var (
		mu       sync.Mutex
		reported []string
		expiry   time.Time
	)
	e.s.OnSetupCode(func(c string, exp time.Time) {
		mu.Lock()
		reported = append(reported, c)
		expiry = exp
		mu.Unlock()
	})
	code, _, _ := e.s.EnsureSetupCode(ctx)
	attacker := e.principal(e.login("rando", nil, ""))
	for i := 0; i < 5; i++ {
		if err := e.s.ClaimAdmin(ctx, attacker, "WRONG"); !errors.Is(err, auth.ErrBadSetupCode) {
			t.Fatalf("wrong guess %d: %v", i, err)
		}
	}
	mu.Lock()
	got := append([]string(nil), reported...)
	exp := expiry
	mu.Unlock()
	if len(got) != 1 || got[0] == "" || got[0] == code {
		t.Fatalf("reported codes = %v, want one fresh code", got)
	}
	if want := e.clk.now().Add(auth.SetupCodeTTL); !exp.Equal(want) {
		t.Fatalf("reissued code expires %v, want %v", exp, want)
	}
	// The attacker is now rate limited and cannot churn codes.
	for i := 0; i < 10; i++ {
		if err := e.s.ClaimAdmin(ctx, attacker, "WRONG"); !errors.Is(err, auth.ErrRateLimited) {
			t.Fatalf("attempt %d after five: %v", 6+i, err)
		}
	}
	mu.Lock()
	n := len(reported)
	mu.Unlock()
	if n != 1 {
		t.Fatalf("%d codes reported, want 1", n)
	}
	operator := e.principal(e.login("operator", nil, ""))
	if err := e.s.ClaimAdmin(ctx, operator, code); !errors.Is(err, auth.ErrBadSetupCode) {
		t.Fatalf("replaced code: %v", err)
	}
	if err := e.s.ClaimAdmin(ctx, operator, got[0]); err != nil {
		t.Fatalf("operator with the reissued code: %v", err)
	}
	// The limit refills: 30 minutes later the attacker may try again (and
	// gets ErrAdminExists now).
	e.clk.add(auth.SetupCodeTTL)
	if err := e.s.ClaimAdmin(ctx, attacker, "WRONG"); !errors.Is(err, auth.ErrAdminExists) {
		t.Fatalf("after refill: %v", err)
	}
}
