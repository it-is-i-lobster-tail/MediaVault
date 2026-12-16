package auth_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey/passkeytest"
)

// fakeMailer records what would be sent.
type fakeMailer struct {
	mu      sync.Mutex
	codes   map[string][]string
	nothing int
}

func (m *fakeMailer) SendSignInCode(to, code string, _ time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.codes == nil {
		m.codes = map[string][]string{}
	}
	m.codes[to] = append(m.codes[to], code)
}

func (m *fakeMailer) SendNothing() {
	m.mu.Lock()
	m.nothing++
	m.mu.Unlock()
}

func (m *fakeMailer) last(to string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	c := m.codes[to]
	if len(c) == 0 {
		return ""
	}
	return c[len(c)-1]
}

const (
	pkRPID   = "cuemarkd.test"
	pkOrigin = "https://cuemarkd.test"
)

type signinEnv struct {
	s    *auth.Service
	d    *sql.DB
	key  []byte
	c    *clock
	m    *fakeMailer
	logs *lockedBuf
}

type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// newSigninEnv is a service without OIDC, with a mailer and passkeys.
func newSigninEnv(t *testing.T, mut func(*auth.Config)) *signinEnv {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	pk, err := passkey.New(passkey.Config{RPID: pkRPID, RPName: "cueMarkD", Origin: pkOrigin})
	if err != nil {
		t.Fatal(err)
	}
	m := &fakeMailer{}
	cfg := auth.DefaultConfig()
	cfg.Mailer = m
	cfg.Passkeys = pk
	cfg.HMACKey = make([]byte, 32)
	_, _ = rand.Read(cfg.HMACKey)
	if mut != nil {
		mut(&cfg)
	}
	c := &clock{t: time.Now()}
	logs := &lockedBuf{}
	s, err := auth.New(d, cfg, c.now, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	if err != nil {
		t.Fatal(err)
	}
	return &signinEnv{s: s, d: d, key: cfg.HMACKey, c: c, m: m, logs: logs}
}

func (e *signinEnv) count(t *testing.T, q string) int {
	t.Helper()
	var n int
	if err := e.d.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *signinEnv) user(t *testing.T, email string) auth.User {
	t.Helper()
	u, err := e.s.CreateUser(context.Background(), auth.CreateUserParams{DisplayName: email, Email: email})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func dev(name string) auth.DeviceParams { return auth.DeviceParams{Name: name, Platform: "cli"} }

func (e *signinEnv) principal(t *testing.T, ts auth.TokenSet) auth.Principal {
	t.Helper()
	p, err := e.s.Authenticate(context.Background(), ts.AccessToken)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// start begins an email sign-in for addr and returns the request id.
func (e *signinEnv) start(t *testing.T, addr string) string {
	t.Helper()
	id, err := e.s.EmailStart(context.Background(), addr)
	if err != nil {
		t.Fatalf("start %s: %v", addr, err)
	}
	if len(id) != 43 {
		t.Fatalf("request id %q", id)
	}
	return id
}

func TestSecEmailCodeFlow(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	u := e.user(t, "ada@example.com")
	id := e.start(t, "  Ada@Example.COM ")
	code := e.m.last("ada@example.com")
	if len(code) != 8 || strings.Trim(code, "0123456789") != "" {
		t.Fatalf("code %q", code)
	}
	ts, err := e.s.EmailVerify(ctx, id, "ADA@example.com", code, dev("phone"), "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if ts.UserID != u.ID || e.principal(t, ts).UserID != u.ID {
		t.Fatal("wrong user")
	}
	// Reuse.
	if _, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("phone"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("reuse: %v", err)
	}
	// The code and the request id never reach the log.
	if strings.Contains(e.logs.String(), code) || strings.Contains(e.logs.String(), id) {
		t.Fatal("code or request id logged")
	}
}

func TestSecEmailCodeTriesExpiryAndStarts(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	e.user(t, "ada@example.com")
	wrong := func(code string) string {
		if code == "00000000" {
			return "00000001"
		}
		return "00000000"
	}

	// Sixth try: four wrong, the fifth wrong kills the code, the right
	// code after that fails.
	id := e.start(t, "ada@example.com")
	code := e.m.last("ada@example.com")
	for i := range 5 {
		if _, err := e.s.EmailVerify(ctx, id, "ada@example.com", wrong(code), dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
			t.Fatalf("wrong try %d: %v", i+1, err)
		}
	}
	if _, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("sixth try with the right code: %v", err)
	}

	// Four wrong tries then the right one works; a wrong address with the
	// right code and request id counts as a wrong try.
	id = e.start(t, "ada@example.com")
	code = e.m.last("ada@example.com")
	for range 3 {
		_, _ = e.s.EmailVerify(ctx, id, "ada@example.com", wrong(code), dev("x"), "192.0.2.1")
	}
	if _, err := e.s.EmailVerify(ctx, id, "eve@example.com", code, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("another address with the right code: %v", err)
	}
	if _, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1"); err != nil {
		t.Fatalf("fifth try right: %v", err)
	}

	// Expiry.
	id = e.start(t, "ada@example.com")
	code = e.m.last("ada@example.com")
	e.c.add(auth.EmailCodeTTL + time.Second)
	if _, err := e.s.EmailVerify(ctx, id, "ada@example.com", code, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
		t.Fatalf("expired: %v", err)
	}

	// Two starts make two codes, each valid only under its own request id.
	id1 := e.start(t, "ada@example.com")
	c1 := e.m.last("ada@example.com")
	id2 := e.start(t, "ada@example.com")
	c2 := e.m.last("ada@example.com")
	if c1 != c2 {
		if _, err := e.s.EmailVerify(ctx, id2, "ada@example.com", c1, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
			t.Fatalf("first code under the second id: %v", err)
		}
	}
	if _, err := e.s.EmailVerify(ctx, id1, "ada@example.com", c1, dev("x"), "192.0.2.1"); err != nil {
		t.Fatalf("first code under its id: %v", err)
	}
	if _, err := e.s.EmailVerify(ctx, id2, "ada@example.com", c2, dev("x"), "192.0.2.1"); err != nil {
		t.Fatalf("second code under its id: %v", err)
	}

	// Malformed and unknown request ids fail like a wrong code.
	for _, bad := range []string{"", "x", strings.Repeat("A", 43), strings.Repeat("!", 43), id1 + "A"} {
		if _, err := e.s.EmailVerify(ctx, bad, "ada@example.com", c1, dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) {
			t.Fatalf("request id %q: %v", bad, err)
		}
	}

	// Old rows are swept.
	e.c.add(25 * time.Hour)
	if err := e.s.Purge(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestSecEmailUnknownAddressIdentical(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	e.user(t, "ada@example.com")
	disabled := e.user(t, "off@example.com")
	off := true
	if _, err := e.s.UpdateUser(ctx, disabled.ID, auth.UserPatch{Disabled: &off}); err != nil {
		t.Fatal(err)
	}
	// Start answers the same for every address; unknown and disabled ones
	// get a stand-in message.
	ids := map[string]string{}
	for _, a := range []string{"ada@example.com", "nobody@example.com", "off@example.com"} {
		ids[a] = e.start(t, a)
	}
	if e.m.nothing != 2 || e.m.last("nobody@example.com") != "" || e.m.last("off@example.com") != "" {
		t.Fatalf("stand-ins %d", e.m.nothing)
	}
	// Verify fails the same way for an unknown address, a disabled
	// account, a wrong code and a malformed address.
	for _, a := range []string{"nobody@example.com", "off@example.com", "never@example.com", "not an address"} {
		if _, err := e.s.EmailVerify(ctx, ids[a], a, "12345678", dev("x"), "192.0.2.1"); !errors.Is(err, auth.ErrBadEmailCode) || err.Error() != auth.ErrBadEmailCode.Error() {
			t.Fatalf("%s: %v", a, err)
		}
	}
	// Timing envelope: start for an unknown address costs about what it
	// costs for a known one (same database work, a queue slot either way).
	measure := func(addr string) time.Duration {
		var best time.Duration
		for i := range 15 {
			e.c.add(3 * time.Hour) // stay under the address's ceilings
			t0 := time.Now()
			e.start(t, addr)
			if d := time.Since(t0); i == 0 || d < best {
				best = d
			}
		}
		return best
	}
	known, unknown := measure("ada@example.com"), measure("ghost@example.com")
	lo, hi := known/4, known*4+2*time.Millisecond
	if unknown < lo || unknown > hi {
		t.Fatalf("start timing: known %v, unknown %v", known, unknown)
	}
}

// TestSecEmailNoAddressLimiter: there is no per-address 429, so nobody
// can show an address's owner refusals by starting for it; the silent
// ceilings answer as usual.
func TestSecEmailNoAddressLimiter(t *testing.T) {
	e := newSigninEnv(t, nil)
	e.user(t, "ada@example.com")
	for i := range 100 {
		if _, err := e.s.EmailStart(context.Background(), "ada@example.com"); err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
	}
	if n := len(e.m.codes["ada@example.com"]); n != auth.EmailCodesPerHour {
		t.Fatalf("%d codes mailed, want the hourly ceiling %d", n, auth.EmailCodesPerHour)
	}
}

func TestSecLimiterBoundedMemory(t *testing.T) {
	c := &clock{t: time.Now()}
	l := auth.NewLimiter(time.Minute, 1, 100, c.now)
	for i := range 1000 {
		_ = l.Allow(strings.Repeat("k", i%7) + string(rune('a'+i%26)) + string(rune(i)))
	}
	if n := l.Len(); n > 100 {
		t.Fatalf("limiter holds %d keys", n)
	}
	if err := l.Check("fresh"); err != nil {
		t.Fatal(err)
	}
	_ = l.Allow("fresh")
	if err := l.Check("fresh"); err == nil {
		t.Fatal("Check after the bucket emptied")
	}
}

func TestSecEmailDisabled(t *testing.T) {
	e := newSigninEnv(t, func(c *auth.Config) { c.Mailer = nil })
	if _, err := e.s.EmailStart(context.Background(), "a@example.com"); !errors.Is(err, auth.ErrEmailDisabled) {
		t.Fatal(err)
	}
	if _, err := e.s.EmailVerify(context.Background(), "", "a@example.com", "1", dev("x"), ""); !errors.Is(err, auth.ErrEmailDisabled) {
		t.Fatal(err)
	}
}

// registerPasskey registers a software authenticator for p.
func registerPasskey(t *testing.T, s *auth.Service, p auth.Principal) (*passkeytest.Authenticator, auth.Passkey) {
	t.Helper()
	ctx := context.Background()
	a, err := passkeytest.New(pkOrigin)
	if err != nil {
		t.Fatal(err)
	}
	id, opts, err := s.PasskeyRegisterStart(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := s.PasskeyRegisterFinish(ctx, p, id, "laptop", passkey.RegistrationResponse{
		CredentialID: r.CredentialID, ClientDataJSON: r.ClientDataJSON, AttestationObject: r.AttestationObject, Transports: r.Transports,
	})
	if err != nil {
		t.Fatal(err)
	}
	return a, pk
}

func passkeySignIn(s *auth.Service, a *passkeytest.Authenticator) (auth.TokenSet, error) {
	ctx := context.Background()
	id, opts, err := s.PasskeySignInStart(ctx, "192.0.2.1")
	if err != nil {
		return auth.TokenSet{}, err
	}
	as, err := a.Get(opts.RPID, opts.Challenge)
	if err != nil {
		return auth.TokenSet{}, err
	}
	return s.PasskeySignInFinish(ctx, id, asResp(as), dev("tv"), "192.0.2.9")
}

func asResp(as passkeytest.Assertion) passkey.AssertionResponse {
	return passkey.AssertionResponse{CredentialID: as.CredentialID, ClientDataJSON: as.ClientDataJSON,
		AuthenticatorData: as.AuthenticatorData, Signature: as.Signature, UserHandle: as.UserHandle}
}

// emailSignIn signs a user in by email code (the quickest way to a
// principal without OIDC).
func (e *signinEnv) emailSignIn(t *testing.T, email, device string) auth.TokenSet {
	t.Helper()
	e.c.add(3 * time.Minute)
	id := e.start(t, email)
	ts, err := e.s.EmailVerify(context.Background(), id, email, e.m.last(email), dev(device), "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	return ts
}

func TestSecPasskeyFlow(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	ua := e.user(t, "a@example.com")
	ub := e.user(t, "b@example.com")
	pa := e.principal(t, e.emailSignIn(t, "a@example.com", "laptop"))
	pb := e.principal(t, e.emailSignIn(t, "b@example.com", "laptop"))
	a, pkA := registerPasskey(t, e.s, pa)
	b, _ := registerPasskey(t, e.s, pb)

	ts, err := passkeySignIn(e.s, a)
	if err != nil || ts.UserID != ua.ID {
		t.Fatalf("sign-in A: %v %s", err, ts.UserID)
	}
	ts, err = passkeySignIn(e.s, b)
	if err != nil || ts.UserID != ub.ID {
		t.Fatalf("sign-in B: %v", err)
	}
	list, _ := e.s.ListPasskeys(ctx, ua.ID)
	if len(list) != 1 || list[0].LastUsedAt == 0 || list[0].Name != "laptop" || !list[0].UserVerified {
		t.Fatalf("list %+v", list)
	}

	// A's credential claiming B's user handle never signs B in.
	id, opts, _ := e.s.PasskeySignInStart(ctx, "192.0.2.1")
	as, _ := a.Get(opts.RPID, opts.Challenge)
	as.UserHandle = []byte(ub.ID)
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("x"), ""); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("A's credential as B: %v", err)
	}

	// Replayed ceremony: the same answer twice.
	id, opts, _ = e.s.PasskeySignInStart(ctx, "192.0.2.1")
	as, _ = a.Get(opts.RPID, opts.Challenge)
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("x"), ""); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("x"), ""); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("replayed ceremony: %v", err)
	}
	// An answer for one ceremony sent to another.
	id1, _, _ := e.s.PasskeySignInStart(ctx, "192.0.2.1")
	_, opts2, _ := e.s.PasskeySignInStart(ctx, "192.0.2.1")
	as, _ = a.Get(opts2.RPID, opts2.Challenge)
	if _, err := e.s.PasskeySignInFinish(ctx, id1, asResp(as), dev("x"), ""); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("crossed ceremony: %v", err)
	}
	// Expired ceremony.
	id, opts, _ = e.s.PasskeySignInStart(ctx, "192.0.2.1")
	e.c.add(passkey.CeremonyTTL + time.Second)
	as, _ = a.Get(opts.RPID, opts.Challenge)
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("x"), ""); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("expired ceremony: %v", err)
	}

	// Registration ceremony crossed between users: B finishing A's.
	rid, ropts, _ := e.s.PasskeyRegisterStart(ctx, pa)
	n, _ := passkeytest.New(pkOrigin)
	r, _ := n.Create(ropts.RPID, ropts.Challenge, ropts.UserHandle)
	if _, err := e.s.PasskeyRegisterFinish(ctx, pb, rid, "", passkey.RegistrationResponse{CredentialID: r.CredentialID, ClientDataJSON: r.ClientDataJSON, AttestationObject: r.AttestationObject}); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("crossed registration: %v", err)
	}
	// A sign-in ceremony id is no registration ceremony.
	lid, _, _ := e.s.PasskeySignInStart(ctx, "192.0.2.1")
	if _, err := e.s.PasskeyRegisterFinish(ctx, pa, lid, "", passkey.RegistrationResponse{CredentialID: r.CredentialID, ClientDataJSON: r.ClientDataJSON, AttestationObject: r.AttestationObject}); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("login ceremony used to register: %v", err)
	}

	// Origin and RP id mismatches.
	a.Origin = "https://evil.test"
	if _, err := passkeySignIn(e.s, a); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("origin: %v", err)
	}
	a.Origin = pkOrigin
	id, opts, _ = e.s.PasskeySignInStart(ctx, "192.0.2.1")
	as, _ = a.Get("evil.test", opts.Challenge)
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("x"), ""); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("rp id: %v", err)
	}

	// Sign-count regression is refused and logged.
	a.SignCount = 1
	if _, err := passkeySignIn(e.s, a); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("regressed counter: %v", err)
	}
	if !strings.Contains(e.logs.String(), "counter went back") {
		t.Fatal("regression not logged")
	}
	a.SignCount = 100
	if _, err := passkeySignIn(e.s, a); err != nil {
		t.Fatalf("after the counter moves on: %v", err)
	}

	// Own passkeys only: B cannot rename or delete A's.
	if _, err := e.s.RenamePasskey(ctx, ub.ID, pkA.ID, "mine"); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("rename other's: %v", err)
	}
	if err := e.s.DeletePasskey(ctx, ub.ID, pkA.ID); !errors.Is(err, auth.ErrNotFound) {
		t.Fatalf("delete other's: %v", err)
	}
	if got, err := e.s.RenamePasskey(ctx, ua.ID, pkA.ID, "phone"); err != nil || got.Name != "phone" {
		t.Fatalf("rename: %v %+v", err, got)
	}
	if err := e.s.DeletePasskey(ctx, ua.ID, pkA.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := passkeySignIn(e.s, a); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("deleted passkey: %v", err)
	}

	// A disabled account cannot sign in with its passkey.
	off := true
	if _, err := e.s.UpdateUser(ctx, ub.ID, auth.UserPatch{Disabled: &off}); err != nil {
		t.Fatal(err)
	}
	if _, err := passkeySignIn(e.s, b); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("disabled: %v", err)
	}
}

