package passkey_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey/passkeytest"
)

// FuzzX6Registration feeds mangled attestation objects and client data to
// the registration check against one fixed ceremony: never a panic, and
// anything that verifies must be the honest answer.
func FuzzX6Registration(f *testing.F) {
	s, err := passkey.New(passkey.Config{RPID: rpID, RPName: "cueMarkD", Origin: origin})
	if err != nil {
		f.Fatal(err)
	}
	u := passkey.User{Handle: []byte("user-1"), Name: "u", DisplayName: "u"}
	opts, state, err := s.BeginRegistration(u)
	if err != nil {
		f.Fatal(err)
	}
	a, _ := passkeytest.New(origin)
	reg, _ := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	f.Add(reg.CredentialID, reg.ClientDataJSON, reg.AttestationObject)
	f.Add([]byte{1}, []byte(`{}`), []byte{0xa0})
	f.Add(reg.CredentialID, reg.ClientDataJSON, append(append([]byte{}, reg.AttestationObject...), 0xf6))
	f.Add(reg.CredentialID, reg.ClientDataJSON, bytes.Repeat([]byte{0x81}, 5000))
	f.Fuzz(func(t *testing.T, id, cd, att []byte) {
		c, err := s.FinishRegistration(u, state, passkey.RegistrationResponse{CredentialID: id, ClientDataJSON: cd, AttestationObject: att})
		if err == nil && (!bytes.Equal(c.ID, reg.CredentialID) || !bytes.Equal(id, reg.CredentialID)) {
			t.Fatalf("a mangled registration verified: id %x", id)
		}
		if err != nil && !errors.Is(err, passkey.ErrFailed) && !strings.Contains(err.Error(), "passkey:") {
			t.Fatalf("error outside the package's kinds: %v", err)
		}
	})
}

// FuzzX6Assertion does the same for sign-in.
func FuzzX6Assertion(f *testing.F) {
	s, _ := passkey.New(passkey.Config{RPID: rpID, RPName: "cueMarkD", Origin: origin})
	u := passkey.User{Handle: []byte("user-1"), Name: "u", DisplayName: "u"}
	a, _ := passkeytest.New(origin)
	opts, state, _ := s.BeginRegistration(u)
	reg, _ := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	cred, err := s.FinishRegistration(u, state, passkey.RegistrationResponse{CredentialID: reg.CredentialID, ClientDataJSON: reg.ClientDataJSON, AttestationObject: reg.AttestationObject})
	if err != nil {
		f.Fatal(err)
	}
	u.Credentials = []passkey.Credential{cred}
	lo, lstate, err := s.BeginLogin()
	if err != nil {
		f.Fatal(err)
	}
	as, _ := a.Get(lo.RPID, lo.Challenge)
	f.Add(as.CredentialID, as.ClientDataJSON, as.AuthenticatorData, as.Signature, as.UserHandle)
	f.Add([]byte{1}, []byte(`{`), []byte{0}, []byte{0}, []byte{0})
	lookup := func(id, h []byte) (passkey.User, error) {
		if !bytes.Equal(id, cred.ID) {
			return passkey.User{}, errors.New("unknown")
		}
		return u, nil
	}
	f.Fuzz(func(t *testing.T, id, cd, ad, sig, h []byte) {
		_, _, err := s.FinishLogin(lstate, passkey.AssertionResponse{CredentialID: id, ClientDataJSON: cd, AuthenticatorData: ad, Signature: sig, UserHandle: h}, lookup)
		if err == nil && (!bytes.Equal(cd, as.ClientDataJSON) || !bytes.Equal(ad, as.AuthenticatorData)) {
			// A different but valid client data/authenticator data would
			// need a signature we do not have.
			t.Fatalf("a mangled assertion verified")
		}
	})
}

// Pathological encodings: deep nesting, huge declared lengths, duplicate
// keys, indefinite lengths and trailing bytes must be refused quickly.
func TestX6MalformedAttestationNeverPanicsOrStalls(t *testing.T) {
	s := newSvc(t)
	u := passkey.User{Handle: []byte("user-1"), Name: "u", DisplayName: "u"}
	opts, state, _ := s.BeginRegistration(u)
	a, _ := passkeytest.New(origin)
	reg, _ := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	deep := bytes.Repeat([]byte{0x81}, 200000)
	deepMap := bytes.Repeat([]byte{0xa1, 0x61, 'a'}, 100000)
	huge := []byte{0x5b, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}          // 2^64-1 byte string
	hugeMap := []byte{0xbb, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01} // 2^64-1 pairs
	dup := []byte{0xa3, 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0x67, 'a', 't', 't', 'S', 't', 'm', 't', 0xa0}
	indef := []byte{0xbf, 0x63, 'f', 'm', 't', 0x64, 'n', 'o', 'n', 'e', 0xff}
	bigJSON := []byte(`{"type":"webauthn.create","challenge":"` + strings.Repeat("A", 1<<20) + `","origin":"` + origin + `"}`)
	nestJSON := []byte(strings.Repeat(`{"a":`, 100000) + `1` + strings.Repeat(`}`, 100000))
	for name, att := range map[string][]byte{"deep": deep, "deepMap": deepMap, "huge": huge, "hugeMap": hugeMap, "dup": dup, "indef": indef, "empty": nil, "trailing": append(append([]byte{}, reg.AttestationObject...), 0, 0, 0)} {
		start := time.Now()
		_, err := s.FinishRegistration(u, state, passkey.RegistrationResponse{CredentialID: reg.CredentialID, ClientDataJSON: reg.ClientDataJSON, AttestationObject: att})
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: took %v", name, d)
		}
	}
	for name, cd := range map[string][]byte{"big": bigJSON, "nest": nestJSON, "empty": nil, "array": []byte(`[]`), "nul": []byte("{\x00}")} {
		start := time.Now()
		_, err := s.FinishRegistration(u, state, passkey.RegistrationResponse{CredentialID: reg.CredentialID, ClientDataJSON: cd, AttestationObject: reg.AttestationObject})
		if err == nil {
			t.Errorf("client data %s: accepted", name)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("client data %s: took %v", name, d)
		}
	}
	// A state blob that is not JSON, or JSON of another shape, is an
	// error, never a panic.
	for _, st := range [][]byte{nil, []byte("x"), []byte("{}"), []byte(`{"challenge":1}`), bytes.Repeat([]byte("["), 100000)} {
		if _, err := s.FinishRegistration(u, st, passkey.RegistrationResponse{CredentialID: reg.CredentialID, ClientDataJSON: reg.ClientDataJSON, AttestationObject: reg.AttestationObject}); err == nil {
			t.Errorf("state %.10q accepted", st)
		}
		if _, _, err := s.FinishLogin(st, passkey.AssertionResponse{CredentialID: []byte{1}, ClientDataJSON: []byte("{}"), AuthenticatorData: []byte{0}, Signature: []byte{0}, UserHandle: []byte{1}},
			func(_, _ []byte) (passkey.User, error) { return u, nil }); err == nil {
			t.Errorf("login state %.10q accepted", st)
		}
	}
}
