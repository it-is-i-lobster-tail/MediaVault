package auth_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey/passkeytest"
)

// x6cbor writes the few CBOR items a hand-made attestation needs.
type x6cbor struct{ b []byte }

func (e *x6cbor) head(major byte, n uint64) {
	m := major << 5
	switch {
	case n < 24:
		e.b = append(e.b, m|byte(n))
	case n <= 0xff:
		e.b = append(e.b, m|24, byte(n))
	case n <= 0xffff:
		e.b = append(e.b, m|25, byte(n>>8), byte(n))
	default:
		e.b = append(e.b, m|26, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	}
}
func (e *x6cbor) int(v int64) {
	if v >= 0 {
		e.head(0, uint64(v))
		return
	}
	e.head(1, uint64(-1-v))
}
func (e *x6cbor) bytes(b []byte) { e.head(2, uint64(len(b))); e.b = append(e.b, b...) }
func (e *x6cbor) text(s string)  { e.head(3, uint64(len(s))); e.b = append(e.b, s...) }
func (e *x6cbor) mapH(n int)     { e.head(5, uint64(n)) }

// x6reg describes a hand-made registration; zero values are the honest ones.
type x6reg struct {
	rpID       string
	origin     string
	typ        string
	flags      byte // replaces UP|UV|AT when nonzero
	alg        int64
	credID     []byte // in the attested data (the response id stays the authenticator's)
	respID     []byte
	trailing   []byte
	signCount  uint32
	noAttested bool
}

func (r x6reg) build(a *passkeytest.Authenticator, opts passkey.CreationOptions) passkey.RegistrationResponse {
	rp := r.rpID
	if rp == "" {
		rp = opts.RPID
	}
	h := sha256.Sum256([]byte(rp))
	flags := r.flags
	if flags == 0 {
		flags = passkeytest.FlagUP | passkeytest.FlagUV | passkeytest.FlagAT
	}
	ad := append([]byte{}, h[:]...)
	ad = append(ad, flags)
	ad = binary.BigEndian.AppendUint32(ad, r.signCount)
	cid := r.credID
	if cid == nil {
		cid = a.CredentialID
	}
	if !r.noAttested {
		ad = append(ad, make([]byte, 16)...)
		ad = binary.BigEndian.AppendUint16(ad, uint16(len(cid)))
		ad = append(ad, cid...)
		pub, _ := a.Key.PublicKey.ECDH()
		raw := pub.Bytes()
		var k x6cbor
		k.mapH(5)
		k.int(1)
		k.int(2)
		k.int(3)
		alg := r.alg
		if alg == 0 {
			alg = -7
		}
		k.int(alg)
		k.int(-1)
		k.int(1)
		k.int(-2)
		k.bytes(raw[1:33])
		k.int(-3)
		k.bytes(raw[33:65])
		ad = append(ad, k.b...)
	}
	var e x6cbor
	e.mapH(3)
	e.text("fmt")
	e.text("none")
	e.text("attStmt")
	e.mapH(0)
	e.text("authData")
	e.bytes(ad)
	e.b = append(e.b, r.trailing...)
	typ := r.typ
	if typ == "" {
		typ = "webauthn.create"
	}
	origin := r.origin
	if origin == "" {
		origin = pkOrigin
	}
	cd, _ := json.Marshal(map[string]any{"type": typ, "challenge": passkeytest.B64(opts.Challenge), "origin": origin})
	id := r.respID
	if id == nil {
		id = a.CredentialID
	}
	return passkey.RegistrationResponse{CredentialID: id, ClientDataJSON: cd, AttestationObject: e.b}
}

// x6get is a hand-made assertion signed with a's key.
type x6get struct {
	rpID, origin, typ string
	flags             byte
	count             uint32
	handle            []byte
	credID            []byte
	badSig            bool
}

func (g x6get) build(a *passkeytest.Authenticator, opts passkey.RequestOptions) passkey.AssertionResponse {
	rp := g.rpID
	if rp == "" {
		rp = opts.RPID
	}
	h := sha256.Sum256([]byte(rp))
	flags := g.flags
	if flags == 0 {
		flags = passkeytest.FlagUP | passkeytest.FlagUV
	}
	ad := append([]byte{}, h[:]...)
	ad = append(ad, flags)
	ad = binary.BigEndian.AppendUint32(ad, g.count)
	origin, typ := g.origin, g.typ
	if origin == "" {
		origin = pkOrigin
	}
	if typ == "" {
		typ = "webauthn.get"
	}
	cd, _ := json.Marshal(map[string]any{"type": typ, "challenge": passkeytest.B64(opts.Challenge), "origin": origin})
	ch := sha256.Sum256(cd)
	digest := sha256.Sum256(append(append([]byte{}, ad...), ch[:]...))
	sig, _ := ecdsa.SignASN1(rand.Reader, a.Key, digest[:])
	if g.badSig {
		sig[len(sig)-1] ^= 1
	}
	hd := g.handle
	if hd == nil {
		hd = a.UserHandle
	}
	cid := g.credID
	if cid == nil {
		cid = a.CredentialID
	}
	return passkey.AssertionResponse{CredentialID: cid, ClientDataJSON: cd, AuthenticatorData: ad, Signature: sig, UserHandle: hd}
}

func x6Reg(t *testing.T, e *signinEnv, p auth.Principal, a *passkeytest.Authenticator, r x6reg) error {
	t.Helper()
	ctx := context.Background()
	id, opts, err := e.s.PasskeyRegisterStart(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	a.UserHandle = opts.UserHandle
	a.RPID = opts.RPID
	_, err = e.s.PasskeyRegisterFinish(ctx, p, id, "", r.build(a, opts))
	return err
}

func x6Two(t *testing.T) (*signinEnv, auth.User, auth.User, auth.Principal, auth.Principal) {
	t.Helper()
	e := newSigninEnv(t, nil)
	ua := e.user(t, "a@example.com")
	ub := e.user(t, "b@example.com")
	pa := e.principal(t, e.emailSignIn(t, "a@example.com", "laptop"))
	pb := e.principal(t, e.emailSignIn(t, "b@example.com", "laptop"))
	return e, ua, ub, pa, pb
}

func TestX6PasskeyRegistrationVariants(t *testing.T) {
	e, _, _, pa, _ := x6Two(t)
	honest := func() *passkeytest.Authenticator {
		a, _ := passkeytest.New(pkOrigin)
		return a
	}
	bad := map[string]x6reg{
		"wrong rp id hash":      {rpID: "evil.test"},
		"subdomain rp id":       {rpID: "sub.mediavault.test"},
		"upper-case rp id":      {rpID: "MEDIAVAULT.test"},
		"origin evil":           {origin: "https://evil.test"},
		"origin http":           {origin: "http://mediavault.test"},
		"origin port":           {origin: "https://mediavault.test:8443"},
		"origin trailing dot":   {origin: "https://mediavault.test."},
		"origin subdomain":      {origin: "https://a.mediavault.test"},
		"origin userinfo":       {origin: "https://mediavault.test@evil.test"},
		"type get":              {typ: "webauthn.get"},
		"no attested data flag": {flags: passkeytest.FlagUP | passkeytest.FlagUV},
		"user presence missing": {flags: passkeytest.FlagUV | passkeytest.FlagAT},
		"backup state w/o elig": {flags: passkeytest.FlagUP | passkeytest.FlagUV | passkeytest.FlagAT | passkeytest.FlagBS},
		"unsupported alg":       {alg: -999},
		"alg RS1":               {alg: -65535},
		"trailing cbor bytes":   {trailing: []byte{0xf6, 0xf6}},
		"id mismatch":           {respID: []byte("another-credential-id")},
		"empty attested id":     {credID: []byte{}, respID: []byte{}},
	}
	for name, r := range bad {
		if err := x6Reg(t, e, pa, honest(), r); err == nil {
			t.Errorf("registration accepted: %s", name)
		} else if !errors.Is(err, auth.ErrPasskeyFailed) {
			t.Errorf("%s: error is %v, want ErrPasskeyFailed", name, err)
		}
	}
	list, _ := e.s.ListPasskeys(context.Background(), pa.UserID)
	if len(list) != 0 {
		t.Fatalf("%d passkeys stored by refused registrations", len(list))
	}
	// The honest one passes through the same hand-made path.
	if err := x6Reg(t, e, pa, honest(), x6reg{}); err != nil {
		t.Fatalf("honest hand-made registration refused (test bug?): %v", err)
	}
}

func TestX6PasskeySignInVariants(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	a, _ := registerPasskey(t, e.s, pa)
	try := func(g x6get) error {
		id, opts, err := e.s.PasskeySignInStart(ctx, "192.0.2.1")
		if err != nil {
			t.Fatal(err)
		}
		_, err = e.s.PasskeySignInFinish(ctx, id, g.build(a, opts), dev("x"), "192.0.2.1")
		return err
	}
	if err := try(x6get{count: 5}); err != nil {
		t.Fatalf("honest assertion refused (test bug?): %v", err)
	}
	bad := map[string]x6get{
		"counter equal":         {count: 5},
		"counter lower":         {count: 2},
		"counter zero":          {count: 0},
		"rp id upper":           {rpID: "MEDIAVAULT.test", count: 9},
		"rp id trailing dot":    {rpID: "mediavault.test.", count: 9},
		"rp id subdomain":       {rpID: "a.mediavault.test", count: 9},
		"origin http":           {origin: "http://mediavault.test", count: 9},
		"origin trailing dot":   {origin: "https://mediavault.test.", count: 9},
		"origin subdomain":      {origin: "https://a.mediavault.test", count: 9},
		"type create":           {typ: "webauthn.create", count: 9},
		"user presence missing": {flags: passkeytest.FlagUV, count: 9},
		"backup state w/o elig": {flags: passkeytest.FlagUP | passkeytest.FlagUV | passkeytest.FlagBS, count: 9},
		"bad signature":         {badSig: true, count: 9},
		"handle of other user":  {handle: []byte("11111111-1111-4111-8111-111111111111"), count: 9},
		"handle empty-ish":      {handle: []byte{0}, count: 9},
		"unknown credential":    {credID: []byte("nope"), count: 9},
	}
	for name, g := range bad {
		if err := try(g); !errors.Is(err, auth.ErrPasskeyFailed) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A failed attempt never moves the stored counter: 6 still works.
	if err := try(x6get{count: 6}); err != nil {
		t.Fatalf("counter 6 after refused attempts: %v", err)
	}
	// Backup eligibility is fixed at registration: a later assertion that
	// claims it is refused.
	if err := try(x6get{flags: passkeytest.FlagUP | passkeytest.FlagUV | passkeytest.FlagBE, count: 8}); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Errorf("backup eligibility flipped after registration: %v", err)
	}
	_ = ua
}

// TestPasskeySignInWithoutUVRefused: user verification is required. Options
// ask for it, and a registration or an assertion whose authenticator data
// lacks the UV flag (presence alone: a security key without a PIN) is
// refused, with no passkey stored and no session started.
func TestPasskeySignInWithoutUVRefused(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	a, _ := passkeytest.New(pkOrigin)
	if err := x6Reg(t, e, pa, a, x6reg{flags: passkeytest.FlagUP | passkeytest.FlagAT}); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("registration without UV: %v, want ErrPasskeyFailed", err)
	}
	if list, _ := e.s.ListPasskeys(ctx, pa.UserID); len(list) != 0 {
		t.Fatalf("%d passkeys stored by a registration without UV", len(list))
	}
	_, ropts, err := e.s.PasskeyRegisterStart(ctx, pa)
	if err != nil {
		t.Fatal(err)
	}
	if ropts.UserVerification != "required" {
		t.Errorf("registration options ask for user verification %q", ropts.UserVerification)
	}

	a, _ = registerPasskey(t, e.s, pa)
	_, sopts, err := e.s.PasskeySignInStart(ctx, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	if sopts.UserVerification != "required" {
		t.Errorf("sign-in options ask for user verification %q", sopts.UserVerification)
	}
	a.Flags = 0 // user present only
	if _, err := passkeySignIn(e.s, a); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("sign-in without UV: %v, want ErrPasskeyFailed", err)
	}
	if devs, _ := e.s.ListDevices(ctx, ua.ID); len(devs) != 1 {
		t.Fatalf("%d devices after a refused sign-in, want only the email one", len(devs))
	}
	a.Flags = passkeytest.FlagUV
	if ts, err := passkeySignIn(e.s, a); err != nil || ts.UserID != ua.ID {
		t.Fatalf("sign-in with UV: %+v %v", ts, err)
	}
}

func TestX6PasskeyCounterZeroRules(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	a, _ := registerPasskey(t, e.s, pa)
	a.FrozenCounter = true
	a.SignCount = 0
	for i := range 3 {
		if _, err := passkeySignIn(e.s, a); err != nil {
			t.Fatalf("zero counter forever (synced passkeys), try %d: %v", i, err)
		}
	}
	// Once a non-zero counter was seen, zero is a regression.
	a.FrozenCounter = false
	a.SignCount = 10
	if _, err := passkeySignIn(e.s, a); err != nil {
		t.Fatal(err)
	}
	a.FrozenCounter, a.SignCount = true, 0
	if _, err := passkeySignIn(e.s, a); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("counter back to zero: %v", err)
	}
	_ = ctx
}

