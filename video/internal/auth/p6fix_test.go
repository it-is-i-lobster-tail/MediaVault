package auth_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/mail"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey"
)

// Regression tests for the phase 6 fix round (decisions S1-S4).

func (m *fakeMailer) sent(to string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.codes[to])
}

// S1: an OIDC user never signs in by email code, whatever address the
// users table holds for them (older versions copied the issuer's claim),
// and an admin cannot give them one.
func TestP6OIDCUserNeverSignsInByEmail(t *testing.T) {
	ctx := context.Background()
	m := &fakeMailer{}
	e := newEnv(t, envOpts{mut: func(c *auth.Config) { c.Mailer = m }})
	ts := e.login("sub-o", map[string]any{"email": "o@example.com", "email_verified": true, "name": "O"}, "")
	if u, _ := e.s.GetUser(ctx, ts.UserID); u.Email != "" {
		t.Fatalf("issuer email copied: %q", u.Email)
	}
	addr := "o@example.com"
	if _, err := e.s.UpdateUser(ctx, ts.UserID, auth.UserPatch{Email: &addr}); !errors.Is(err, auth.ErrEmailOIDCLinked) {
		t.Fatalf("admin set an email on an OIDC user: %v", err)
	}
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "x", Email: "x@example.com", OIDCSubject: "sub-x"}); !errors.Is(err, auth.ErrEmailOIDCLinked) {
		t.Fatalf("create with email and subject: %v", err)
	}
	// An address already on the row (data from before this rule) behaves
	// like an unknown address.
	e.exec(`UPDATE users SET email = ? WHERE id = ?`, addr, ts.UserID)
	id, err := e.s.EmailStart(ctx, addr)
	if err != nil {
		t.Fatal(err)
	}
	if m.sent(addr) != 0 || m.nothing != 1 {
		t.Fatalf("code mailed to an OIDC user's address (sent %d, stand-ins %d)", m.sent(addr), m.nothing)
	}
	if _, err := e.s.EmailVerify(ctx, id, addr, "00000000", dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatal(err)
	}
	// An email-only account works as before.
	if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: "mail", Email: "mail@example.com"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.EmailStart(ctx, "mail@example.com"); err != nil || m.sent("mail@example.com") != 1 {
		t.Fatalf("email-only account: %v %d", err, m.sent("mail@example.com"))
	}
}

// S1: disabling a user cuts access at once: sessions end, and passkey,
// pairing and email sign-in are refused.
func TestP6DisableBlocksEverySignIn(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	ua := e.user(t, "a@example.com")
	e.user(t, "b@example.com") // an admin is not needed; disabling a plain user
	ts := e.emailSignIn(t, "a@example.com", "laptop")
	pa := e.principal(t, ts)
	a, _ := registerPasskey(t, e.s, pa)
	tv := auth.DeviceParams{Name: "TV", Platform: "tvos"}
	st, err := e.s.PairStart(ctx, tv, "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.PairDecide(ctx, pa, st.UserCode, true, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	id := e.start(t, "a@example.com")
	code := e.m.last("a@example.com")
	dis := true
	if _, err := e.s.UpdateUser(ctx, ua.ID, auth.UserPatch{Disabled: &dis}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.Authenticate(ctx, ts.AccessToken); err == nil {
		t.Fatal("a disabled user's session still authenticates")
	}
	if _, err := e.s.Refresh(ctx, ts.RefreshToken, "192.0.2.1"); err == nil {
		t.Fatal("a disabled user's session still refreshes")
	}
	if _, err := passkeySignIn(e.s, a); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("passkey sign-in of a disabled user: %v", err)
	}
	e.c.add(auth.PairInterval)
	if r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7"); err != nil || r.Status != auth.PairDenied || r.Tokens.AccessToken != "" {
		t.Fatalf("pairing approved by a now disabled user: %+v %v", r.Status, err)
	}
	if _, err := e.s.EmailVerify(ctx, id, "a@example.com", code, dev("x"), "192.0.2.50"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("email code of a disabled user: %v", err)
	}
}

