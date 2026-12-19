package playback

import (
	"errors"
	"fmt"
)

// Sentinel errors. The API layer maps them to problem responses; callers
// test with errors.Is.
var (
	// ErrNotFound: the item, media file, play session, rendition or
	// resource does not exist or the caller may not see it. Every failure
	// to resolve a signed URL is ErrNotFound, whatever the cause.
	ErrNotFound = errors.New("playback: not found")
	// ErrSessionEnded: the caller's own play session exists but has ended
	// (API code play_session_ended). It matches ErrNotFound too, so a
	// handler that does not care maps it to the plain 404.
	ErrSessionEnded = fmt.Errorf("%w: play session has ended", ErrNotFound)
	// ErrUnsupported: the media cannot be played without transcoding (API
	// code playback_unsupported, HTTP 422). The concrete error is an
	// *UnsupportedError carrying the reason.
	ErrUnsupported = errors.New("playback: unsupported")
	// ErrInvalid: the input is malformed. The concrete error is an
	// *InvalidError whose Msg is safe to show to the client.
	ErrInvalid = errors.New("playback: invalid input")
	// ErrWorkerUnavailable: the media worker could not be reached or could
	// not do the work right now (busy, timeout, internal error). Retryable;
	// HTTP 503.
	ErrWorkerUnavailable = errors.New("playback: media worker unavailable")
	// ErrWorkerBusy is the ErrWorkerUnavailable of a worker that answered
	// but is at a limit (jobs, slots, scratch space): it is up, so it does
	// not count toward a download's worker-outage clock, and the download
	// route keeps holding a request on it. errors.Is(ErrWorkerBusy,
	// ErrWorkerUnavailable) holds, so everything else treats it alike.
	ErrWorkerBusy = fmt.Errorf("%w (busy)", ErrWorkerUnavailable)
	// ErrMediaUnavailable: a download grant's media file is not on disk
	// now (a scan marked it missing, or it cannot be opened: a media root
	// unmounted, say) but has not been removed, so the grant stays live.
	// Retryable; HTTP 503 media_unavailable.
	ErrMediaUnavailable = errors.New("playback: media file unavailable")
	// ErrPreparing: work the request needs (a keyframe index, embedded
	// subtitles) is running in the background and did not finish within
	// the wait; ask again shortly. HTTP 503 with Retry-After.
	ErrPreparing = errors.New("playback: preparing")
	// ErrInvalidCursor: a list cursor this list did not issue.
	ErrInvalidCursor = errors.New("playback: invalid cursor")
)

// Reasons carried by UnsupportedError.
const (
	ReasonNotProbed         = "not_probed"
	ReasonNoVideo           = "no_video"
	ReasonVideoCodec        = "video_codec"
	ReasonResolution        = "resolution"
	ReasonVideoBitRate      = "video_bit_rate"
	ReasonHDR               = "hdr"
	ReasonInterlaced        = "interlaced"
	ReasonBitDepth          = "bit_depth"
	ReasonDirectNotPossible = "direct_not_possible"
	ReasonNoKeyframes       = "no_keyframes"
	ReasonMedia             = "media" // the worker refused the file
)

// UnsupportedError says why media cannot be played. It matches
// ErrUnsupported under errors.Is.
type UnsupportedError struct {
	// Reason is one of the Reason* constants.
	Reason string
	// Detail is a short client-safe explanation.
	Detail string
}

func (e *UnsupportedError) Error() string {
	return "playback: unsupported: " + e.Reason + ": " + e.Detail
}

// Is makes errors.Is(err, ErrUnsupported) true.
func (e *UnsupportedError) Is(target error) bool { return target == ErrUnsupported }

func unsupported(reason, format string, args ...any) error {
	return &UnsupportedError{Reason: reason, Detail: fmt.Sprintf(format, args...)}
}

// InvalidError carries a client-safe explanation of rejected input. It
// matches ErrInvalid under errors.Is.
type InvalidError struct {
	Msg string
}

func (e *InvalidError) Error() string { return "playback: invalid input: " + e.Msg }

// Is makes errors.Is(err, ErrInvalid) true.
func (e *InvalidError) Is(target error) bool { return target == ErrInvalid }

func invalid(msg string) error { return &InvalidError{Msg: msg} }

// Download errors.
var (
	// ErrDownloadsDisabled: downloads are turned off on the server (API
	// code downloads_disabled, HTTP 404).
	ErrDownloadsDisabled = errors.New("playback: downloads are turned off")
	// ErrDownloadsNotPermitted: the caller has view-only access (API code
	// downloads_not_permitted, HTTP 403).
	ErrDownloadsNotPermitted = errors.New("playback: the user may not download")
	// ErrDownloadLimit: the device holds the most live grants allowed
	// (API code download_limit, HTTP 409).
	ErrDownloadLimit = errors.New("playback: the device holds the most download grants allowed")
	// ErrDownloadEnded: the grant has ended and cannot be renewed (API
	// code download_ended, HTTP 409).
	ErrDownloadEnded = errors.New("playback: the download grant has ended")
)