func TestX6PasskeyCredentialIDCollisionAcrossUsers(t *testing.T) {
	ctx := context.Background()
	e, ua, ub, pa, pb := x6Two(t)
	a, _ := registerPasskey(t, e.s, pa)
	// B registers the very credential id A holds, with B's own key.
	b, _ := passkeytest.New(pkOrigin)
	b.CredentialID = append([]byte(nil), a.CredentialID...)
	err := x6Reg(t, e, pb, b, x6reg{})
	if !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("collision: %v", err)
	}
	// Same answer as any other refusal (no oracle on the id's existence).
	c, _ := passkeytest.New(pkOrigin)
	err2 := x6Reg(t, e, pb, c, x6reg{origin: "https://evil.test"})
	if err == nil || err2 == nil || err.Error() != err2.Error() {
		t.Fatalf("different errors: %v / %v", err, err2)
	}
	// A is untouched and still signs in as A; B's creation options never
	// listed A's credential.
	if ts, err := passkeySignIn(e.s, a); err != nil || ts.UserID != ua.ID {
		t.Fatalf("A broke: %v", err)
	}
	_, opts, _ := e.s.PasskeyRegisterStart(ctx, pb)
	for _, d := range opts.Exclude {
		if bytes.Equal(d.ID, a.CredentialID) {
			t.Fatal("A's credential id in B's exclude list")
		}
	}
	// Even if B holds the id after A deleted it, A's old key never works.
	l, _ := e.s.ListPasskeys(ctx, ua.ID)
	_ = e.s.DeletePasskey(ctx, ua.ID, l[0].ID)
	if err := x6Reg(t, e, pb, b, x6reg{}); err != nil {
		t.Fatalf("B registering the freed id: %v", err)
	}
	if ts, err := passkeySignIn(e.s, a); err == nil {
		t.Fatalf("A's old key signed in as %s", ts.UserID)
	}
	if ts, err := passkeySignIn(e.s, b); err != nil || ts.UserID != ub.ID {
		t.Fatalf("B: %v", err)
	}
}