// R1: a code belongs to its start (the request id), not to a network.
// Another start for the address, from anywhere, neither replaces nor burns
// the owner's code, its wrong guesses count only on its own row, nobody
// can use the owner's code without the owner's request id, and the owner
// may verify from another network than the start's (or the same one as
// everybody else: no trusted proxy).
func TestP6EmailCodeIsTheStarts(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	u := e.user(t, "ada@example.com")
	ownerID := e.start(t, "ada@example.com")
	code := e.m.last("ada@example.com")
	// The attacker starts too (a second code is mailed to the owner, the
	// first stays) and burns its own code with wrong tries.
	attackerID := e.start(t, "ada@example.com")
	for range 8 {
		_, _ = e.s.EmailVerify(ctx, attackerID, "ada@example.com", "00000000", dev("x"), "192.0.2.1")
	}
	// Even the right code is refused under the attacker's request id.
	if _, err := e.s.EmailVerify(ctx, attackerID, "ada@example.com", code, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("the owner's code worked under another start's id: %v", err)
	}
	// The owner verifies from another network than its start's.
	ts, err := e.s.EmailVerify(ctx, ownerID, "ada@example.com", code, dev("x"), "2001:db8:9::1")
	if err != nil || ts.UserID != u.ID {
		t.Fatalf("the owner's code was burned or bound to a network: %v", err)
	}
	if n := e.count(t, `SELECT COUNT(*) FROM email_codes WHERE email = 'ada@example.com'`); n != 2 {
		t.Fatalf("%d rows for the address, want both starts' (tombstones kept)", n)
	}
}

// R2: the most an attacker can do to an address is spend its mail
// allowance (10 an hour, 30 a day); past it starts answer as usual (a
// request id) and send nothing, a warning names the address only by tag,
// and an owner who holds a code is unaffected.
func TestP6EmailMailCeilings(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	e.user(t, "ada@example.com")
	ownerID := e.start(t, "ada@example.com")
	ownerCode := e.m.last("ada@example.com")
	for i := range 20 {
		if _, err := e.s.EmailStart(ctx, "ada@example.com"); err != nil {
			t.Fatalf("start %d: %v (a ceiling must not answer differently)", i, err)
		}
	}
	if got := e.m.sent("ada@example.com"); got != auth.EmailCodesPerHour {
		t.Fatalf("%d mails in an hour, want the ceiling %d", got, auth.EmailCodesPerHour)
	}
	logs := e.logs.String()
	if !strings.Contains(logs, "email code ceiling") || !strings.Contains(logs, "address_tag=") || strings.Contains(logs, "ada@example.com") {
		t.Fatalf("ceiling warning missing or naming the address:\n%s", logs)
	}
	if _, err := e.s.EmailVerify(ctx, ownerID, "ada@example.com", ownerCode, dev("x"), "192.0.2.1"); err != nil {
		t.Fatalf("an owner holding a code was locked out by the ceiling: %v", err)
	}
	// An unknown address hits the same ceiling the same way: rows for its
	// first 10 starts, none after.
	for range 12 {
		e.start(t, "ghost@example.com")
	}
	if n := e.count(t, `SELECT COUNT(*) FROM email_codes WHERE email = 'ghost@example.com'`); n != auth.EmailCodesPerHour {
		t.Fatalf("%d rows for an unknown address, want %d", n, auth.EmailCodesPerHour)
	}
	// The window moves: an hour later mail flows again, up to 30 a day.
	total := e.m.sent("ada@example.com")
	for range 3 {
		e.c.add(time.Hour)
		for range 12 {
			e.start(t, "ada@example.com")
		}
	}
	if got := e.m.sent("ada@example.com"); got != auth.EmailCodesPerDay || got <= total {
		t.Fatalf("%d mails in a day, want the daily ceiling %d", got, auth.EmailCodesPerDay)
	}
	// A day after the first codes, mail flows again.
	e.c.add(22 * time.Hour)
	if n := e.m.sent("ada@example.com"); e.start(t, "ada@example.com") == "" || e.m.sent("ada@example.com") != n+1 {
		t.Fatal("no code a day later")
	}
}

