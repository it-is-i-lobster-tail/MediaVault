package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
)

// Problem codes every API on the host shares. Each spec lists them on its
// Problem schema; a product adds its own in its error mapper.
const (
	CodeInvalidRequest     = "invalid_request"
	CodeInvalidCursor      = "invalid_cursor"
	CodeRedirectNotAllowed = "redirect_not_allowed"
	CodeInvalidLoginCode   = "invalid_login_code"
	CodeUnauthenticated    = "unauthenticated"
	CodeTokenExpired       = "token_expired"
	CodeSessionRevoked     = "session_revoked"
	CodeForbidden          = "forbidden"
	CodeInvalidSetupCode   = "invalid_setup_code"
	CodeNotFound           = "not_found"
	CodeOIDCDisabled       = "oidc_disabled"
	CodeConflict           = "conflict"
	CodeOwnerHasLibraries  = "owner_has_libraries"
	CodeLastAdmin          = "last_admin"
	CodeAdminExists        = "admin_exists"
	CodeEmailTaken         = "email_taken"
	CodeSubjectTaken       = "subject_taken"
	CodeBodyTooLarge       = "body_too_large"
	CodeRateLimited        = "rate_limited"
	CodeInternal           = "internal_error"
	CodeIssuerUnavailable  = "issuer_unavailable"
	CodeUnavailable        = "unavailable"
	CodeEmailDisabled      = "email_disabled"
	CodePasskeysDisabled   = "passkeys_disabled"
	CodeInvalidEmailCode   = "invalid_email_code"
	CodePasskeyFailed      = "passkey_failed"
	CodePasskeyLimit       = "passkey_limit"
	CodeInvalidPairingCode = "invalid_pairing_code"
	CodeEmailOIDCLinked    = "email_oidc_linked"
	CodePairedApprover     = "paired_session_cannot_approve"
	CodePairedRegistrar    = "paired_session_cannot_register"
)

// Error is an error whose problem response is already decided. Handlers
// create them for their own validation; everything else is mapped from
// domain errors by the host's mapper.
type Error struct {
	Status     int
	Code       string
	Detail     string
	RetryAfter time.Duration
	// LogError, when set, is logged at error level with the request id:
	// the answer is an expected one, but someone has to look.
	LogError string
}

func (e *Error) Error() string { return "api: " + e.Code + ": " + e.Detail }

// BadRequest is a 400 invalid_request with a detail for people.
func BadRequest(detail string) error {
	return &Error{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Detail: detail}
}

// ErrNotFound is the plain 404.
var ErrNotFound = &Error{Status: http.StatusNotFound, Code: CodeNotFound}

// Mapper maps a product's own errors to problems. It returns nil for an
// error it does not know, which the host then maps itself.
type Mapper func(err error) *Error