func TestSecPasskeyCapAndExclusion(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	e.user(t, "a@example.com")
	p := e.principal(t, e.emailSignIn(t, "a@example.com", "laptop"))
	a, _ := registerPasskey(t, e.s, p)
	_, opts, err := e.s.PasskeyRegisterStart(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	if len(opts.Exclude) != 1 || !bytes.Equal(opts.Exclude[0].ID, a.CredentialID) {
		t.Fatalf("exclude %+v", opts.Exclude)
	}
	// Registering the same credential again is refused.
	id, opts, _ := e.s.PasskeyRegisterStart(ctx, p)
	r, _ := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	if _, err := e.s.PasskeyRegisterFinish(ctx, p, id, "", passkey.RegistrationResponse{CredentialID: r.CredentialID, ClientDataJSON: r.ClientDataJSON, AttestationObject: r.AttestationObject}); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("duplicate: %v", err)
	}
	for range auth.MaxPasskeys - 1 {
		registerPasskey(t, e.s, p)
	}
	if _, _, err := e.s.PasskeyRegisterStart(ctx, p); !errors.Is(err, auth.ErrPasskeyLimit) {
		t.Fatalf("cap: %v", err)
	}
}

func TestSecPasskeysDisabled(t *testing.T) {
	e := newSigninEnv(t, func(c *auth.Config) { c.Passkeys = nil })
	if _, _, err := e.s.PasskeySignInStart(context.Background(), "192.0.2.1"); !errors.Is(err, auth.ErrPasskeysDisabled) {
		t.Fatal(err)
	}
}