// R2: the ceilings are counted in the database: neither a restart (a new
// Service on the same database) nor a flood of other addresses resets an
// address's count.
func TestP6EmailCeilingsSurviveRestartAndFlood(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	e.user(t, "ada@example.com")
	for range auth.EmailCodesPerHour {
		e.start(t, "ada@example.com")
	}
	for i := range 2000 { // more keys than any in-memory table would keep cheaply
		e.start(t, fmt.Sprintf("ghost%d@example.com", i))
	}
	n := e.m.sent("ada@example.com")
	e.start(t, "ada@example.com")
	if e.m.sent("ada@example.com") != n {
		t.Fatal("a flood of other addresses reset the address's hourly ceiling")
	}
	m := &fakeMailer{}
	cfg := auth.DefaultConfig()
	cfg.Mailer = m
	cfg.HMACKey = e.key
	s2, err := auth.New(e.d, cfg, e.c.now, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s2.EmailStart(ctx, "ada@example.com"); err != nil {
		t.Fatal(err)
	}
	if m.sent("ada@example.com") != 0 {
		t.Fatal("a restart reset the address's hourly ceiling")
	}
}

// R2: wrong codes do not stop new codes for the address (there is no
// wrong-code ceiling: guessing is bounded by codes x tries), and a code the
// owner holds still works after many wrong guesses on other starts.
func TestP6EmailWrongCodesDoNotBlockNewCodes(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	e.user(t, "ada@example.com")
	held := e.start(t, "ada@example.com")
	heldCode := e.m.last("ada@example.com")
	for range 9 {
		id := e.start(t, "ada@example.com")
		for range 5 {
			_, _ = e.s.EmailVerify(ctx, id, "ada@example.com", "00000000", dev("x"), "192.0.2.1")
		}
	}
	if _, err := e.s.EmailVerify(ctx, held, "ada@example.com", heldCode, dev("x"), "192.0.2.1"); err != nil {
		t.Fatalf("wrong guesses elsewhere blocked the owner's held code: %v", err)
	}
	e.c.add(time.Hour + time.Second)
	n := e.m.sent("ada@example.com")
	e.start(t, "ada@example.com")
	if e.m.sent("ada@example.com") != n+1 {
		t.Fatal("45 wrong codes stopped new codes for the address")
	}
}

// R2: the server's own ceilings: 10000 live codes and 100000 rows a day,
// known and unknown addresses alike; a full table answers like any start.
func TestP6EmailTableCapNoOracle(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	e.user(t, "ada@example.com")
	// A few real starts for unknown addresses, then the rest of the live
	// rows written directly (10000 starts through the service take minutes
	// under -race); the ceiling counts rows, however they came.
	for i := range 5 {
		if _, err := e.s.EmailStart(ctx, fmt.Sprintf("ghost%d@example.com", i)); err != nil {
			t.Fatal(err)
		}
	}
	start := e.c.now().UnixMilli()
	if _, err := e.d.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO email_codes (request_hash, email, code_hmac, attempts, dead, created_at, expires_at)
		SELECT CAST('ghost-request-' || i AS BLOB), 'ghost-row' || i || '@example.com', CAST('ghost-hmac-' || i AS BLOB), 0, 0, ?, ? FROM n`,
		auth.MaxLiveEmailCodes-5, start, start+auth.EmailCodeTTL.Milliseconds()); err != nil {
		t.Fatal(err)
	}
	if got := e.count(t, `SELECT COUNT(*) FROM email_codes WHERE dead = 0`); got != auth.MaxLiveEmailCodes {
		t.Fatalf("%d live rows, want %d", got, auth.MaxLiveEmailCodes)
	}
	if _, err := e.s.EmailStart(ctx, "ada@example.com"); err != nil {
		t.Fatalf("a full table answered differently: %v", err)
	}
	if e.m.sent("ada@example.com") != 0 {
		t.Fatal("a code was made past the table cap")
	}
	if !strings.Contains(e.logs.String(), "server's email code ceiling") {
		t.Fatal("no warning at the table cap")
	}
	e.c.add(auth.EmailCodeTTL)
	if _, err := e.s.EmailStart(ctx, "ada@example.com"); err != nil || e.m.sent("ada@example.com") != 1 {
		t.Fatalf("after expiry: %v", err)
	}
	// The day's rows: fill to the daily cap (dead rows, as if used), and
	// no row is made until the oldest are a day old.
	now := e.c.now().UnixMilli()
	if _, err := e.d.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
		INSERT INTO email_codes (request_hash, email, code_hmac, attempts, dead, created_at, expires_at)
		SELECT CAST('filler-request-' || i AS BLOB), 'filler' || i || '@example.com', x'', 0, 1, ?, ? FROM n`,
		auth.MaxEmailCodesPerDay-e.count(t, `SELECT COUNT(*) FROM email_codes`), now, now); err != nil {
		t.Fatal(err)
	}
	e.c.add(time.Hour)
	n := e.m.sent("ada@example.com")
	if _, err := e.s.EmailStart(ctx, "ada@example.com"); err != nil || e.m.sent("ada@example.com") != n {
		t.Fatalf("a code past the daily row cap: %v", err)
	}
	e.c.add(23 * time.Hour)
	if _, err := e.s.EmailStart(ctx, "ada@example.com"); err != nil || e.m.sent("ada@example.com") != n+1 {
		t.Fatalf("no code once the rows aged out: %v", err)
	}
	if got := e.count(t, `SELECT COUNT(*) FROM email_codes`); got > 10 {
		t.Fatalf("%d rows after a day; old ones are purged", got)
	}
}

