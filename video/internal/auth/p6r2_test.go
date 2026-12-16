package auth_test

import (
	"context"
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey/passkeytest"
)

// Regression tests for the phase 6 second fix round (R4, R6).

// pairedPrincipal pairs a TV approved by p and returns the TV's principal.
func pairedPrincipal(t *testing.T, e *signinEnv, p auth.Principal) auth.Principal {
	t.Helper()
	ctx := context.Background()
	st, err := e.s.PairStart(ctx, auth.DeviceParams{Name: "TV", Platform: "tvos"}, "192.0.2.7")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.PairDecide(ctx, p, st.UserCode, true, "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	e.c.add(auth.PairInterval)
	r, err := e.s.PairPoll(ctx, st.DeviceCode, "192.0.2.7")
	if err != nil || r.Status != auth.PairApproved {
		t.Fatal(r.Status, err)
	}
	return e.principal(t, r.Tokens)
}

// R4: a paired session cannot register a passkey (start or finish), which
// would give the TV a sign-in that is not "pairing" and so may approve.
func TestP6PairedSessionCannotRegisterPasskey(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	ptv := pairedPrincipal(t, e, pa)
	if _, _, err := e.s.PasskeyRegisterStart(ctx, ptv); !errors.Is(err, auth.ErrPairedRegistrar) || !errors.Is(err, auth.ErrForbidden) {
		t.Fatalf("register start from a paired session: %v", err)
	}
	// A ceremony started by the same user on another session cannot be
	// finished from the paired one either.
	id, opts, err := e.s.PasskeyRegisterStart(ctx, pa)
	if err != nil {
		t.Fatal(err)
	}
	a, err := passkeytest.New(pkOrigin)
	if err != nil {
		t.Fatal(err)
	}
	r, err := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.PasskeyRegisterFinish(ctx, ptv, id, "tv key", passkey.RegistrationResponse{
		CredentialID: r.CredentialID, ClientDataJSON: r.ClientDataJSON, AttestationObject: r.AttestationObject, Transports: r.Transports,
	})
	if !errors.Is(err, auth.ErrPairedRegistrar) {
		t.Fatalf("register finish from a paired session: %v", err)
	}
	if ps, _ := e.s.ListPasskeys(ctx, ptv.UserID); len(ps) != 0 {
		t.Fatalf("a paired session stored a passkey: %+v", ps)
	}
	// The owner's own session still registers.
	registerPasskey(t, e.s, pa)
}

// R6: the zero-width non-joiner and joiner pass the text rule (Persian
// and Indic names, emoji sequences); the other format characters do not.
func TestP6TextAllowsJoiners(t *testing.T) {
	ctx := context.Background()
	e := newSigninEnv(t, nil)
	for _, ok := range []string{"می\u200cخواهم", "क्\u200dष", "\U0001F469\u200d\U0001F4BB laptop"} {
		if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: ok}); err != nil {
			t.Errorf("%+q refused: %v", ok, err)
		}
		if _, err := e.s.PairStart(ctx, auth.DeviceParams{Name: ok, Platform: "tvos"}, "192.0.2.9"); err != nil {
			t.Errorf("device name %+q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"a\u200bb", "a\u200eb", "a\u200fb", "a\u2060b", "a\u202eb"} {
		if _, err := e.s.CreateUser(ctx, auth.CreateUserParams{DisplayName: bad}); !errors.Is(err, auth.ErrInvalid) {
			t.Errorf("%+q accepted: %v", bad, err)
		}
	}
}