func TestX6PasskeyCeremonyStateChanges(t *testing.T) {
	ctx := context.Background()
	e, ua, ub, pa, pb := x6Two(t)
	a, pk := registerPasskey(t, e.s, pa)
	b, _ := registerPasskey(t, e.s, pb)

	// Passkey deleted between start and finish.
	id, opts, _ := e.s.PasskeySignInStart(ctx, "192.0.2.1")
	as, _ := a.Get(opts.RPID, opts.Challenge)
	if err := e.s.DeletePasskey(ctx, ua.ID, pk.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("x"), ""); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("deleted mid-ceremony: %v", err)
	}
	// User deleted (and disabled) between start and finish.
	id, opts, _ = e.s.PasskeySignInStart(ctx, "192.0.2.1")
	as, _ = b.Get(opts.RPID, opts.Challenge)
	off := true
	if _, err := e.s.UpdateUser(ctx, ub.ID, auth.UserPatch{Disabled: &off}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("x"), ""); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("disabled mid-ceremony: %v", err)
	}
	on := false
	_, _ = e.s.UpdateUser(ctx, ub.ID, auth.UserPatch{Disabled: &on})
	id, opts, _ = e.s.PasskeySignInStart(ctx, "192.0.2.1")
	as, _ = b.Get(opts.RPID, opts.Challenge)
	// make b deletable: promote a to admin so b may be deleted
	yes := true
	_, _ = e.s.UpdateUser(ctx, ua.ID, auth.UserPatch{IsAdmin: &yes})
	if err := e.s.DeleteUser(ctx, ub.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("x"), ""); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("deleted user mid-ceremony: %v", err)
	}
	// Registration whose user is deleted mid-ceremony stores nothing.
	rid, ropts, err := e.s.PasskeyRegisterStart(ctx, pb)
	if err == nil {
		t.Fatalf("registration for a deleted user started: %v %v", rid, ropts.RPID)
	}
}

