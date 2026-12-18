// Package passkey is the WebAuthn relying party: it creates registration
// and sign-in options and verifies what an authenticator returns. It is
// the only package that imports github.com/go-webauthn/webauthn (a test
// enforces it), and none of that module's types appear in its API: callers
// pass plain values in, keep the ceremony state as opaque bytes, and store
// credentials as the Credential struct below.
//
// It holds no state and does no I/O; the auth package stores ceremonies
// and credentials and decides what a verified result means.
package passkey

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
)

// CeremonyTTL is how long a registration or sign-in ceremony may take.
const CeremonyTTL = 5 * time.Minute

// Errors. Every verification failure wraps ErrFailed; the reason is in the
// message for the server log and is never sent to a client.
var (
	// ErrFailed: the authenticator's response does not verify (wrong
	// challenge, origin or relying party, bad signature, unknown
	// credential, malformed data).
	ErrFailed = errors.New("passkey: verification failed")
	// ErrCounterRegressed: the signature counter did not move forward, a
	// sign of a cloned authenticator. Wraps ErrFailed.
	ErrCounterRegressed = fmt.Errorf("%w: signature counter did not increase", ErrFailed)
)

// Config is the relying party.
type Config struct {
	// RPID is the relying party id: the server's host name. IP addresses
	// are not valid relying party ids.
	RPID string
	// RPName is the name authenticators show for the relying party.
	RPName string
	// Origin is the one origin a response may come from
	// (https://<host>[:port]); native apps with associated domains report
	// the same.
	Origin string
}

// Service creates and verifies ceremonies.
type Service struct {
	w   *webauthn.WebAuthn
	cfg Config
}

// New validates cfg and returns a Service.
func New(cfg Config) (*Service, error) {
	if err := protocol.ValidateRPID(cfg.RPID); err != nil {
		return nil, fmt.Errorf("passkey: relying party id %q: %w", cfg.RPID, err)
	}
	if cfg.RPName == "" {
		return nil, errors.New("passkey: relying party name is required")
	}
	if !strings.HasPrefix(cfg.Origin, "https://") && !strings.HasPrefix(cfg.Origin, "http://localhost") {
		return nil, fmt.Errorf("passkey: origin %q must be https (or http://localhost)", cfg.Origin)
	}
	w, err := webauthn.New(&webauthn.Config{
		RPID:          cfg.RPID,
		RPDisplayName: cfg.RPName,
		RPOrigins:     []string{cfg.Origin},
		// Attestation is not checked: there is no list of acceptable
		// authenticators to check it against.
		AttestationPreference: protocol.PreferNoAttestation,
		// A passkey is a whole sign-in here, not a second factor: presence
		// alone (a security key without a PIN, or a stolen one) is not
		// enough. Platform passkeys always verify the user.
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
			UserVerification: protocol.VerificationRequired,
		},
		Timeouts: webauthn.TimeoutsConfig{
			Login:        webauthn.TimeoutConfig{Enforce: true, Timeout: CeremonyTTL, TimeoutUVD: CeremonyTTL},
			Registration: webauthn.TimeoutConfig{Enforce: true, Timeout: CeremonyTTL, TimeoutUVD: CeremonyTTL},
		},
	})
	if err != nil {
		return nil, fmt.Errorf("passkey: %w", err)
	}
	return &Service{w: w, cfg: cfg}, nil
}

// Config returns the relying party configuration.
func (s *Service) Config() Config { return s.cfg }

// User is an account as the relying party sees it.
type User struct {
	// Handle is the WebAuthn user handle (at most 64 bytes, never shown).
	Handle      []byte
	Name        string
	DisplayName string
	Credentials []Credential
}

// Credential is a stored passkey: what verifying a later sign-in needs.
type Credential struct {
	ID                []byte
	PublicKey         []byte // COSE_Key
	AAGUID            []byte
	SignCount         uint32
	Transports        []string
	AttestationFormat string
	UserVerified      bool
	BackupEligible    bool
	BackupState       bool
}

// Descriptor names a credential to an authenticator.
type Descriptor struct {
	ID         []byte
	Transports []string
}