// problemFor maps errors the host knows (its own, auth's, the request's).
// The bool reports whether the error is unexpected (logged at error level
// with its detail, which is never sent).
func problemFor(err error) (*Error, bool) {
	var ae *Error
	if errors.As(err, &ae) {
		return ae, false
	}
	var rl *auth.RateLimitedError
	if errors.As(err, &rl) {
		return &Error{Status: http.StatusTooManyRequests, Code: CodeRateLimited, RetryAfter: rl.RetryAfter}, false
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return &Error{Status: http.StatusRequestEntityTooLarge, Code: CodeBodyTooLarge, Detail: "request body is over 1 MiB"}, false
	}
	pick := func(status int, code string) (*Error, bool) {
		return &Error{Status: status, Code: code}, false
	}
	switch {
	// Specific auth errors before the kinds they wrap.
	case errors.Is(err, auth.ErrTokenReused):
		return pick(http.StatusUnauthorized, CodeSessionRevoked)
	case errors.Is(err, auth.ErrTokenExpired):
		return pick(http.StatusUnauthorized, CodeTokenExpired)
	case errors.Is(err, auth.ErrBadEmailCode):
		return pick(http.StatusUnauthorized, CodeInvalidEmailCode)
	case errors.Is(err, auth.ErrPasskeyFailed):
		return pick(http.StatusUnauthorized, CodePasskeyFailed)
	case errors.Is(err, auth.ErrBadPairingCode):
		return pick(http.StatusNotFound, CodeInvalidPairingCode)
	case errors.Is(err, auth.ErrPasskeyLimit):
		return &Error{Status: http.StatusConflict, Code: CodePasskeyLimit, Detail: "the account already has the most passkeys allowed"}, false
	case errors.Is(err, auth.ErrBadDeviceCode):
		return &Error{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Detail: "device_code was not issued by this server"}, false
	case errors.Is(err, auth.ErrEmailDisabled):
		return &Error{Status: http.StatusNotFound, Code: CodeEmailDisabled, Detail: "email sign-in is not configured on this server"}, false
	case errors.Is(err, auth.ErrPasskeysDisabled):
		return &Error{Status: http.StatusNotFound, Code: CodePasskeysDisabled, Detail: "passkeys need the server's public https URL (MEDIAVAULT_PUBLIC_URL)"}, false
	case errors.Is(err, auth.ErrEmailOIDCLinked):
		return &Error{Status: http.StatusConflict, Code: CodeEmailOIDCLinked, Detail: "the user has an OIDC identity and signs in through the issuer; a sign-in email is only for accounts without one"}, false
	case errors.Is(err, auth.ErrPairedRegistrar):
		return &Error{Status: http.StatusForbidden, Code: CodePairedRegistrar, Detail: "this session was signed in by pairing; register a passkey from a device signed in another way"}, false
	case errors.Is(err, auth.ErrPairedApprover):
		return &Error{Status: http.StatusForbidden, Code: CodePairedApprover, Detail: "this session was signed in by pairing; approve from a device signed in another way"}, false
	case errors.Is(err, auth.ErrUnauthenticated):
		return pick(http.StatusUnauthorized, CodeUnauthenticated)
	case errors.Is(err, auth.ErrBadSetupCode):
		return pick(http.StatusForbidden, CodeInvalidSetupCode)
	case errors.Is(err, auth.ErrForbidden):
		return pick(http.StatusForbidden, CodeForbidden)
	case errors.Is(err, auth.ErrNotFound):
		return pick(http.StatusNotFound, CodeNotFound)
	case errors.Is(err, auth.ErrLastAdmin):
		return pick(http.StatusConflict, CodeLastAdmin)
	case errors.Is(err, auth.ErrAdminExists):
		return pick(http.StatusConflict, CodeAdminExists)
	case errors.Is(err, auth.ErrEmailTaken):
		return pick(http.StatusConflict, CodeEmailTaken)
	case errors.Is(err, auth.ErrSubjectTaken):
		return pick(http.StatusConflict, CodeSubjectTaken)
	case errors.Is(err, auth.ErrOwnsLibraries):
		return &Error{Status: http.StatusConflict, Code: CodeOwnerHasLibraries, Detail: "the user owns libraries; transfer them first"}, false
	case errors.Is(err, auth.ErrConflict):
		return pick(http.StatusConflict, CodeConflict)
	case errors.Is(err, auth.ErrRedirectNotAllowed):
		return pick(http.StatusBadRequest, CodeRedirectNotAllowed)
	case errors.Is(err, auth.ErrBadLoginCode):
		return pick(http.StatusBadRequest, CodeInvalidLoginCode)
	case errors.Is(err, auth.ErrInvalid):
		// auth.ErrInvalid messages name the field, never a secret.
		d := strings.TrimPrefix(err.Error(), auth.ErrInvalid.Error())
		return &Error{Status: http.StatusBadRequest, Code: CodeInvalidRequest, Detail: strings.TrimPrefix(d, ": ")}, false
	case errors.Is(err, auth.ErrOIDCDisabled):
		return pick(http.StatusNotFound, CodeOIDCDisabled)
	case errors.Is(err, auth.ErrUnavailable):
		return pick(http.StatusServiceUnavailable, CodeIssuerUnavailable)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return pick(http.StatusServiceUnavailable, CodeUnavailable)
	}
	return &Error{Status: http.StatusInternalServerError, Code: CodeInternal}, true
}

