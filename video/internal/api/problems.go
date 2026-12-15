package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Problem codes. The list is documented on Problem.code in the spec.
const (
	codeInvalidRequest     = "invalid_request"
	codeInvalidCursor      = "invalid_cursor"
	codeRedirectNotAllowed = "redirect_not_allowed"
	codeInvalidLoginCode   = "invalid_login_code"
	codeUnauthenticated    = "unauthenticated"
	codeTokenExpired       = "token_expired"
	codeSessionRevoked     = "session_revoked"
	codeForbidden          = "forbidden"
	codeInvalidSetupCode   = "invalid_setup_code"
	codeNotFound           = "not_found"
	codeOIDCDisabled       = "oidc_disabled"
	codeConflict           = "conflict"
	codeLastAdmin          = "last_admin"
	codeAdminExists        = "admin_exists"
	codeEmailTaken         = "email_taken"
	codeSubjectTaken       = "subject_taken"
	codeBodyTooLarge       = "body_too_large"
	codeRateLimited        = "rate_limited"
	codeInternal           = "internal_error"
	codeIssuerUnavailable  = "issuer_unavailable"
	codeUnavailable        = "unavailable"
	codePlaybackUnsupport  = "playback_unsupported"
	codeWorkerUnavailable  = "worker_unavailable"
	codeMediaUnavailable   = "media_unavailable"
	codePreparing          = "preparing"
	codePlaySessionEnded   = "play_session_ended"
	codeEmailDisabled      = "email_disabled"
	codePasskeysDisabled   = "passkeys_disabled"
	codeInvalidEmailCode   = "invalid_email_code"
	codePasskeyFailed      = "passkey_failed"
	codePasskeyLimit       = "passkey_limit"
	codeInvalidPairingCode = "invalid_pairing_code"
	codeEmailOIDCLinked    = "email_oidc_linked"
	codePairedApprover     = "paired_session_cannot_approve"
	codePairedRegistrar    = "paired_session_cannot_register"
	codeDownloadsDisabled  = "downloads_disabled"
	codeDownloadsBarred    = "downloads_not_permitted"
	codeDownloadLimit      = "download_limit"
	codeDownloadEnded      = "download_ended"
	codeDownloadUnsupport  = "download_unsupported"
	codeDownloadLevel      = "download_level_unavailable"
)

// apiError is an error whose problem response is already decided. Handlers
// create them for their own validation; everything else is mapped from
// domain errors by problemFor.
type apiError struct {
	status     int
	code       string
	detail     string
	retryAfter time.Duration
}

func (e *apiError) Error() string { return "api: " + e.code + ": " + e.detail }

func badRequest(detail string) error {
	return &apiError{status: http.StatusBadRequest, code: codeInvalidRequest, detail: detail}
}

var (
	errNotFound = &apiError{status: http.StatusNotFound, code: codeNotFound}
	errBadCurs  = &apiError{status: http.StatusBadRequest, code: codeInvalidCursor, detail: "cursor was not issued by this list"}
)