// CreationOptions are what a client hands its authenticator to create a
// passkey (PublicKeyCredentialCreationOptions).
type CreationOptions struct {
	Challenge       []byte
	RPID            string
	RPName          string
	UserHandle      []byte
	UserName        string
	UserDisplayName string
	// Algorithms are COSE algorithm identifiers, most preferred first.
	Algorithms       []int64
	Timeout          time.Duration
	Exclude          []Descriptor
	ResidentKey      string // "required"
	UserVerification string // "required"
	Attestation      string // "none"
}

// RequestOptions are what a client hands its authenticator to sign in
// (PublicKeyCredentialRequestOptions). There is no allow list: the
// authenticator offers the user's discoverable credentials for the RPID.
type RequestOptions struct {
	Challenge        []byte
	RPID             string
	Timeout          time.Duration
	UserVerification string
}

// RegistrationResponse is the authenticator's answer to CreationOptions.
type RegistrationResponse struct {
	CredentialID      []byte
	ClientDataJSON    []byte
	AttestationObject []byte
	Transports        []string
	// Attachment is "platform", "cross-platform" or "".
	Attachment string
}

// AssertionResponse is the authenticator's answer to RequestOptions.
type AssertionResponse struct {
	CredentialID      []byte
	ClientDataJSON    []byte
	AuthenticatorData []byte
	Signature         []byte
	UserHandle        []byte
}

type waUser struct{ u User }

func (w waUser) WebAuthnID() []byte          { return w.u.Handle }
func (w waUser) WebAuthnName() string        { return w.u.Name }
func (w waUser) WebAuthnDisplayName() string { return w.u.DisplayName }
func (w waUser) WebAuthnCredentials() []webauthn.Credential {
	out := make([]webauthn.Credential, len(w.u.Credentials))
	for i, c := range w.u.Credentials {
		out[i] = toWA(c)
	}
	return out
}

func toWA(c Credential) webauthn.Credential {
	var f protocol.AuthenticatorFlags = protocol.FlagUserPresent
	if c.UserVerified {
		f |= protocol.FlagUserVerified
	}
	if c.BackupEligible {
		f |= protocol.FlagBackupEligible
	}
	if c.BackupState {
		f |= protocol.FlagBackupState
	}
	ts := make([]protocol.AuthenticatorTransport, len(c.Transports))
	for i, t := range c.Transports {
		ts[i] = protocol.AuthenticatorTransport(t)
	}
	return webauthn.Credential{
		ID: c.ID, PublicKey: c.PublicKey, AttestationFormat: c.AttestationFormat, Transport: ts,
		Flags:         webauthn.NewCredentialFlags(f),
		Authenticator: webauthn.Authenticator{AAGUID: c.AAGUID, SignCount: c.SignCount},
	}
}

func fromWA(c *webauthn.Credential) Credential {
	ts := make([]string, 0, len(c.Transport))
	for _, t := range c.Transport {
		ts = append(ts, string(t))
	}
	aaguid := c.Authenticator.AAGUID
	if aaguid == nil {
		aaguid = []byte{}
	}
	return Credential{
		ID: c.ID, PublicKey: c.PublicKey, AAGUID: aaguid, SignCount: c.Authenticator.SignCount,
		Transports: ts, AttestationFormat: c.AttestationFormat,
		UserVerified: c.Flags.UserVerified, BackupEligible: c.Flags.BackupEligible, BackupState: c.Flags.BackupState,
	}
}

func descriptors(ts []protocol.AuthenticatorTransport) []string {
	out := make([]string, len(ts))
	for i, t := range ts {
		out[i] = string(t)
	}
	return out
}

