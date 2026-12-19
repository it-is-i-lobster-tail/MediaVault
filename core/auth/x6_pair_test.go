package auth_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

var x6tv = auth.DeviceParams{Name: "Living room", Platform: "tvos", AppVersion: "1.0"}

func TestX6PairUserCodeNormalisation(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	st, err := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	flat := strings.ReplaceAll(st.UserCode, "-", "")
	for _, ok := range []string{st.UserCode, strings.ToLower(st.UserCode), flat, " " + flat[:4] + " " + flat[4:] + " ", strings.ToLower(flat)} {
		if _, err := e.s.PairLookup(ctx, pa, ok, "192.0.2.1"); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	// Look-alikes, Unicode, wrong lengths: all the same refusal.
	e2, _, _, pa2, _ := x6Two(t)
	for _, bad := range []string{
		"", "CCCC", "CCCC-CCCCC", "0000-0000", "OOOO-OOOO", "IIII-IIII", "1111-1111", "LLLL-LLLL", "SSSS-SSSS", "5555-5555",
		"ＣＣＣＣ-ＣＣＣＣ", "CCCC\u200b-CCCC", "CCCC-CCCС", strings.Repeat("C", 33), "CCCC--CCCC-", "CC\x00CC-CCCC",
		"cccı-cccc", "KKKK-KKKK", // dotless i, Kelvin sign
	} {
		if _, err := e2.s.PairLookup(ctx, pa2, bad, "192.0.2.50"); !errors.Is(err, auth.ErrBadPairingCode) {
			var rl *auth.RateLimitedError
			if !errors.As(err, &rl) {
				t.Errorf("%q: %v", bad, err)
			}
		}
		e2.c.add(time.Minute)
	}
}

func TestX6PairCodesNotInterchangeable(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	st, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	if _, err := e.s.PairLookup(ctx, pa, st.DeviceCode, "192.0.2.1"); !errors.Is(err, auth.ErrBadPairingCode) {
		t.Fatalf("device code as user code: %v", err)
	}
	if _, err := e.s.PairPoll(ctx, st.UserCode, "192.0.2.7"); !errors.Is(err, auth.ErrBadDeviceCode) {
		t.Fatalf("user code as device code: %v", err)
	}
	// A well-formed device code nobody holds is just "expired".
	if _, err := e.s.PairPoll(ctx, strings.Repeat("A", 43), ""); err != nil {
		t.Fatalf("unknown well-formed device code: %v", err)
	}
}

func TestX6PairLifecycleEdges(t *testing.T) {
	ctx := context.Background()
	e, ua, ub, pa, pb := x6Two(t)

	// Approve by A, then deny by B: the approval stands.
	st, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	if err := e.s.PairDecide(ctx, pa, st.UserCode, true, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	if err := e.s.PairDecide(ctx, pb, st.UserCode, false, "192.0.2.2"); !errors.Is(err, auth.ErrBadPairingCode) {
		t.Fatalf("deny after approve: %v", err)
	}
	// And deny then approve.
	st2, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	_ = e.s.PairDecide(ctx, pb, st2.UserCode, false, "192.0.2.2")
	if err := e.s.PairDecide(ctx, pa, st2.UserCode, true, "192.0.2.1"); !errors.Is(err, auth.ErrBadPairingCode) {
		t.Fatalf("approve after deny: %v", err)
	}
	e.c.add(auth.PairInterval)
	r, _ := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7")
	if r.Status != auth.PairApproved || r.Tokens.UserID != ua.ID {
		t.Fatalf("approved poll %+v", r.Status)
	}
	e.c.add(auth.PairInterval)
	if r, _ := e.s.PairPoll(ctx, st2.DeviceCode, "192.0.2.7"); r.Status != auth.PairDenied {
		t.Fatalf("denied poll %+v", r.Status)
	}
	e.c.add(auth.PairInterval)
	if r, _ := e.s.PairPoll(ctx, st2.DeviceCode, "192.0.2.7"); r.Status != auth.PairExpired || r.Tokens.AccessToken != "" {
		t.Fatalf("poll after denial delivered: %+v", r)
	}

	// Approving an expired code.
	st3, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	e.c.add(auth.PairTTL + time.Second)
	if err := e.s.PairDecide(ctx, pa, st3.UserCode, true, "192.0.2.1"); !errors.Is(err, auth.ErrBadPairingCode) {
		t.Fatalf("approve expired: %v", err)
	}
	// Approved, but the approver's account is disabled before the TV polls.
	st4, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	if err := e.s.PairDecide(ctx, pb, st4.UserCode, true, "192.0.2.2"); err != nil {
		t.Fatal(err)
	}
	off := true
	if _, err := e.s.UpdateUser(ctx, ub.ID, auth.UserPatch{Disabled: &off}); err != nil {
		t.Fatal(err)
	}
	e.c.add(auth.PairInterval)
	if r, _ := e.s.PairPoll(ctx, st4.DeviceCode, "192.0.2.7"); r.Status == auth.PairApproved || r.Tokens.AccessToken != "" {
		t.Fatalf("tokens for a disabled approver: %+v", r.Status)
	}
}

func TestX6PairTokensOnceUnderRacingPolls(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	st, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	if err := e.s.PairDecide(ctx, pa, st.UserCode, true, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	var got atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7")
			if err == nil && r.Status == auth.PairApproved {
				got.Add(1)
			}
		}()
	}
	wg.Wait()
	if got.Load() != 1 {
		t.Fatalf("tokens delivered %d times", got.Load())
	}
}

func TestX6PairNewDeviceInApproversAccount(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	st, _ := e.s.PairStart(ctx, auth.DeviceParams{Name: "Den TV", Platform: "tvos", AppVersion: "2.3"}, "192.0.2.7")
	_ = e.s.PairDecide(ctx, pa, st.UserCode, true, "192.0.2.1")
	e.c.add(auth.PairInterval)
	r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.77")
	if err != nil || r.Status != auth.PairApproved {
		t.Fatal(err)
	}
	devs, _ := e.s.ListDevices(ctx, ua.ID)
	var found auth.Device
	for _, d := range devs {
		if d.ID == r.Tokens.DeviceID {
			found = d
		}
	}
	if found.Name != "Den TV" || found.Platform != "tvos" || found.AppVersion != "2.3" || !found.SignedIn {
		t.Fatalf("device in the approver's list: %+v (all %+v)", found, devs)
	}
	// The approver can revoke it, and then the TV's token is dead.
	tvp := e.principal(t, r.Tokens)
	if err := e.s.RevokeDevice(ctx, pa, found.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Authenticate(ctx, r.Tokens.AccessToken); err == nil {
		t.Fatal("revoked TV still authenticates")
	}
	_ = tvp
	// Pairing with the TV's own bad device details: refused at start.
	for _, d := range []auth.DeviceParams{{Name: "", Platform: "tvos"}, {Name: "x", Platform: "toaster"}, {Name: strings.Repeat("x", 500), Platform: "tvos"}} {
		if _, err := e.s.PairStart(ctx, d, "192.0.2.7"); err == nil {
			t.Errorf("pair start with %+v accepted", d)
		}
	}
}

// The TV's name and version are chosen by an unauthenticated caller and
// shown to the approver (lookup) and in every device list.
func TestX6PairDeviceDetailsHostileText(t *testing.T) {
	ctx := context.Background()
	e, _, _, _, _ := x6Two(t)
	for _, d := range []auth.DeviceParams{
		{Name: "a\nb", Platform: "tvos"}, {Name: "a\x1b[2Jb", Platform: "tvos"}, {Name: "a\x00b", Platform: "tvos"},
		{Name: "tv", Platform: "tvos", AppVersion: "1\r\nX: y"}, {Name: "a\u0085b", Platform: "tvos"}, {Name: "\xff\xfe", Platform: "tvos"},
	} {
		if _, err := e.s.PairStart(ctx, d, "192.0.2.7"); err == nil {
			t.Errorf("pair start with device %q / %q accepted: control characters reach the approver's screen", d.Name, d.AppVersion)
		}
	}
}

func TestX6PairSurvivesRestart(t *testing.T) {
	ctx := context.Background()
	file := vault.GenerateKeyFile()
	e := newSigninEnv(t, func(c *auth.Config) { c.HMACKey = authCodeKey(t, file) })
	e.user(t, "a@example.com")
	pa := e.principal(t, e.emailSignIn(t, "a@example.com", "phone"))
	st, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	reopen := func(f []byte) *auth.Service {
		cfg := auth.DefaultConfig()
		cfg.HMACKey = authCodeKey(t, f)
		s, err := auth.New(e.d, cfg, e.c.now, nil)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	// Another key file (another server line) does not know the code; a
	// fresh Service over the same data with the same key file finds it:
	// nothing about a pairing is in process memory.
	if _, err := reopen(vault.GenerateKeyFile()).PairLookup(ctx, pa, st.UserCode, "192.0.2.1"); err == nil {
		t.Fatal("pairing code verified under another server secret")
	}
	if _, err := reopen(file).PairLookup(ctx, pa, st.UserCode, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
}

func TestX6PairGuessBounds(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, pb := x6Two(t)
	var rl *auth.RateLimitedError
	// Per IP: wrong guesses by different users from one address share it.
	for i := range 10 {
		who := pa
		if i%2 == 1 {
			who = pb
		}
		if _, err := e.s.PairLookup(ctx, who, "CCCC-CCCC", "198.51.100.5"); !errors.Is(err, auth.ErrBadPairingCode) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	st, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	if _, err := e.s.PairLookup(ctx, pa, st.UserCode, "198.51.100.5"); !errors.As(err, &rl) {
		t.Fatalf("shared IP not limited: %v", err)
	}
	// Per user: one account spraying from many addresses.
	e2, _, _, qa, qb := x6Two(t)
	for i := range 10 {
		_, _ = e2.s.PairLookup(ctx, qa, "CCCC-CCCC", "203.0.113."+string(rune('1'+i)))
	}
	st2, _ := e2.s.PairStart(ctx, x6tv, "192.0.2.7")
	if _, err := e2.s.PairLookup(ctx, qa, st2.UserCode, "203.0.113.200"); !errors.As(err, &rl) {
		t.Fatalf("one user across many IPs not limited: %v", err)
	}
	// Approve and deny are limited the same way (not only lookup).
	if err := e2.s.PairDecide(ctx, qa, st2.UserCode, true, "203.0.113.201"); !errors.As(err, &rl) {
		t.Fatalf("approve while limited: %v", err)
	}
	// The limited user's pairing is untouched for others.
	if err := e2.s.PairDecide(ctx, qb, st2.UserCode, true, "203.0.113.202"); err != nil {
		t.Fatalf("others' approval blocked: %v", err)
	}
	// Wrong guess, malformed codes, and codes of decided pairings all cost
	// the caller; the retry-after is bounded by the 30 s refill.
	if rl != nil && rl.RetryAfter > time.Minute {
		t.Fatalf("retry after %v", rl.RetryAfter)
	}
}

func TestX6PairStartFloodBounded(t *testing.T) {
	ctx := context.Background()
	e, _, _, _, _ := x6Two(t)
	refused := 0
	for range 10200 {
		if _, err := e.s.PairStart(ctx, x6tv, "192.0.2.7"); err != nil {
			var rl *auth.RateLimitedError
			if !errors.As(err, &rl) {
				t.Fatal(err)
			}
			refused++
		}
	}
	if refused == 0 {
		t.Fatal("10200 live pairings: unbounded")
	}
}

func TestX6PairNothingSecretLoggedOrStored(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, pb := x6Two(t)
	st, _ := e.s.PairStart(ctx, x6tv, "192.0.2.7")
	_, _ = e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7")
	_, _ = e.s.PairLookup(ctx, pb, st.UserCode, "192.0.2.2")
	_ = e.s.PairDecide(ctx, pa, st.UserCode, true, "192.0.2.1")
	e.c.add(auth.PairInterval)
	r, _ := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7")
	_, _ = e.s.PairLookup(ctx, pb, "CCCC-CCCC", "192.0.2.2")
	l := e.logs.String()
	for _, s := range []string{st.DeviceCode, st.UserCode, strings.ReplaceAll(st.UserCode, "-", ""), r.Tokens.AccessToken, r.Tokens.RefreshToken} {
		if s != "" && strings.Contains(l, s) {
			t.Fatalf("log contains a secret: %s", s)
		}
	}
}