// problemFor is the one place that maps errors to problem responses. The
// bool reports whether the error is unexpected (logged at error level with
// its detail, which is never sent).
func problemFor(err error) (*apiError, bool) {
	var ae *apiError
	if errors.As(err, &ae) {
		return ae, false
	}
	var rl *auth.RateLimitedError
	if errors.As(err, &rl) {
		return &apiError{status: http.StatusTooManyRequests, code: codeRateLimited, retryAfter: rl.RetryAfter}, false
	}
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		return &apiError{status: http.StatusRequestEntityTooLarge, code: codeBodyTooLarge, detail: "request body is over 1 MiB"}, false
	}
	var unsup *playback.UnsupportedError
	if errors.As(err, &unsup) {
		return &apiError{status: http.StatusUnprocessableEntity, code: codePlaybackUnsupport, detail: unsup.Detail}, false
	}
	var dlu *playback.DownloadUnavailableError
	if errors.As(err, &dlu) {
		code := codeDownloadLevel
		if dlu.Reason == playback.UnavailableVideoUnsupported {
			code = codeDownloadUnsupport
		}
		return &apiError{status: http.StatusUnprocessableEntity, code: code, detail: dlu.Detail}, false
	}
	var pinv *playback.InvalidError
	if errors.As(err, &pinv) {
		return &apiError{status: http.StatusBadRequest, code: codeInvalidRequest, detail: pinv.Msg}, false
	}
	switch {
	// ErrSessionEnded matches ErrNotFound too; the precise code first.
	case errors.Is(err, playback.ErrSessionEnded):
		return &apiError{status: http.StatusNotFound, code: codePlaySessionEnded, detail: "the play session has ended"}, false
	case errors.Is(err, playback.ErrNotFound):
		return &apiError{status: http.StatusNotFound, code: codeNotFound}, false
	case errors.Is(err, playback.ErrInvalidCursor):
		return errBadCurs, false
	case errors.Is(err, playback.ErrPreparing):
		return &apiError{status: http.StatusServiceUnavailable, code: codePreparing, detail: "the server is preparing the media; retry", retryAfter: 5 * time.Second}, false
	case errors.Is(err, playback.ErrMediaUnavailable):
		return &apiError{status: http.StatusServiceUnavailable, code: codeMediaUnavailable, detail: "the media file is not available on the server now", retryAfter: 30 * time.Second}, false
	case errors.Is(err, playback.ErrWorkerUnavailable):
		return &apiError{status: http.StatusServiceUnavailable, code: codeWorkerUnavailable, retryAfter: 5 * time.Second}, false
	case errors.Is(err, playback.ErrDownloadsDisabled):
		return &apiError{status: http.StatusNotFound, code: codeDownloadsDisabled, detail: "downloads are turned off on this server"}, false
	case errors.Is(err, playback.ErrDownloadsNotPermitted):
		return &apiError{status: http.StatusForbidden, code: codeDownloadsBarred, detail: "the user may not download"}, false
	case errors.Is(err, playback.ErrDownloadLimit):
		return &apiError{status: http.StatusConflict, code: codeDownloadLimit, detail: "the device already holds the most live download grants allowed; delete finished ones first"}, false
	case errors.Is(err, playback.ErrDownloadEnded):
		return &apiError{status: http.StatusConflict, code: codeDownloadEnded, detail: "the download grant has ended; create a new one"}, false
	}
	var inv *library.InvalidError
	if errors.As(err, &inv) {
		if strings.Contains(inv.Msg, "cursor") {
			return errBadCurs, false
		}
		return &apiError{status: http.StatusBadRequest, code: codeInvalidRequest, detail: inv.Msg}, false
	}
	pick := func(status int, code string) (*apiError, bool) {
		return &apiError{status: status, code: code}, false
	}
	switch {
	// Specific auth errors before the kinds they wrap.
	case errors.Is(err, auth.ErrTokenReused):
		return pick(http.StatusUnauthorized, codeSessionRevoked)
	case errors.Is(err, auth.ErrTokenExpired):
		return pick(http.StatusUnauthorized, codeTokenExpired)
	case errors.Is(err, auth.ErrBadEmailCode):
		return pick(http.StatusUnauthorized, codeInvalidEmailCode)
	case errors.Is(err, auth.ErrPasskeyFailed):
		return pick(http.StatusUnauthorized, codePasskeyFailed)
	case errors.Is(err, auth.ErrBadPairingCode):
		return pick(http.StatusNotFound, codeInvalidPairingCode)
	case errors.Is(err, auth.ErrPasskeyLimit):
		return &apiError{status: http.StatusConflict, code: codePasskeyLimit, detail: "the account already has the most passkeys allowed"}, false
	case errors.Is(err, auth.ErrBadDeviceCode):
		return &apiError{status: http.StatusBadRequest, code: codeInvalidRequest, detail: "device_code was not issued by this server"}, false
	case errors.Is(err, auth.ErrEmailDisabled):
		return &apiError{status: http.StatusNotFound, code: codeEmailDisabled, detail: "email sign-in is not configured on this server"}, false
	case errors.Is(err, auth.ErrPasskeysDisabled):
		return &apiError{status: http.StatusNotFound, code: codePasskeysDisabled, detail: "passkeys need the server's public https URL (CUEMARKD_PUBLIC_URL)"}, false
	case errors.Is(err, auth.ErrEmailOIDCLinked):
		return &apiError{status: http.StatusConflict, code: codeEmailOIDCLinked, detail: "the user has an OIDC identity and signs in through the issuer; a sign-in email is only for accounts without one"}, false
	case errors.Is(err, auth.ErrPairedRegistrar):
		return &apiError{status: http.StatusForbidden, code: codePairedRegistrar, detail: "this session was signed in by pairing; register a passkey from a device signed in another way"}, false
	case errors.Is(err, auth.ErrPairedApprover):
		return &apiError{status: http.StatusForbidden, code: codePairedApprover, detail: "this session was signed in by pairing; approve from a device signed in another way"}, false
	case errors.Is(err, auth.ErrUnauthenticated):
		return pick(http.StatusUnauthorized, codeUnauthenticated)
	case errors.Is(err, auth.ErrBadSetupCode):
		return pick(http.StatusForbidden, codeInvalidSetupCode)
	case errors.Is(err, auth.ErrForbidden):
		return pick(http.StatusForbidden, codeForbidden)
	case errors.Is(err, auth.ErrNotFound), errors.Is(err, library.ErrNotFound):
		return pick(http.StatusNotFound, codeNotFound)
	case errors.Is(err, auth.ErrLastAdmin):
		return pick(http.StatusConflict, codeLastAdmin)
	case errors.Is(err, auth.ErrAdminExists):
		return pick(http.StatusConflict, codeAdminExists)
	case errors.Is(err, auth.ErrEmailTaken):
		return pick(http.StatusConflict, codeEmailTaken)
	case errors.Is(err, auth.ErrSubjectTaken):
		return pick(http.StatusConflict, codeSubjectTaken)
	case errors.Is(err, auth.ErrConflict):
		return pick(http.StatusConflict, codeConflict)
	case errors.Is(err, library.ErrConflict):
		// Library conflict messages are written for people ("a scan of this
		// library is already queued or running").
		return &apiError{status: http.StatusConflict, code: codeConflict, detail: strings.TrimPrefix(err.Error(), library.ErrConflict.Error()+": ")}, false
	case errors.Is(err, auth.ErrRedirectNotAllowed):
		return pick(http.StatusBadRequest, codeRedirectNotAllowed)
	case errors.Is(err, auth.ErrBadLoginCode):
		return pick(http.StatusBadRequest, codeInvalidLoginCode)
	case errors.Is(err, auth.ErrInvalid):
		// auth.ErrInvalid messages name the field, never a secret.
		d := strings.TrimPrefix(err.Error(), auth.ErrInvalid.Error())
		return &apiError{status: http.StatusBadRequest, code: codeInvalidRequest, detail: strings.TrimPrefix(d, ": ")}, false
	case errors.Is(err, auth.ErrOIDCDisabled):
		return pick(http.StatusNotFound, codeOIDCDisabled)
	case errors.Is(err, auth.ErrUnavailable):
		return pick(http.StatusServiceUnavailable, codeIssuerUnavailable)
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return pick(http.StatusServiceUnavailable, codeUnavailable)
	}
	return &apiError{status: http.StatusInternalServerError, code: codeInternal}, true
}