// BeginRegistration returns creation options for u, excluding u's existing
// credentials, and the ceremony state to keep server-side.
func (s *Service) BeginRegistration(u User) (CreationOptions, []byte, error) {
	wu := waUser{u}
	var excl []protocol.CredentialDescriptor
	for _, c := range wu.WebAuthnCredentials() {
		excl = append(excl, c.Descriptor())
	}
	cc, sd, err := s.w.BeginRegistration(wu,
		webauthn.WithExclusions(excl),
		webauthn.WithResidentKeyRequirement(protocol.ResidentKeyRequirementRequired),
		webauthn.WithConveyancePreference(protocol.PreferNoAttestation),
	)
	if err != nil {
		return CreationOptions{}, nil, fmt.Errorf("passkey: begin registration: %w", err)
	}
	state, err := json.Marshal(sd)
	if err != nil {
		return CreationOptions{}, nil, fmt.Errorf("passkey: encode ceremony: %w", err)
	}
	r := cc.Response
	o := CreationOptions{
		Challenge: r.Challenge, RPID: r.RelyingParty.ID, RPName: r.RelyingParty.Name,
		UserHandle: u.Handle, UserName: r.User.Name, UserDisplayName: r.User.DisplayName,
		Timeout:          time.Duration(r.Timeout) * time.Millisecond,
		ResidentKey:      string(protocol.ResidentKeyRequirementRequired),
		UserVerification: string(r.AuthenticatorSelection.UserVerification),
		Attestation:      string(r.Attestation),
	}
	if o.Attestation == "" {
		o.Attestation = string(protocol.PreferNoAttestation)
	}
	for _, p := range r.Parameters {
		o.Algorithms = append(o.Algorithms, int64(p.Algorithm))
	}
	for _, d := range r.CredentialExcludeList {
		o.Exclude = append(o.Exclude, Descriptor{ID: d.CredentialID, Transports: descriptors(d.Transport)})
	}
	return o, state, nil
}