func TestX6PasskeyTwoFinishesAtOnce(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	a, _ := registerPasskey(t, e.s, pa)
	id, opts, _ := e.s.PasskeySignInStart(ctx, "192.0.2.1")
	as, _ := a.Get(opts.RPID, opts.Challenge)
	var ok atomic.Int32
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ts, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev(fmt.Sprint("d", i)), "192.0.2.1")
			if err == nil {
				if ts.UserID != ua.ID {
					t.Error("wrong user")
				}
				ok.Add(1)
			} else if !errors.Is(err, auth.ErrPasskeyFailed) {
				t.Errorf("unexpected %v", err)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d sign-ins from one ceremony", ok.Load())
	}
	// Same for registration: one ceremony, several finishes, one passkey.
	rid, ropts, _ := e.s.PasskeyRegisterStart(ctx, pa)
	n, _ := passkeytest.New(pkOrigin)
	r, _ := n.Create(ropts.RPID, ropts.Challenge, ropts.UserHandle)
	ok.Store(0)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := e.s.PasskeyRegisterFinish(ctx, pa, rid, "", passkey.RegistrationResponse{CredentialID: r.CredentialID, ClientDataJSON: r.ClientDataJSON, AttestationObject: r.AttestationObject}); err == nil {
				ok.Add(1)
			}
		}()
	}
	wg.Wait()
	if ok.Load() != 1 {
		t.Fatalf("%d registrations from one ceremony", ok.Load())
	}
}

