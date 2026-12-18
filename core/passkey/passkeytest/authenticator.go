// Package passkeytest is a software WebAuthn authenticator for tests and
// for mediavaultctl, the scripted test client. It is not a real
// authenticator: its key sits in memory (or a file the caller keeps), it
// verifies no user, and it answers whatever it is asked. It uses only the
// standard library (ES256 with crypto/ecdsa and the few CBOR items an
// attestation object needs, encoded by hand in cbor.go), so the CLI can
// use it without importing the WebAuthn library.
package passkeytest

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

// Authenticator flags (WebAuthn section 6.1).
const (
	FlagUP = 0x01 // user present
	FlagUV = 0x04 // user verified
	FlagBE = 0x08 // backup eligible
	FlagBS = 0x10 // backup state
	FlagAT = 0x40 // attested credential data included
)

// coseES256 is COSE algorithm -7, ECDSA with SHA-256 on P-256.
const coseES256 = -7

// Authenticator holds one discoverable credential. The exported fields may
// be changed between calls to shape the next answer (tests use that to
// replay counters, flip flags or claim another origin).
type Authenticator struct {
	Key          *ecdsa.PrivateKey
	CredentialID []byte
	// UserHandle is set by Create from the creation options' user id.
	UserHandle []byte
	// RPID and Origin are what the authenticator claims: the RP id is
	// hashed into the authenticator data, the origin goes into the client
	// data. Create sets RPID from the options; Origin is the caller's.
	RPID   string
	Origin string
	// SignCount is the counter; each Get increases it by one first unless
	// FrozenCounter is set (as synced passkeys report 0 forever).
	SignCount     uint32
	FrozenCounter bool
	// Flags beyond UP: FlagUV, FlagBE, FlagBS.
	Flags byte
	// AAGUID identifies the authenticator model (zeros: none).
	AAGUID [16]byte
}

// New makes an authenticator with a fresh P-256 key and a random 16-byte
// credential id that claims origin.
func New(origin string) (*Authenticator, error) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	id := make([]byte, 16)
	_, _ = rand.Read(id)
	return &Authenticator{Key: k, CredentialID: id, Origin: origin, Flags: FlagUV}, nil
}

// Registration is an answer to creation options, in the shape the
// MediaVault API takes (binary values as bytes; base64url them for JSON).
type Registration struct {
	CredentialID      []byte
	ClientDataJSON    []byte
	AttestationObject []byte
	Transports        []string
}

// Assertion is an answer to request options.
type Assertion struct {
	CredentialID      []byte
	ClientDataJSON    []byte
	AuthenticatorData []byte
	Signature         []byte
	UserHandle        []byte
}

// B64 is the base64url (unpadded) encoding the API uses for binary values.
func B64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// Unb64 decodes B64.
func Unb64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func (a *Authenticator) clientData(typ string, challenge []byte) []byte {
	b, _ := json.Marshal(struct {
		Type        string `json:"type"`
		Challenge   string `json:"challenge"`
		Origin      string `json:"origin"`
		CrossOrigin bool   `json:"crossOrigin"`
	}{typ, B64(challenge), a.Origin, false})
	return b
}

func (a *Authenticator) authData(attested bool) []byte {
	h := sha256.Sum256([]byte(a.RPID))
	out := append([]byte{}, h[:]...)
	flags := byte(FlagUP) | a.Flags
	if attested {
		flags |= FlagAT
	}
	out = append(out, flags)
	out = binary.BigEndian.AppendUint32(out, a.SignCount)
	if attested {
		out = append(out, a.AAGUID[:]...)
		out = binary.BigEndian.AppendUint16(out, uint16(len(a.CredentialID)))
		out = append(out, a.CredentialID...)
		out = append(out, a.coseKey()...)
	}
	return out
}