// map tries the product mapper first: its errors can wrap auth's or a
// context error and need their own answer.
func (h *Host) problem(err error) (*Error, bool) {
	var ae *Error
	if errors.As(err, &ae) {
		return ae, false
	}
	if h.mapErr != nil {
		if e := h.mapErr(err); e != nil {
			return e, false
		}
	}
	return problemFor(err)
}

// WriteError maps err and writes the problem. Unexpected errors are logged
// with the request id, which is also in the body. It is the strict
// handlers' ResponseErrorHandlerFunc.
func (h *Host) WriteError(w http.ResponseWriter, r *http.Request, err error) {
	ae, unexpected := h.problem(err)
	ri := infoFrom(r.Context())
	switch {
	case unexpected:
		h.log.ErrorContext(r.Context(), "api: request failed", "request_id", ri.id, "route", ri.pattern, "error", err)
	case ae.LogError != "":
		// The route is the pattern, never the path, so no token in a
		// signed path reaches the log.
		h.log.ErrorContext(r.Context(), ae.LogError, "request_id", ri.id, "route", ri.pattern, "code", ae.Code, "error", err)
	case ae.Status >= 500:
		h.log.WarnContext(r.Context(), "api: request failed", "request_id", ri.id, "route", ri.pattern, "code", ae.Code, "error", err)
	}
	if ri.wroteHeader() {
		return // too late for a problem; the log line is all we can do
	}
	WriteProblem(w, ri.id, ae)
}

// problemBody is every spec's Problem schema (RFC 9457 plus code and
// request_id).
type problemBody struct {
	Type      string  `json:"type"`
	Title     string  `json:"title"`
	Status    int32   `json:"status"`
	Code      string  `json:"code"`
	Detail    *string `json:"detail,omitempty"`
	RequestID *string `json:"request_id,omitempty"`
}

// WriteProblem writes ae as application/problem+json.
func WriteProblem(w http.ResponseWriter, requestID string, ae *Error) {
	p := problemBody{Type: "about:blank", Title: http.StatusText(ae.Status), Status: int32(ae.Status), Code: ae.Code}
	if ae.Detail != "" {
		d := ae.Detail
		p.Detail = &d
	}
	if requestID != "" {
		p.RequestID = &requestID
	}
	hd := w.Header()
	hd.Set("Content-Type", "application/problem+json")
	hd.Set("Cache-Control", "no-store")
	hd.Del("Content-Length")
	hd.Del("ETag")
	if ae.RetryAfter > 0 {
		secs := int((ae.RetryAfter + time.Second - 1) / time.Second)
		hd.Set("Retry-After", strconv.Itoa(secs))
	}
	w.WriteHeader(ae.Status)
	_ = json.NewEncoder(w).Encode(p)
}

// ParamError answers parameter binding failures of a generated wrapper
// (its ErrorHandlerFunc). It names the parameter but does not echo the
// value. Every generated parameter error type carries ParamName; it is read
// by reflection so one handler serves every generated package.
func (h *Host) ParamError(w http.ResponseWriter, r *http.Request, err error) {
	detail := "invalid parameter"
	if name := paramName(err); name != "" {
		detail = "invalid or missing parameter " + strconv.Quote(name)
	}
	h.WriteError(w, r, BadRequest(detail))
}

func paramName(err error) string {
	for e := err; e != nil; e = errors.Unwrap(e) {
		v := reflect.ValueOf(e)
		if v.Kind() == reflect.Pointer && !v.IsNil() {
			v = v.Elem()
		}
		if v.Kind() != reflect.Struct || !strings.HasSuffix(v.Type().Name(), "Error") {
			continue
		}
		if f := v.FieldByName("ParamName"); f.IsValid() && f.Kind() == reflect.String {
			return f.String()
		}
	}
	return ""
}

// BodyError answers request bodies a strict handler could not decode (its
// RequestErrorHandlerFunc).
func (h *Host) BodyError(w http.ResponseWriter, r *http.Request, err error) {
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe):
		h.WriteError(w, r, mbe)
	case infoFrom(r.Context()).bodyTooBig.Load():
		h.WriteError(w, r, &http.MaxBytesError{Limit: MaxBody})
	default:
		h.WriteError(w, r, BadRequest("request body is not valid JSON for this operation"))
	}
}