// S3: control and format characters (bidi included), line separators and
// invalid UTF-8 are refused in device details on every sign-in route, in
// passkey names and in display names.
func TestP6HostileTextEverywhere(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	hostile := []string{"TV\u202egnp.exe", "a\u2066b", "a\u200bb", "a\u2028b", "a\u2029b", "a\ufeffb", "a\u00adb", "a\x7fb", "a\xc0b"}
	for _, h := range hostile {
		for _, d := range []auth.DeviceParams{{Name: h, Platform: "tvos"}, {Name: "tv", Platform: "tvos", AppVersion: h}, {Name: "tv", Platform: "tvos", DeviceID: h}} {
			if _, err := e.s.PairStart(ctx, d, "192.0.2.7"); !errors.Is(err, auth.ErrInvalid) {
				t.Errorf("pair start %+q: %v", d, err)
			}
			if _, err := e.s.EmailVerify(ctx, "", "a@example.com", "00000000", d, "192.0.2.1"); !errors.Is(err, auth.ErrInvalid) {
				t.Errorf("email verify %+q: %v", d, err)
			}
			if _, err := e.s.PasskeySignInFinish(ctx, "x", passkey.AssertionResponse{}, d, "192.0.2.1"); !errors.Is(err, auth.ErrInvalid) {
				t.Errorf("passkey finish %+q: %v", d, err)
			}
		}
		if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: h}); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("display name %+q: %v", h, err)
		}
		if _, err := e.s.UpdateUser(ctx, ua.ID, auth.UserPatch{DisplayName: &h}); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("display name patch %+q: %v", h, err)
		}
	}
	_, pk := registerPasskey(t, e.s, pa)
	for _, h := range hostile {
		if _, err := e.s.RenamePasskey(ctx, ua.ID, pk.ID, h); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("passkey name %+q: %v", h, err)
		}
	}
	// Ordinary non-ASCII text is fine.
	if _, err := e.s.PairStart(ctx, auth.DeviceParams{Name: "Wohnzimmer – Fernseher 📺", Platform: "tvos", AppVersion: "1.0 (β)"}, "192.0.2.7"); err != nil {
		t.Fatal(err)
	}
}

