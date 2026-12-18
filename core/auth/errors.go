package auth

import (
	"errors"
	"fmt"
	"time"
)

// Error kinds. The api layer maps these to problem responses with
// errors.Is; the more specific errors below wrap one of them, so a handler
// that only knows the kinds still answers correctly.
var (
	// ErrUnauthenticated: no valid credential (missing, unknown, expired or
	// revoked token, or a disabled account).
	ErrUnauthenticated = errors.New("auth: unauthenticated")
	// ErrForbidden: authenticated but not allowed.
	ErrForbidden = errors.New("auth: forbidden")
	// ErrNotFound: the user or device does not exist (or is not the caller's).
	ErrNotFound = errors.New("auth: not found")
	// ErrConflict: the change conflicts with current state.
	ErrConflict = errors.New("auth: conflict")
	// ErrInvalid: the request is malformed or names something unacceptable.
	ErrInvalid = errors.New("auth: invalid request")
	// ErrUnavailable: the OIDC issuer cannot be reached, or OIDC is not
	// configured.
	ErrUnavailable = errors.New("auth: unavailable")
	// ErrRateLimited is matched by every *RateLimitedError.
	ErrRateLimited = errors.New("auth: rate limited")
)

// Specific errors, each wrapping one kind.
var (
	// ErrTokenExpired: a known access token past its expiry. The client
	// should refresh. Wraps ErrUnauthenticated.
	ErrTokenExpired = kind("auth: access token expired", ErrUnauthenticated)
	// ErrTokenReused: a rotated-out refresh token was presented again. The
	// session has been revoked. Wraps ErrUnauthenticated.
	ErrTokenReused = kind("auth: refresh token reused; session revoked", ErrUnauthenticated)
	// ErrLastAdmin: the change would leave no enabled admin. Wraps ErrConflict.
	ErrLastAdmin = kind("auth: would remove the last admin", ErrConflict)
	// ErrOwnsLibraries: the user to delete owns a library. Wraps ErrConflict.
	ErrOwnsLibraries = kind("auth: the user owns libraries", ErrConflict)
	// ErrAdminExists: a setup code cannot be claimed once an admin exists.
	// Wraps ErrConflict.
	ErrAdminExists = kind("auth: an admin already exists", ErrConflict)
	// ErrBadSetupCode: the setup code is wrong, expired, burned or absent.
	// Wraps ErrForbidden.
	ErrBadSetupCode = kind("auth: setup code invalid", ErrForbidden)
	// ErrRedirectNotAllowed: the client redirect URI is not on the
	// allowlist. Wraps ErrInvalid.
	ErrRedirectNotAllowed = kind("auth: redirect uri not allowed", ErrInvalid)
	// ErrBadFlowState: the callback state is unknown, used or expired; there
	// is no client to redirect to. Wraps ErrInvalid.
	ErrBadFlowState = kind("auth: sign-in state unknown or expired", ErrInvalid)
	// ErrBadLoginCode: the login code is unknown, used or expired, or the
	// PKCE verifier does not match. Wraps ErrInvalid.
	ErrBadLoginCode = kind("auth: login code invalid", ErrInvalid)
	// ErrEmailTaken: another user has this email. Wraps ErrConflict.
	ErrEmailTaken = kind("auth: email already in use", ErrConflict)
	// ErrSubjectTaken: the OIDC subject is linked to another user. Wraps
	// ErrConflict.
	ErrSubjectTaken = kind("auth: oidc subject already linked", ErrConflict)
	// ErrEmailOIDCLinked: a sign-in email was set on a user with an OIDC
	// identity; such a user signs in through the issuer (and passkeys,
	// pairing), never by email code. Wraps ErrConflict.
	ErrEmailOIDCLinked = kind("auth: a user with an OIDC identity cannot have a sign-in email", ErrConflict)
	// ErrPairedApprover: a session that was itself started by pairing
	// tried to approve a pairing. Wraps ErrForbidden.
	ErrPairedApprover = kind("auth: a paired session cannot approve a pairing", ErrForbidden)
	// ErrPairedRegistrar: a session that was itself started by pairing
	// tried to register a passkey, which would give the paired device a
	// sign-in of its own that is not "pairing" and so may approve. Wraps
	// ErrForbidden.
	ErrPairedRegistrar = kind("auth: a paired session cannot register a passkey", ErrForbidden)
	// ErrOIDCDisabled: no issuer is configured. Wraps ErrUnavailable.
	ErrOIDCDisabled = kind("auth: oidc not configured", ErrUnavailable)
	// ErrEmailDisabled: no mail relay is configured. Wraps ErrUnavailable.
	ErrEmailDisabled = kind("auth: email sign-in not configured", ErrUnavailable)
	// ErrPasskeysDisabled: no public https URL, so no relying party. Wraps
	// ErrUnavailable.
	ErrPasskeysDisabled = kind("auth: passkeys not configured", ErrUnavailable)
	// ErrBadEmailCode: every failure of an email code sign-in (unknown
	// address, wrong, expired, used or dead code). Wraps ErrUnauthenticated.
	ErrBadEmailCode = kind("auth: email code invalid", ErrUnauthenticated)
	// ErrPasskeyFailed: every failure of a passkey ceremony (unknown, used,
	// expired or crossed ceremony, a response that does not verify, an
	// unknown credential, a counter that went back). Wraps
	// ErrUnauthenticated.
	ErrPasskeyFailed = kind("auth: passkey ceremony failed", ErrUnauthenticated)
	// ErrPasskeyLimit: the user already has MaxPasskeys passkeys. Wraps
	// ErrConflict.
	ErrPasskeyLimit = kind("auth: too many passkeys", ErrConflict)
	// ErrBadPairingCode: the pairing user code is unknown, expired or no
	// longer pending. Wraps ErrNotFound.
	ErrBadPairingCode = kind("auth: pairing code invalid", ErrNotFound)
	// ErrBadDeviceCode: the pairing device code is not one this server
	// issues (malformed). Wraps ErrInvalid.
	ErrBadDeviceCode = kind("auth: device code malformed", ErrInvalid)
)

type kindError struct {
	msg    string
	parent error
}

func kind(msg string, parent error) error { return &kindError{msg, parent} }

func (e *kindError) Error() string { return e.msg }
func (e *kindError) Unwrap() error { return e.parent }

// RateLimitedError is returned when a limiter refuses; errors.Is(err,
// ErrRateLimited) matches it.
type RateLimitedError struct {
	// RetryAfter is how long until the next attempt would be allowed.
	RetryAfter time.Duration
}

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("auth: rate limited; retry after %s", e.RetryAfter)
}

// Is makes errors.Is(err, ErrRateLimited) true.
func (e *RateLimitedError) Is(target error) bool { return target == ErrRateLimited }
