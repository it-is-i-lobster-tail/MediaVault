package api

import (
	"context"
	"errors"
	"github.com/it-is-i-lobster-tail/mediavault/core/httpapi"
	"net/http"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// The signed download route: /api/v1/dl/{download_id}/{token}/{resource}.
// It serves a download grant's media as the play route serves a play
// session's (there is no file resource), with one difference: a request
// whose answer is not ready yet is held open rather than answered 503.
//
// Apple's downloader (AVAssetDownloadURLSession) does not honour
// Retry-After: it asks again about 5 s after a 503 and fails the whole
// download on a second one. It also gives up on a request that has sent
// nothing for about 10 s, and then asks again, indefinitely. So while a
// grant is preparing (its keyframe index being built), or a resource
// waits on background work (a subtitle conversion) or a worker that is
// busy, the request waits, re-checking the grant every poll; the work
// itself runs in the background under the service's lifetime and carries
// on across the downloader's re-asks. Only a media worker that has been
// unreachable for longer than WorkerDown is answered 503
// worker_unavailable at once (holding the downloader forever would hide
// the outage, and the app can resume the task once the worker is back);
// before that a request on an unreachable worker holds for up to
// WorkerHold, then answers 503. A worker that answers busy is up (every
// download job is in use by grants being fetched; idle grants' jobs make
// room by themselves, see the worker's admission), so a request on it is
// held like one on a preparing grant. A grant still preparing, or a busy
// worker, after PrepareHold (far longer than any client waits) is
// answered 503, so no request is held without bound.

// downloadPattern is the ServeMux pattern of the signed download route;
// GET also matches HEAD.
const downloadPattern = "GET " + BaseURL + "/dl/{download_id}/{token}/{resource...}"

// DownloadHoldOptions tunes how the download route holds requests; zero
// values are the defaults. Tests shorten them.
type DownloadHoldOptions struct {
	// Poll is how often a held request re-checks (default 1 s).
	Poll time.Duration
	// WorkerHold bounds how long a request waits on an unreachable worker,
	// or on a media file that is unavailable (default 30 s).
	WorkerHold time.Duration
	// WorkerDown is how long download work must have found the worker
	// unreachable, with no success since, before requests stop waiting
	// for it (default 2 min).
	WorkerDown time.Duration
	// PrepareHold bounds the wait for a preparing grant, background work
	// or a busy worker (default 10 min).
	PrepareHold time.Duration
}

func (o DownloadHoldOptions) withDefaults() DownloadHoldOptions {
	if o.Poll <= 0 {
		o.Poll = time.Second
	}
	if o.WorkerHold <= 0 {
		o.WorkerHold = 30 * time.Second
	}
	if o.WorkerDown <= 0 {
		o.WorkerDown = 2 * time.Minute
	}
	if o.PrepareHold <= 0 {
		o.PrepareHold = 10 * time.Minute
	}
	return o
}

// serveDownload is the handler of downloadPattern.
func (s *Server) serveDownload(w http.ResponseWriter, r *http.Request) {
	id, token := r.PathValue("download_id"), r.PathValue("token")
	sess, err := s.resolveDownloadHeld(r.Context(), id, token)
	if errors.Is(err, playback.ErrMediaUnavailable) {
		s.writeError(w, r, err)
		return
	}
	if err != nil {
		if errors.Is(err, context.Canceled) && r.Context().Err() != nil {
			return
		}
		if !errors.Is(err, playback.ErrNotFound) {
			s.log.ErrorContext(r.Context(), "api: resolve signed download url", "request_id", httpapi.RequestID(r.Context()), "error", err)
		}
		signedNotFound(w)
		return
	}
	httpapi.SetUserID(r.Context(), sess.UserID)
	s.serveMedia(w, r, sess, strings.Split(r.PathValue("resource"), "/"), s.downloadHold(id, token))
}

// resolveDownloadHeld resolves a grant, holding while its media file is
// unavailable (marked missing by a scan, or unreadable: a media root
// remounting) for up to WorkerHold, then answering ErrMediaUnavailable: a
// file that is merely missing is not a grant that ended (404), so the
// client is told to come back (503) and the grant says why
// (source_missing).
func (s *Server) resolveDownloadHeld(ctx context.Context, id, token string) (playback.Session, error) {
	o := s.d.DownloadHold.withDefaults()
	start := time.Now()
	for {
		sess, err := s.d.Playback.ResolveDownload(ctx, id, token)
		if !errors.Is(err, playback.ErrMediaUnavailable) || time.Since(start) >= o.WorkerHold {
			return sess, err
		}
		t := time.NewTimer(o.Poll)
		select {
		case <-ctx.Done():
			t.Stop()
			return sess, ctx.Err()
		case <-t.C:
		}
	}
}

// downloadHold is the download route's mediaCall: it retries call while
// the answer is ErrPreparing or ErrWorkerUnavailable, within the bounds
// above, resolving the grant again before each retry (a grant revoked or
// deleted meanwhile is the uniform 404).
func (s *Server) downloadHold(id, token string) mediaCall {
	o := s.d.DownloadHold.withDefaults()
	return func(r *http.Request, sess playback.Session, call func(playback.Session) error) error {
		ctx := r.Context()
		start := time.Now()
		for {
			err := call(sess)
			// A busy worker (at its download job cap: every job in use by
			// grants being fetched) is up and will make room as those
			// fetches pause: wait for it as for preparation, not as for
			// an outage.
			preparing := errors.Is(err, playback.ErrPreparing) || errors.Is(err, playback.ErrWorkerBusy)
			if !preparing && !errors.Is(err, playback.ErrWorkerUnavailable) {
				return err
			}
			waited := time.Since(start)
			switch {
			case s.d.Playback.DownloadWorkerDownFor() >= o.WorkerDown:
				if errors.Is(err, playback.ErrPreparing) {
					return playback.ErrWorkerUnavailable
				}
				return err
			case !preparing && waited >= o.WorkerHold, preparing && waited >= o.PrepareHold:
				return err
			}
			t := time.NewTimer(o.Poll)
			select {
			case <-ctx.Done():
				t.Stop()
				return ctx.Err()
			case <-t.C:
			}
			if sess, err = s.resolveDownloadHeld(ctx, id, token); err != nil {
				return err
			}
		}
	}
}