func TestX6PasskeyCapUnderConcurrency(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	for range auth.MaxPasskeys - 2 {
		registerPasskey(t, e.s, pa)
	}
	type pending struct {
		id string
		r  passkeytest.Registration
	}
	var ps []pending
	for range 8 {
		id, opts, err := e.s.PasskeyRegisterStart(ctx, pa)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := passkeytest.New(pkOrigin)
		r, _ := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
		ps = append(ps, pending{id, r})
	}
	var wg sync.WaitGroup
	for _, p := range ps {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = e.s.PasskeyRegisterFinish(ctx, pa, p.id, "", passkey.RegistrationResponse{CredentialID: p.r.CredentialID, ClientDataJSON: p.r.ClientDataJSON, AttestationObject: p.r.AttestationObject})
		}()
	}
	wg.Wait()
	l, _ := e.s.ListPasskeys(ctx, ua.ID)
	if len(l) != auth.MaxPasskeys {
		t.Fatalf("%d passkeys, want exactly the cap %d", len(l), auth.MaxPasskeys)
	}
}

func TestX6PasskeyRenameHostile(t *testing.T) {
	ctx := context.Background()
	e, ua, _, pa, _ := x6Two(t)
	_, pk := registerPasskey(t, e.s, pa)
	for _, n := range []string{"a\nb", "a\rb", "a\x00b", "a\x7fb", "a\x1bb", "a\tb", strings.Repeat("x", 65), strings.Repeat("é", 33), "\xff\xfe"} {
		if _, err := e.s.RenamePasskey(ctx, ua.ID, pk.ID, n); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("name %.20q accepted: %v", n, err)
		}
	}
	// C1 controls and line separators are control characters too.
	for _, n := range []string{"a\u0085b", "a b", "a b"} {
		if _, err := e.s.RenamePasskey(ctx, ua.ID, pk.ID, n); err == nil {
			t.Errorf("name with %q accepted (a line break in a list shown to the user)", n)
		}
	}
	if got, err := e.s.RenamePasskey(ctx, ua.ID, pk.ID, strings.Repeat("x", 64)); err != nil || len(got.Name) != 64 {
		t.Fatalf("64 bytes: %v", err)
	}
	if got, err := e.s.RenamePasskey(ctx, ua.ID, pk.ID, "  "); err != nil || got.Name != "Passkey" {
		t.Fatalf("blank rename: %v %q", err, got.Name)
	}
}

func TestX6PasskeyCeremonyTableBounded(t *testing.T) {
	ctx := context.Background()
	e, _, _, _, _ := x6Two(t)
	var refused int
	for range 10300 {
		if _, _, err := e.s.PasskeySignInStart(ctx, "192.0.2.1"); err != nil {
			var rl *auth.RateLimitedError
			if !errors.As(err, &rl) {
				t.Fatal(err)
			}
			refused++
		}
	}
	if refused == 0 {
		t.Fatal("10300 live ceremonies: the table is unbounded")
	}
	// Expired ceremonies are swept by the next start, so the table
	// recovers on its own.
	e.c.add(passkey.CeremonyTTL + time.Second)
	if _, _, err := e.s.PasskeySignInStart(ctx, "192.0.2.1"); err != nil {
		t.Fatalf("after expiry: %v", err)
	}
}

// TestPasskeySignInWithoutUVRefusedWhateverTheCeremonySays: the sign-in
// itself, not only the options it was given, refuses an assertion whose
// authenticator data lacks the UV flag. A ceremony begun before the upgrade
// asked only for "preferred"; finishing it after must not let presence
// alone sign in.
func TestPasskeySignInWithoutUVRefusedWhateverTheCeremonySays(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	a, _ := registerPasskey(t, e.s, pa)
	id, opts, err := e.s.PasskeySignInStart(ctx, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	softenCeremony(t, e)
	a.Flags = 0 // user present, not verified
	as, err := a.Get(opts.RPID, opts.Challenge)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.s.PasskeySignInFinish(ctx, id, asResp(as), dev("tv"), "192.0.2.9"); !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("an assertion without UV on a ceremony that only preferred it: %v, want ErrPasskeyFailed", err)
	}
}
