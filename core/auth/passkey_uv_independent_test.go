package auth_test

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey"
	"github.com/it-is-i-lobster-tail/mediavault/core/passkey/passkeytest"
)

// softenCeremony rewrites every stored ceremony's user verification
// requirement from "required" to "preferred": the state a ceremony started
// before the upgrade has.
func softenCeremony(t *testing.T, e *signinEnv) {
	t.Helper()
	rows, err := e.d.Query(`SELECT id, state FROM passkey_ceremonies`)
	if err != nil {
		t.Fatal(err)
	}
	type row struct {
		id    string
		state []byte
	}
	var all []row
	for rows.Next() {
		var r row
		if err := rows.Scan(&r.id, &r.state); err != nil {
			t.Fatal(err)
		}
		all = append(all, r)
	}
	rows.Close()
	n := 0
	for _, r := range all {
		s := bytes.ReplaceAll(r.state, []byte(`"userVerification":"required"`), []byte(`"userVerification":"preferred"`))
		if bytes.Equal(s, r.state) {
			continue
		}
		n++
		if _, err := e.d.Exec(`UPDATE passkey_ceremonies SET state = ? WHERE id = ?`, s, r.id); err != nil {
			t.Fatal(err)
		}
	}
	if n == 0 {
		t.Fatalf("no ceremony state names userVerification required: %q", all)
	}
}

// TestPasskeyRegistrationWithoutUVRefusedWhateverTheCeremonySays is the
// registration twin of the test above.
func TestPasskeyRegistrationWithoutUVRefusedWhateverTheCeremonySays(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	id, opts, err := e.s.PasskeyRegisterStart(ctx, pa)
	if err != nil {
		t.Fatal(err)
	}
	softenCeremony(t, e)
	a, _ := passkeytest.New(pkOrigin)
	a.Flags = 0
	r, err := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.s.PasskeyRegisterFinish(ctx, pa, id, "k", passkey.RegistrationResponse{
		CredentialID: r.CredentialID, ClientDataJSON: r.ClientDataJSON, AttestationObject: r.AttestationObject, Transports: r.Transports,
	})
	if !errors.Is(err, auth.ErrPasskeyFailed) {
		t.Fatalf("a registration without UV on a ceremony that only preferred it: %v, want ErrPasskeyFailed", err)
	}
}

// TestPasskeyLegacyCredentialWithoutUVFailsClosed: a passkey stored as not
// user-verified (registered under "preferred") never signs in, with or
// without the UV flag in the assertion, and nothing panics.
func TestPasskeyLegacyCredentialWithoutUVFailsClosed(t *testing.T) {
	ctx := context.Background()
	e, _, _, pa, _ := x6Two(t)
	a, _ := registerPasskey(t, e.s, pa)
	if _, err := e.d.Exec(`UPDATE passkeys SET user_verified = 0`); err != nil {
		t.Fatal(err)
	}
	for _, flags := range []byte{passkeytest.FlagUV, 0} {
		a.Flags = flags
		_, err := passkeySignIn(e.s, a)
		if err == nil {
			t.Errorf("a credential stored without UV signed in (assertion flags %#x)", flags)
		} else if !errors.Is(err, auth.ErrPasskeyFailed) {
			t.Errorf("flags %#x: %v, want ErrPasskeyFailed", flags, err)
		}
	}
	if list, _ := e.s.ListPasskeys(ctx, pa.UserID); len(list) != 1 {
		t.Errorf("%d passkeys listed, want 1", len(list))
	}
}