func TestSecPairing(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	u := e.user(t, "a@example.com")
	other := e.user(t, "b@example.com")
	p := e.principal(t, e.emailSignIn(t, "a@example.com", "phone"))
	pb := e.principal(t, e.emailSignIn(t, "b@example.com", "phone"))

	tv := auth.DeviceParams{Name: "Living room", Platform: "tvos", AppVersion: "1.0"}
	st, err := e.s.PairStart(ctx, tv, "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	if len(st.UserCode) != 9 || st.UserCode[4] != '-' || st.ExpiresIn != auth.PairTTL || st.Interval != auth.PairInterval {
		t.Fatalf("start %+v", st)
	}
	if r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7"); err != nil || r.Status != auth.PairPending {
		t.Fatalf("poll: %v %+v", err, r)
	}
	// Polling faster than the interval.
	var rl *auth.RateLimitedError
	if _, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7"); !errors.As(err, &rl) {
		t.Fatalf("fast poll: %v", err)
	}
	req, err := e.s.PairLookup(ctx, p, strings.ToLower(strings.ReplaceAll(st.UserCode, "-", " ")), "192.0.2.1")
	if err != nil || req.DeviceName != "Living room" || req.DevicePlatform != "tvos" {
		t.Fatalf("lookup %v %+v", err, req)
	}
	if err := e.s.PairDecide(ctx, p, st.UserCode, true, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	// Decided: no second decision, by anyone.
	if err := e.s.PairDecide(ctx, pb, st.UserCode, false, "192.0.2.2"); !errors.Is(err, auth.ErrBadPairingCode) {
		t.Fatalf("second decision: %v", err)
	}
	e.c.add(auth.PairInterval)
	r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7")
	if err != nil || r.Status != auth.PairApproved || r.Tokens.UserID != u.ID || r.Tokens.AccessToken == "" {
		t.Fatalf("approved poll: %v %+v", err, r.Status)
	}
	tp := e.principal(t, r.Tokens)
	if tp.UserID != u.ID || tp.DeviceID == p.DeviceID {
		t.Fatal("TV is not a new device of the approver")
	}
	// Tokens are delivered once.
	e.c.add(auth.PairInterval)
	if r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7"); err != nil || r.Status != auth.PairExpired || r.Tokens.AccessToken != "" {
		t.Fatalf("second delivery: %v %+v", err, r)
	}

	// Denied.
	st, _ = e.s.PairStart(ctx, tv, "192.0.2.7")
	if err := e.s.PairDecide(ctx, pb, st.UserCode, false, "192.0.2.2"); err != nil {
		t.Fatal(err)
	}
	if r, _ := e.s.PairPoll(ctx, st.DeviceCode, ""); r.Status != auth.PairDenied {
		t.Fatalf("denied: %+v", r)
	}
	_ = other

	// Expired.
	st, _ = e.s.PairStart(ctx, tv, "192.0.2.7")
	e.c.add(auth.PairTTL + time.Second)
	if _, err := e.s.PairLookup(ctx, p, st.UserCode, ""); !errors.Is(err, auth.ErrBadPairingCode) {
		t.Fatalf("expired lookup: %v", err)
	}
	if r, _ := e.s.PairPoll(ctx, st.DeviceCode, ""); r.Status != auth.PairExpired {
		t.Fatalf("expired: %+v", r)
	}
	// Malformed device code.
	if _, err := e.s.PairPoll(ctx, "short", ""); !errors.Is(err, auth.ErrBadDeviceCode) {
		t.Fatal(err)
	}

	// Wrong user codes: the guesser is limited, the pairing survives.
	st, _ = e.s.PairStart(ctx, tv, "192.0.2.7")
	for i := range 10 {
		if _, err := e.s.PairLookup(ctx, pb, "CCCC-CCCC", "192.0.2.66"); !errors.Is(err, auth.ErrBadPairingCode) {
			t.Fatalf("guess %d: %v", i, err)
		}
	}
	if _, err := e.s.PairLookup(ctx, pb, st.UserCode, "192.0.2.66"); !errors.As(err, &rl) {
		t.Fatalf("guesser not limited: %v", err)
	}
	// Another user on another address still pairs; right codes are free.
	for range 15 {
		if _, err := e.s.PairLookup(ctx, p, st.UserCode, "192.0.2.1"); err != nil {
			t.Fatalf("right code: %v", err)
		}
	}
	if err := e.s.PairDecide(ctx, p, st.UserCode, true, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
}

func TestSecAuthKeyFile(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	k1, err := auth.LoadOrCreateKey(root, nil)
	if err != nil || len(k1) != 32 {
		t.Fatalf("%v %d", err, len(k1))
	}
	st, _ := os.Stat(filepath.Join(dir, auth.KeyFile))
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	k2, _ := auth.LoadOrCreateKey(root, nil)
	if !bytes.Equal(k1, k2) {
		t.Fatal("key changed")
	}
	if _, err := auth.LoadOrCreateKey(root, []byte("short")); err == nil {
		t.Fatal("short configured key accepted")
	}
	os.WriteFile(filepath.Join(dir, auth.KeyFile), []byte("short"), 0o600)
	if _, err := auth.LoadOrCreateKey(root, nil); err == nil {
		t.Fatal("short key file accepted")
	}
}
