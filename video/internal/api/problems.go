package api

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// The video API's own problem codes; the shared ones are httpapi's. The
// list is documented on Problem.code in the spec.
const (
	codePlaybackUnsupport = "playback_unsupported"
	codeWorkerUnavailable = "worker_unavailable"
	codeMediaUnavailable  = "media_unavailable"
	codePreparing         = "preparing"
	codePlaySessionEnded  = "play_session_ended"
	codeDownloadsDisabled = "downloads_disabled"
	codeDownloadsBarred   = "downloads_not_permitted"
	codeDownloadLimit     = "download_limit"
	codeDownloadEnded     = "download_ended"
	codeDownloadUnsupport = "download_unsupported"
	codeDownloadLevel     = "download_level_unavailable"
)

// apiError is an error whose problem response is already decided.
type apiError = httpapi.Error

func badRequest(detail string) error { return httpapi.BadRequest(detail) }

var (
	errNotFound = httpapi.ErrNotFound
	errBadCurs  = httpapi.ErrBadCursor
)

// mapError maps the video service's errors to problems; the host maps the
// rest (auth's, the request's) itself.
func mapError(err error) *apiError {
	ae := mapVideoError(err)
	if ae != nil && worker.IsProtocolError(err) {
		// The answer is the retryable 503 of an unavailable worker, but a
		// worker that breaks the protocol is broken or not the worker:
		// someone has to look.
		c := *ae
		c.LogError = "api: media worker broke the protocol"
		return &c
	}
	return ae
}

func mapVideoError(err error) *apiError {
	var unsup *playback.UnsupportedError
	if errors.As(err, &unsup) {
		return &apiError{Status: http.StatusUnprocessableEntity, Code: codePlaybackUnsupport, Detail: unsup.Detail}
	}
	var dlu *playback.DownloadUnavailableError
	if errors.As(err, &dlu) {
		code := codeDownloadLevel
		if dlu.Reason == playback.UnavailableVideoUnsupported {
			code = codeDownloadUnsupport
		}
		return &apiError{Status: http.StatusUnprocessableEntity, Code: code, Detail: dlu.Detail}
	}
	var pinv *playback.InvalidError
	if errors.As(err, &pinv) {
		return &apiError{Status: http.StatusBadRequest, Code: httpapi.CodeInvalidRequest, Detail: pinv.Msg}
	}
	switch {
	// ErrSessionEnded matches ErrNotFound too; the precise code first.
	case errors.Is(err, playback.ErrSessionEnded):
		return &apiError{Status: http.StatusNotFound, Code: codePlaySessionEnded, Detail: "the play session has ended"}
	case errors.Is(err, playback.ErrNotFound):
		return &apiError{Status: http.StatusNotFound, Code: httpapi.CodeNotFound}
	case errors.Is(err, playback.ErrInvalidCursor):
		return errBadCurs
	case errors.Is(err, playback.ErrPreparing):
		return &apiError{Status: http.StatusServiceUnavailable, Code: codePreparing, Detail: "the server is preparing the media; retry", RetryAfter: 5 * time.Second}
	case errors.Is(err, library.ErrSearchPreparing):
		return &apiError{Status: http.StatusServiceUnavailable, Code: codePreparing, Detail: "the server is building its search index; retry", RetryAfter: 2 * time.Second}
	case errors.Is(err, playback.ErrMediaUnavailable):
		return &apiError{Status: http.StatusServiceUnavailable, Code: codeMediaUnavailable, Detail: "the media file is not available on the server now", RetryAfter: 30 * time.Second}
	case errors.Is(err, playback.ErrWorkerUnavailable):
		return &apiError{Status: http.StatusServiceUnavailable, Code: codeWorkerUnavailable, RetryAfter: 5 * time.Second}
	case errors.Is(err, playback.ErrDownloadsDisabled):
		return &apiError{Status: http.StatusNotFound, Code: codeDownloadsDisabled, Detail: "downloads are turned off on this server"}
	case errors.Is(err, playback.ErrDownloadsNotPermitted):
		return &apiError{Status: http.StatusForbidden, Code: codeDownloadsBarred, Detail: "the user may not download"}
	case errors.Is(err, playback.ErrDownloadLimit):
		return &apiError{Status: http.StatusConflict, Code: codeDownloadLimit, Detail: "the device already holds the most live download grants allowed; delete finished ones first"}
	case errors.Is(err, playback.ErrDownloadEnded):
		return &apiError{Status: http.StatusConflict, Code: codeDownloadEnded, Detail: "the download grant has ended; create a new one"}
	}
	var inv *library.InvalidError
	if errors.As(err, &inv) {
		if strings.Contains(inv.Msg, "cursor") {
			return errBadCurs
		}
		return &apiError{Status: http.StatusBadRequest, Code: httpapi.CodeInvalidRequest, Detail: inv.Msg}
	}
	switch {
	case errors.Is(err, library.ErrNotFound):
		return &apiError{Status: http.StatusNotFound, Code: httpapi.CodeNotFound}
	case errors.Is(err, library.ErrConflict):
		// Library conflict messages are written for people ("a scan of this
		// library is already queued or running").
		return &apiError{Status: http.StatusConflict, Code: httpapi.CodeConflict, Detail: strings.TrimPrefix(err.Error(), library.ErrConflict.Error()+": ")}
	case errors.Is(err, scan.ErrConflict):
		return &apiError{Status: http.StatusConflict, Code: httpapi.CodeConflict, Detail: strings.TrimPrefix(err.Error(), scan.ErrConflict.Error()+": ")}
	}
	return nil
}