// coseKey is the public key as a COSE_Key map in CTAP2 canonical order:
// kty 2 (EC2), alg -7, crv 1 (P-256), x, y.
func (a *Authenticator) coseKey() []byte {
	pub, _ := a.Key.PublicKey.ECDH() // P-256 keys always convert
	raw := pub.Bytes()               // 0x04 || x || y
	var e cborEnc
	e.mapHeader(5)
	e.int(1)
	e.int(2)
	e.int(3)
	e.int(coseES256)
	e.int(-1)
	e.int(1)
	e.int(-2)
	e.bytes(raw[1:33])
	e.int(-3)
	e.bytes(raw[33:65])
	return e.b
}

// Create answers creation options: rpID, the challenge and the user
// handle (all from the options). The attestation is "none".
func (a *Authenticator) Create(rpID string, challenge, userHandle []byte) (Registration, error) {
	if rpID == "" || len(challenge) == 0 || len(userHandle) == 0 {
		return Registration{}, errors.New("passkeytest: rp id, challenge and user handle are required")
	}
	a.RPID = rpID
	a.UserHandle = append([]byte(nil), userHandle...)
	var e cborEnc
	e.mapHeader(3)
	e.text("fmt")
	e.text("none")
	e.text("attStmt")
	e.mapHeader(0)
	e.text("authData")
	e.bytes(a.authData(true))
	return Registration{
		CredentialID:      append([]byte(nil), a.CredentialID...),
		ClientDataJSON:    a.clientData("webauthn.create", challenge),
		AttestationObject: e.b,
		Transports:        []string{"internal"},
	}, nil
}

// Get answers request options for rpID with the challenge: it signs
// authenticatorData || SHA-256(clientDataJSON) with ES256.
func (a *Authenticator) Get(rpID string, challenge []byte) (Assertion, error) {
	if len(a.UserHandle) == 0 {
		return Assertion{}, errors.New("passkeytest: no credential: call Create first")
	}
	if rpID != "" {
		a.RPID = rpID
	}
	if !a.FrozenCounter {
		a.SignCount++
	}
	cd := a.clientData("webauthn.get", challenge)
	ad := a.authData(false)
	h := sha256.Sum256(cd)
	msg := append(append([]byte{}, ad...), h[:]...)
	digest := sha256.Sum256(msg)
	sig, err := ecdsa.SignASN1(rand.Reader, a.Key, digest[:])
	if err != nil {
		return Assertion{}, fmt.Errorf("passkeytest: sign: %w", err)
	}
	return Assertion{
		CredentialID: append([]byte(nil), a.CredentialID...), ClientDataJSON: cd,
		AuthenticatorData: ad, Signature: sig, UserHandle: append([]byte(nil), a.UserHandle...),
	}, nil
}

// Stored is an Authenticator's state as JSON, for keeping it in a file
// (0600: the private key is in it).
type Stored struct {
	Key          []byte `json:"key"` // SEC 1 DER
	CredentialID []byte `json:"credential_id"`
	UserHandle   []byte `json:"user_handle"`
	RPID         string `json:"rp_id"`
	Origin       string `json:"origin"`
	SignCount    uint32 `json:"sign_count"`
}

// MarshalJSON encodes the authenticator with its private key.
func (a *Authenticator) MarshalJSON() ([]byte, error) {
	der, err := x509.MarshalECPrivateKey(a.Key)
	if err != nil {
		return nil, err
	}
	return json.Marshal(Stored{Key: der, CredentialID: a.CredentialID, UserHandle: a.UserHandle, RPID: a.RPID, Origin: a.Origin, SignCount: a.SignCount})
}

// UnmarshalJSON restores what MarshalJSON wrote.
func (a *Authenticator) UnmarshalJSON(b []byte) error {
	var s Stored
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	k, err := x509.ParseECPrivateKey(s.Key)
	if err != nil {
		return fmt.Errorf("passkeytest: key: %w", err)
	}
	*a = Authenticator{Key: k, CredentialID: s.CredentialID, UserHandle: s.UserHandle, RPID: s.RPID, Origin: s.Origin, SignCount: s.SignCount, Flags: FlagUV}
	return nil
}