// writeError maps err and writes the problem. Unexpected errors are logged
// with the request id, which is also in the body.
func (s *Server) writeError(w http.ResponseWriter, r *http.Request, err error) {
	ae, unexpected := problemFor(err)
	ri := infoFrom(r.Context())
	switch {
	case unexpected:
		s.log.ErrorContext(r.Context(), "api: request failed", "request_id", ri.id, "route", ri.pattern, "err", err)
	case worker.IsProtocolError(err):
		// The answer is the retryable 503 of an unavailable worker, but a
		// worker that breaks the protocol is broken or not the worker:
		// someone has to look. The route is the pattern, never the path,
		// so no signed-URL token reaches the log.
		s.log.ErrorContext(r.Context(), "api: media worker broke the protocol", "request_id", ri.id, "route", ri.pattern, "code", ae.code, "err", err)
	case ae.status >= 500:
		s.log.WarnContext(r.Context(), "api: request failed", "request_id", ri.id, "route", ri.pattern, "code", ae.code, "err", err)
	}
	if ri.wroteHeader() {
		return // too late for a problem; the log line is all we can do
	}
	writeProblem(w, ri.id, ae)
}

func writeProblem(w http.ResponseWriter, requestID string, ae *apiError) {
	p := apigen.Problem{Type: "about:blank", Title: http.StatusText(ae.status), Status: int32(ae.status), Code: ae.code}
	if ae.detail != "" {
		d := ae.detail
		p.Detail = &d
	}
	if requestID != "" {
		p.RequestID = &requestID
	}
	h := w.Header()
	h.Set("Content-Type", "application/problem+json")
	h.Set("Cache-Control", "no-store")
	h.Del("Content-Length")
	h.Del("ETag")
	if ae.retryAfter > 0 {
		secs := int((ae.retryAfter + time.Second - 1) / time.Second)
		h.Set("Retry-After", strconv.Itoa(secs))
	}
	w.WriteHeader(ae.status)
	_ = json.NewEncoder(w).Encode(p)
}

// paramError answers parameter binding failures of the generated wrapper.
// It names the parameter but does not echo the value.
func (s *Server) paramError(w http.ResponseWriter, r *http.Request, err error) {
	name := ""
	var (
		e1 *apigen.InvalidParamFormatError
		e2 *apigen.RequiredParamError
		e3 *apigen.TooManyValuesForParamError
		e4 *apigen.UnmarshalingParamError
		e5 *apigen.RequiredHeaderError
	)
	switch {
	case errors.As(err, &e1):
		name = e1.ParamName
	case errors.As(err, &e2):
		name = e2.ParamName
	case errors.As(err, &e3):
		name = e3.ParamName
	case errors.As(err, &e4):
		name = e4.ParamName
	case errors.As(err, &e5):
		name = e5.ParamName
	}
	detail := "invalid parameter"
	if name != "" {
		detail = "invalid or missing parameter " + strconv.Quote(name)
	}
	s.writeError(w, r, badRequest(detail))
}

// bodyError answers request bodies the strict handler could not decode.
func (s *Server) bodyError(w http.ResponseWriter, r *http.Request, err error) {
	var mbe *http.MaxBytesError
	switch {
	case errors.As(err, &mbe):
		s.writeError(w, r, mbe)
	case infoFrom(r.Context()).bodyTooBig.Load():
		s.writeError(w, r, &http.MaxBytesError{Limit: maxBody})
	default:
		s.writeError(w, r, badRequest("request body is not valid JSON for this operation"))
	}
}