// S3: a session started by pairing cannot approve a pairing (it may still
// deny); every session records how it was signed in; lookup says where the
// request came from.
func TestP6PairedSessionCannotApprove(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	tv := auth.DeviceParams{Name: "TV", Platform: "tvos"}
	st, _ := e.s.PairStart(ctx, tv, "192.0.2.7")
	look, err := e.s.PairLookup(ctx, pa, st.UserCode, "192.0.2.1")
	if err != nil || look.RequestedIP != "192.0.2.7" || look.RequestedAt == 0 {
		t.Fatalf("lookup %+v %v", look, err)
	}
	if err := e.s.PairDecide(ctx, pa, st.UserCode, true, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	e.c.add(auth.PairInterval)
	r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7")
	if err != nil || r.Status != auth.PairApproved {
		t.Fatal(r.Status, err)
	}
	ptv := e.principal(t, r.Tokens)
	if ptv.SignInMethod != auth.SignInPairing || pa.SignInMethod != auth.SignInEmail {
		t.Fatalf("methods: tv %q, approver %q", ptv.SignInMethod, pa.SignInMethod)
	}
	st2, _ := e.s.PairStart(ctx, tv, "192.0.2.8")
	if err := e.s.PairDecide(ctx, ptv, st2.UserCode, true, "192.0.2.7"); !errors.Is(err, auth.ErrPairedApprover) {
		t.Fatalf("a paired session approved a pairing: %v", err)
	}
	if err := e.s.PairDecide(ctx, ptv, st2.UserCode, false, "192.0.2.7"); err != nil {
		t.Fatalf("a paired session may deny: %v", err)
	}
	// A refresh keeps the method.
	ts2, err := e.s.Refresh(ctx, r.Tokens.RefreshToken, "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	if p := e.principal(t, ts2); p.SignInMethod != auth.SignInPairing {
		t.Fatalf("after refresh: %q", p.SignInMethod)
	}
	// The device list shows each session's method.
	a, _ := registerPasskey(t, e.s, pa)
	if _, err := passkeySignIn(e.s, a); err != nil {
		t.Fatal(err)
	}
	devs, err := e.s.ListDevices(ctx, ua.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, d := range devs {
		got[d.Name] = d.SignInMethod
	}
	if got["TV"] != auth.SignInPairing || got["laptop"] != auth.SignInEmail || got["tv"] != auth.SignInPasskey {
		t.Fatalf("device methods %v", got)
	}
}

// S3: wrong user codes are limited for all callers together, on top of the
// per-user and per-network limits.
func TestP6PairGuessGlobalLimit(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, func(c *auth.Config) {
		c.CodeLimits.PairGuessUser = auth.NewLimiter(time.Nanosecond, 1<<20, 0, nil)
		c.CodeLimits.PairGuessIP = auth.NewLimiter(time.Nanosecond, 1<<20, 0, nil)
	})
	e.user(t, "a@example.com")
	pa := e.principal(t, e.emailSignIn(t, "a@example.com", "laptop"))
	var rl *auth.RateLimitedError
	limited := -1
	for i := range 200 {
		_, err := e.s.PairLookup(ctx, pa, "CCCC-CCCC", fmt.Sprintf("10.0.%d.%d", i/250, i%250))
		if errors.As(err, &rl) {
			limited = i
			break
		}
	}
	if limited != 100 {
		t.Fatalf("all-callers limit hit at guess %d, want 100", limited)
	}
	// Deny is limited the same way.
	if err := e.s.PairDecide(ctx, pa, "CCCC-CCCC", false, "10.9.9.9"); !errors.As(err, &rl) {
		t.Fatalf("deny while limited: %v", err)
	}
}

// S3: live rows are capped per network (20) in the public tables, and the
// two kinds of passkey ceremony have separate caps.
func TestP6LiveRowCaps(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	tv := auth.DeviceParams{Name: "TV", Platform: "tvos"}
	var rl *auth.RateLimitedError
	for i := range 20 {
		if _, err := e.s.PairStart(ctx, tv, "2001:db8::"+fmt.Sprint(i+1)); err != nil {
			t.Fatalf("pairing %d: %v", i, err)
		}
	}
	if _, err := e.s.PairStart(ctx, tv, "2001:db8::ffff"); !errors.As(err, &rl) {
		t.Fatalf("21st pairing from one /64: %v", err)
	}
	// IPv6 is grouped by /56: another /64 of the same /56 is the same
	// network, another /56 is not.
	if _, err := e.s.PairStart(ctx, tv, "2001:db8:0:ff::1"); !errors.As(err, &rl) {
		t.Fatalf("another /64 of the same /56: %v", err)
	}
	if _, err := e.s.PairStart(ctx, tv, "2001:db8:0:100::1"); err != nil {
		t.Fatalf("another /56: %v", err)
	}
	for i := range 20 {
		if _, _, err := e.s.PasskeySignInStart(ctx, "198.51.100.1"); err != nil {
			t.Fatalf("ceremony %d: %v", i, err)
		}
	}
	if _, _, err := e.s.PasskeySignInStart(ctx, "198.51.100.1"); !errors.As(err, &rl) {
		t.Fatalf("21st ceremony from one address: %v", err)
	}
	// Fill the sign-in kind from many networks: registration still works.
	for i := range 10000 {
		if _, _, err := e.s.PasskeySignInStart(ctx, fmt.Sprintf("10.%d.%d.1", i/250, i%250)); err != nil {
			if !errors.As(err, &rl) {
				t.Fatal(err)
			}
		}
	}
	if _, _, err := e.s.PasskeySignInStart(ctx, "203.0.113.200"); !errors.As(err, &rl) {
		t.Fatalf("sign-in ceremonies past 10000: %v", err)
	}
	if _, _, err := e.s.PasskeyRegisterStart(ctx, pa); err != nil {
		t.Fatalf("a flood of sign-in ceremonies blocked registration: %v", err)
	}
}

// S4: the one address rule is the mail sender's: whatever CreateUser
// stores, mail.ValidAddress accepts, and the reverse.
func TestP6EmailRuleIsTheSenders(t *testing.T) {
	e := newSigninEnv(t, nil)
	for i, a := range []string{
		"o'brien@example.com", "a+b@example.com", "a!b@example.com", "a,b@example.com", "a;b@example.com",
		"a<b@example.com", "a>b@example.com", "a\"b@example.com", "a(b)@example.com", "a\\b@example.com",
		"a[b]@example.com", "a:b@example.com", "a@[127.0.0.1]", "a@b", "ünï@exämple.com", "a@exa mple.com",
		"ada@example.com.", ".ada@example.com", "a..b@example.com", "a@b..c", "a\u200b@example.com",
	} {
		_, err := e.s.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: fmt.Sprint("u", i), Email: a})
		stored := err == nil
		sendable := mail.ValidAddress(strings.ToLower(a)) == nil
		if stored != sendable {
			t.Errorf("%q: stored %v, sendable %v", a, stored, sendable)
		}
		if stored {
			if _, err := mail.ParseAddress(strings.ToLower(a)); err != nil {
				t.Errorf("%q stored but the sender refuses it: %v", a, err)
			}
		}
	}
}