func b64(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

// FinishRegistration verifies the authenticator's response against the
// ceremony state and u (who must be the user the ceremony was begun for)
// and returns the new credential.
func (s *Service) FinishRegistration(u User, state []byte, r RegistrationResponse) (Credential, error) {
	var sd webauthn.SessionData
	if err := json.Unmarshal(state, &sd); err != nil {
		return Credential{}, fmt.Errorf("passkey: decode ceremony: %w", err)
	}
	if len(r.CredentialID) == 0 {
		return Credential{}, fmt.Errorf("%w: empty credential id", ErrFailed)
	}
	type resp struct {
		ClientDataJSON    string   `json:"clientDataJSON"`
		AttestationObject string   `json:"attestationObject"`
		Transports        []string `json:"transports,omitempty"`
	}
	raw, err := json.Marshal(struct {
		ID         string         `json:"id"`
		RawID      string         `json:"rawId"`
		Type       string         `json:"type"`
		Response   resp           `json:"response"`
		Attachment string         `json:"authenticatorAttachment,omitempty"`
		Ext        map[string]any `json:"clientExtensionResults"`
	}{
		ID: b64(r.CredentialID), RawID: b64(r.CredentialID), Type: "public-key",
		Response:   resp{ClientDataJSON: b64(r.ClientDataJSON), AttestationObject: b64(r.AttestationObject), Transports: r.Transports},
		Attachment: r.Attachment, Ext: map[string]any{},
	})
	if err != nil {
		return Credential{}, fmt.Errorf("passkey: encode response: %w", err)
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(raw)
	if err != nil {
		return Credential{}, fmt.Errorf("%w: %v", ErrFailed, describe(err))
	}
	c, err := s.w.CreateCredential(waUser{u}, sd, parsed)
	if err != nil {
		return Credential{}, fmt.Errorf("%w: %v", ErrFailed, describe(err))
	}
	// The library checks the UV flag only when the stored ceremony asked
	// for it; this reads it from the response itself, whatever the ceremony
	// state says.
	if !parsed.Response.AttestationObject.AuthData.Flags.HasUserVerified() {
		return Credential{}, fmt.Errorf("%w: user not verified", ErrFailed)
	}
	return fromWA(c), nil
}

// BeginLogin returns sign-in options without an allow list and the
// ceremony state to keep server-side.
func (s *Service) BeginLogin() (RequestOptions, []byte, error) {
	ca, sd, err := s.w.BeginDiscoverableLogin()
	if err != nil {
		return RequestOptions{}, nil, fmt.Errorf("passkey: begin sign-in: %w", err)
	}
	state, err := json.Marshal(sd)
	if err != nil {
		return RequestOptions{}, nil, fmt.Errorf("passkey: encode ceremony: %w", err)
	}
	r := ca.Response
	return RequestOptions{
		Challenge: r.Challenge, RPID: r.RelyingPartyID,
		Timeout:          time.Duration(r.Timeout) * time.Millisecond,
		UserVerification: string(r.UserVerification),
	}, state, nil
}

// LookupFunc finds the user owning credentialID. It must return an error
// unless that credential exists and belongs to the user whose handle is
// userHandle.
type LookupFunc func(credentialID, userHandle []byte) (User, error)

// FinishLogin verifies a sign-in. lookup finds the credential's owner; the
// returned Credential carries the updated counter and flags to store. A
// counter that did not increase is ErrCounterRegressed. User verification
// is required: an assertion without the UV flag fails, and so does every
// sign-in with a passkey stored as registered without user verification;
// such a passkey has to be registered again (nothing migrates it).
func (s *Service) FinishLogin(state []byte, r AssertionResponse, lookup LookupFunc) (User, Credential, error) {
	var sd webauthn.SessionData
	if err := json.Unmarshal(state, &sd); err != nil {
		return User{}, Credential{}, fmt.Errorf("passkey: decode ceremony: %w", err)
	}
	if len(r.CredentialID) == 0 || len(r.UserHandle) == 0 {
		return User{}, Credential{}, fmt.Errorf("%w: empty credential id or user handle", ErrFailed)
	}
	type resp struct {
		ClientDataJSON    string `json:"clientDataJSON"`
		AuthenticatorData string `json:"authenticatorData"`
		Signature         string `json:"signature"`
		UserHandle        string `json:"userHandle"`
	}
	raw, err := json.Marshal(struct {
		ID       string         `json:"id"`
		RawID    string         `json:"rawId"`
		Type     string         `json:"type"`
		Response resp           `json:"response"`
		Ext      map[string]any `json:"clientExtensionResults"`
	}{
		ID: b64(r.CredentialID), RawID: b64(r.CredentialID), Type: "public-key",
		Response: resp{ClientDataJSON: b64(r.ClientDataJSON), AuthenticatorData: b64(r.AuthenticatorData),
			Signature: b64(r.Signature), UserHandle: b64(r.UserHandle)},
		Ext: map[string]any{},
	})
	if err != nil {
		return User{}, Credential{}, fmt.Errorf("passkey: encode response: %w", err)
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(raw)
	if err != nil {
		return User{}, Credential{}, fmt.Errorf("%w: %v", ErrFailed, describe(err))
	}
	var found User
	handler := func(rawID, userHandle []byte) (webauthn.User, error) {
		u, err := lookup(rawID, userHandle)
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(u.Handle, userHandle) {
			return nil, errors.New("credential belongs to another user")
		}
		found = u
		return waUser{u}, nil
	}
	_, c, err := s.w.ValidatePasskeyLogin(handler, sd, parsed)
	if err != nil {
		return User{}, Credential{}, fmt.Errorf("%w: %v", ErrFailed, describe(err))
	}
	// Both this assertion's own UV flag, whatever the ceremony asked for,
	// and the stored credential's: one registered without user
	// verification never signs in.
	if !parsed.Response.AuthenticatorData.Flags.HasUserVerified() {
		return User{}, Credential{}, fmt.Errorf("%w: user not verified", ErrFailed)
	}
	if !storedVerified(found, c.ID) {
		return User{}, Credential{}, fmt.Errorf("%w: passkey registered without user verification", ErrFailed)
	}
	if c.Authenticator.CloneWarning {
		return found, fromWA(c), ErrCounterRegressed
	}
	return found, fromWA(c), nil
}

// storedVerified reports whether u's stored credential id was registered
// with user verification.
func storedVerified(u User, id []byte) bool {
	for _, c := range u.Credentials {
		if bytes.Equal(c.ID, id) {
			return c.UserVerified
		}
	}
	return false
}

// describe flattens the library's error (its details and developer info)
// into one line for the server log.
func describe(err error) string {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		msg := pe.Details
		if pe.DevInfo != "" {
			msg += " (" + pe.DevInfo + ")"
		}
		if msg != "" {
			return msg
		}
	}
	return err.Error()
}
