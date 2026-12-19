package playback

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbackdb"
)

// Media resolution for the signed routes. A handler first calls
// ResolveSigned with the path's play session id and token, then one of the
// resource methods with the Session it returned. Every lookup failure is
// ErrNotFound so the routes answer the same 404 whatever went wrong.

// ResolveSigned verifies a signed URL's token and returns its play session:
// the token's HMAC and expiry are checked first (no database access for a
// forged token), then the session must exist, not have ended or idled out,
// its auth session must be alive, its user enabled and still allowed to see
// the item. Any failure is ErrNotFound. A successful call counts as
// activity for the idle timeout, but only up to MediaKeepAlive after the
// last authenticated request about the session: a player left running
// with nobody reporting progress stays resolvable until MediaKeepAlive
// plus IdleTimeout (2 h 30 min) after that request, then idles out.
func (s *Service) ResolveSigned(ctx context.Context, playSessionID, token string) (Session, error) {
	if !db.ValidID(playSessionID) {
		return Session{}, ErrNotFound
	}
	now := s.now()
	if _, err := s.signer.Verify(token, playSessionID, now); err != nil {
		return Session{}, ErrNotFound
	}
	nowMs := now.UnixMilli()
	resolved, err := s.q.ResolvePlaySession(ctx, playbackdb.ResolvePlaySessionParams{
		ID: playSessionID, IdleBefore: nowMs - IdleTimeout.Milliseconds(),
		CreatedBefore: nowMs - MaxSessionAge.Milliseconds(), Now: nowMs,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	if err != nil {
		return Session{}, fmt.Errorf("playback: resolve play session: %w", err)
	}
	row := resolved.PlaySession
	a, err := s.access.For(ctx, row.UserID, 0)
	if err != nil {
		return Session{}, err
	}
	if !a.Can(access.View, access.Ref{LibraryID: resolved.LibraryID, TitleID: resolved.TitleID}) {
		return Session{}, ErrNotFound
	}
	if seen := min(nowMs, row.LastApiAt+MediaKeepAlive.Milliseconds()); seen-row.LastSeenAt >= touchInterval.Milliseconds() {
		if err := s.touch(ctx, func(q *playbackdb.Queries) error {
			return q.TouchPlaySessionMedia(ctx, playbackdb.TouchPlaySessionMediaParams{Seen: seen, ID: row.ID})
		}); err != nil {
			s.log.WarnContext(ctx, "playback: touch play session", "play_session_id", row.ID, "error", err)
		}
	}
	sess, err := sessionFromRow(row)
	sess.scope = a
	return sess, err
}

// Live reports whether a play session resolved earlier can still be used
// by a signed URL (the test ResolveSigned makes, without counting as
// activity). A direct-play response re-checks it while it streams.
func (s *Service) Live(ctx context.Context, playSessionID string) (bool, error) {
	err := s.requireLive(ctx, playSessionID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// DirectFile is an open media file for direct play.
type DirectFile struct {
	*os.File
	ModTime     time.Time
	Size        int64
	ContentType string
}

// OpenDirect opens the session's media file through its media root's
// os.Root, for http.ServeContent. Only direct-mode sessions have a file
// resource. The caller closes the file.
func (s *Service) OpenDirect(ctx context.Context, sess Session) (*DirectFile, error) {
	if sess.Mode != ModeDirect {
		return nil, ErrNotFound
	}
	loc, err := s.location(ctx, sess)
	if err != nil {
		return nil, err
	}
	f, st, err := s.openMedia(loc.Root, loc.FolderPath, loc.RelPath)
	if err != nil {
		return nil, err
	}
	ct := "video/mp4"
	if sess.Plan.Container == "mov" {
		ct = "video/quicktime"
	}
	return &DirectFile{File: f, ModTime: st.ModTime(), Size: st.Size(), ContentType: ct}, nil
}

// MasterPlaylist returns the session's multivariant playlist. Serving it
// fixes the plan (Session.MasterServed): the playlist is rendered from the
// plan as stored at the moment it is marked served, so a plan change made
// just before (an audio rendition switched to a converting mode) is in it,
// and none can follow.
func (s *Service) MasterPlaylist(ctx context.Context, sess Session) ([]byte, error) {
	if sess.Mode != ModeHLS {
		return nil, ErrNotFound
	}
	if err := sess.preparing(); err != nil {
		return nil, err
	}
	var raw string
	err := s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		if sess.download {
			raw, err = q.MarkDownloadMasterServed(ctx, sess.ID)
			return err
		}
		raw, err = q.MarkMasterServed(ctx, sess.ID)
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("playback: mark multivariant playlist served: %w", err)
	}
	var plan Plan
	if err := json.Unmarshal([]byte(raw), &plan); err != nil {
		return nil, fmt.Errorf("playback: play session %s: stored plan: %w", sess.ID, err)
	}
	var peak int64
	if !plan.Transcoded() {
		peak = s.measuredPeak(ctx, sess, plan)
	}
	return masterPlaylist(plan, peak), nil
}

// measuredPeak is the copied video's peak segment rate from the stored
// keyframe index, or 0 (the playlist then estimates it). It never waits
// for the worker: an index of the file as it is now but stored without
// byte counts is rebuilt in the background for later sessions.
func (s *Service) measuredPeak(ctx context.Context, sess Session, p Plan) int64 {
	loc, err := s.location(ctx, sess)
	if err != nil {
		return 0
	}
	size, mtime, err := s.statMedia(loc)
	if err != nil {
		return 0
	}
	loc.Size, loc.Mtime = size, mtime
	idx, ok, err := s.lib.Keyframes(ctx, loc.ID, p.Video.Stream)
	if err != nil || !ok || idx.Size != size || idx.Mtime != mtime {
		return 0
	}
	if idx.GOPBytes == nil {
		key := fmt.Sprintf("%s/%d/%d/%d", loc.ID, p.Video.Stream, size, mtime)
		s.keyframeFlights.start(s, key, func(bg context.Context) (library.KeyframeIndex, error) {
			return s.buildKeyframes(bg, loc, p.Video.Stream)
		})
		return 0
	}
	dur := idx.DurationMs
	if dur <= 0 {
		dur = p.DurationMs
	}
	seg, err := PlanSegments(idx.TimesMS, dur)
	if err != nil {
		return 0
	}
	return SegmentPeakBitRate(idx, seg)
}

// MediaPlaylist returns the playlist of rendition ("v", "v<n>",
// "a<stream>" or "s<subtitle key>"). Names not in the session's plan are ErrNotFound.
func (s *Service) MediaPlaylist(ctx context.Context, sess Session, rendition string) ([]byte, error) {
	if sess.Mode != ModeHLS {
		return nil, ErrNotFound
	}
	if err := sess.preparing(); err != nil {
		return nil, err
	}
	if key, ok := strings.CutPrefix(rendition, "s"); ok {
		if _, ok := sess.Plan.subtitle(key); !ok {
			return nil, ErrNotFound
		}
		return SubtitlePlaylist(sess.Plan.playlistEndMs(), key), nil
	}
	if _, err := mediaRendition(sess.Plan, rendition); err != nil {
		return nil, err
	}
	loc, err := s.location(ctx, sess)
	if err != nil {
		return nil, err
	}
	seg, err := s.segments(ctx, loc, sess.Plan)
	if err != nil {
		return nil, err
	}
	return MediaPlaylist(seg), nil
}

// Init returns the fMP4 initialisation segment of a video or audio
// rendition, creating the worker job if the worker does not have it.
func (s *Service) Init(ctx context.Context, sess Session, rendition string) ([]byte, error) {
	if sess.Mode != ModeHLS {
		return nil, ErrNotFound
	}
	if err := sess.preparing(); err != nil {
		return nil, err
	}
	if _, err := mediaRendition(sess.Plan, rendition); err != nil {
		return nil, err
	}
	var out []byte
	err := s.withJob(ctx, sess, rendition, func(jobID string) error {
		b, err := s.w.HLSInit(ctx, jobID)
		out = b
		return err
	})
	return out, err
}

// Segment streams media segment n of a video or audio rendition, creating
// the worker job if the worker does not have it. The caller closes the
// reader; size is its length in bytes.
func (s *Service) Segment(ctx context.Context, sess Session, rendition string, n int) (io.ReadCloser, int64, error) {
	if sess.Mode != ModeHLS {
		return nil, 0, ErrNotFound
	}
	if err := sess.preparing(); err != nil {
		return nil, 0, err
	}
	if _, err := mediaRendition(sess.Plan, rendition); err != nil {
		return nil, 0, err
	}
	loc, err := s.location(ctx, sess)
	if err != nil {
		return nil, 0, err
	}
	seg, err := s.segments(ctx, loc, sess.Plan)
	if err != nil {
		return nil, 0, err
	}
	if n < 0 || n >= seg.Len() {
		return nil, 0, ErrNotFound
	}
	var (
		body io.ReadCloser
		size int64
	)
	err = s.withJob(ctx, sess, rendition, func(jobID string) error {
		var err error
		body, size, err = s.w.HLSSegment(ctx, jobID, n)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	if sess.download && sess.Plan.Video.Encode != nil && rendition == VariantRendition(0) {
		s.noteEncoded(sess.ID, n, nil)
	}
	return body, size, nil
}

// mediaRendition checks a video or audio rendition name against the plan:
// "v" only for copied video, "v<n>" only for a rung of transcoded video,
// "a<stream>" for an audio stream with a job. It returns the audio stream
// index (-1 for video).
func mediaRendition(p Plan, rendition string) (int, error) {
	if rendition == VideoRendition {
		if p.Transcoded() {
			return 0, ErrNotFound
		}
		return -1, nil
	}
	if _, ok := p.variant(rendition); ok {
		if _, ok := p.Jobs[rendition]; !ok {
			return 0, ErrNotFound
		}
		return -1, nil
	}
	digits, ok := strings.CutPrefix(rendition, "a")
	if !ok {
		return 0, ErrNotFound
	}
	idx, err := strconv.Atoi(digits)
	if err != nil || strconv.Itoa(idx) != digits {
		return 0, ErrNotFound
	}
	if _, ok := p.audio(idx); !ok {
		return 0, ErrNotFound
	}
	if _, ok := p.Jobs[rendition]; !ok {
		return 0, ErrNotFound
	}
	return idx, nil
}

// withJob runs call with the rendition's worker job id. If the worker does
// not know the job (never created, idle-expired, restarted) it is created
// with the same request and call is retried once.
//
// This is the only place a worker job is created, and no job may outlive
// its play session: a request resolved just before the session ended must
// not re-create a job that the end has already deleted (or is about to).
// So the session is checked to be live before the create and again after
// it returns. Ending a session commits first and deletes its jobs second;
// if the second check still sees the session live, any end comes later and
// its deletion runs after the job exists. If it sees the session ended, the
// job is deleted here. Either way the ended session answers ErrNotFound,
// the same as every other signed-route failure.
//
// A rendition the worker has refused as broken (a file verdict, after the
// one re-create) is remembered for renditionFailureTTL: requests for it in
// that time get the same answer without asking the worker, so a player
// fetching every segment of a bad file does not start an ffmpeg per
// request. The memory of a session goes when the session ends.
func (s *Service) withJob(ctx context.Context, sess Session, rendition string, call func(jobID string) error) error {
	jobID := sess.Plan.Jobs[rendition]
	if jobID == "" {
		return ErrNotFound
	}
	if err := s.failedRendition(sess.ID, rendition); err != nil {
		return err
	}
	err := s.withJobOnce(ctx, sess, rendition, jobID, call)
	if errors.Is(err, errCopyRefused) {
		// The worker will not copy this audio (it does not cover the
		// video); convert it instead, if the plan may still change.
		next, ok, cerr := s.convertRendition(ctx, sess, rendition)
		switch {
		case cerr != nil:
			return cerr
		case ok:
			sess, jobID = next, next.Plan.Jobs[rendition]
			err = s.withJobOnce(ctx, sess, rendition, jobID, call)
		default:
			err = &UnsupportedError{Reason: ReasonMedia, Detail: "the media worker could not process the file"}
		}
	}
	var unsup *UnsupportedError
	if errors.As(err, &unsup) {
		s.rememberFailure(sess.ID, rendition, unsup)
	}
	if sess.download {
		s.noteDownloadWorker(err)
	}
	return err
}

// withJobOnce is withJob without the failure memory. Every worker answer
// about an nvenc session's video passes noteVideoVerdict, so a GPU that
// has gone or does not take the file moves the next sessions to software.
func (s *Service) withJobOnce(ctx context.Context, sess Session, rendition, jobID string, call func(jobID string) error) error {
	call0 := call
	call = func(jobID string) error {
		return s.noteVideoVerdict(sess, rendition, call0(jobID))
	}
	err := call(jobID)
	if !worker.IsJobNotFound(err) {
		return workerErr(err)
	}
	req, err := s.jobRequest(ctx, sess, rendition)
	if err != nil {
		return err
	}
	if err := s.requireUsable(ctx, sess); err != nil {
		return err
	}
	if _, err := s.w.HLSCreate(ctx, jobID, req); err != nil {
		var we *worker.Error
		if req.Audio != nil && req.Audio.Mode == worker.HLSAudioCopy && errors.As(err, &we) && we.Code == worker.CodeUnsupported {
			return fmt.Errorf("%w: %w", errCopyRefused, err)
		}
		return workerErr(s.noteVideoVerdict(sess, rendition, err))
	}
	if err := s.requireUsable(ctx, sess); err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
		defer cancel()
		if derr := s.w.HLSDelete(cctx, jobID); derr != nil && !worker.IsJobNotFound(derr) {
			s.log.WarnContext(ctx, "playback: delete worker job of an ended play session", "play_session_id", sess.ID, "job_id", jobID, "error", derr)
		}
		return err
	}
	return workerErr(call(jobID))
}

// errCopyRefused: the worker refused to create a copy-mode audio job (the
// audio does not cover the first or last planned segment, which
// AVFoundation will not play).
var errCopyRefused = errors.New("playback: the media worker will not copy this audio")

// convertRendition switches a copied audio rendition of sess to its
// converting mode, with a new job id, and stores the plan, provided the
// multivariant playlist has not been served (its CODECS must stay true).
// ok is false when the plan can no longer change; that is logged once per
// session and rendition (the failure memory then answers the rest).
func (s *Service) convertRendition(ctx context.Context, sess Session, rendition string) (Session, bool, error) {
	if sess.download {
		// A grant's plan is final once it is ready: its preparation
		// already created each copied audio job and converted those the
		// worker refused.
		return Session{}, false, nil
	}
	mu := s.sessLock(sess.ID)
	mu.Lock()
	defer mu.Unlock()
	r, err := s.q.GetUserPlaySession(ctx, playbackdb.GetUserPlaySessionParams{ID: sess.ID, UserID: sess.UserID})
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, false, ErrNotFound
	}
	if err != nil {
		return Session{}, false, fmt.Errorf("playback: read play session: %w", err)
	}
	cur, err := sessionFromRow(r)
	if err != nil {
		return Session{}, false, err
	}
	if cur.EndedAt != nil {
		return Session{}, false, ErrNotFound
	}
	idx, err := mediaRendition(cur.Plan, rendition)
	if err != nil || idx < 0 {
		return Session{}, false, ErrNotFound
	}
	i := slices.IndexFunc(cur.Plan.Audio, func(a AudioPlan) bool { return a.Stream == idx })
	if cur.Plan.Audio[i].Delivery != DeliveryCopy {
		// Another request converted it already.
		return cur, true, nil
	}
	if cur.MasterServed {
		k := failureKey{cur.ID, rendition}
		s.failMu.Lock()
		first := !s.copyRefusedLogged[k] && len(s.copyRefusedLogged) < renditionFailuresMax
		if first {
			s.copyRefusedLogged[k] = true
		}
		s.failMu.Unlock()
		if first {
			s.log.WarnContext(ctx, "playback: the media worker will not copy an audio rendition whose multivariant playlist was already served",
				"play_session_id", cur.ID, "rendition", rendition)
		}
		return Session{}, false, nil
	}
	convertAudio(&cur.Plan.Audio[i], cur.Capabilities)
	cur.Plan.Jobs[rendition] = s.newID()
	b, err := json.Marshal(cur.Plan)
	if err != nil {
		return Session{}, false, fmt.Errorf("playback: encode plan: %w", err)
	}
	var n int64
	err = s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		n, err = q.UpdateUnservedPlan(ctx, playbackdb.UpdateUnservedPlanParams{Plan: string(b), ID: cur.ID})
		return err
	})
	if err != nil {
		return Session{}, false, fmt.Errorf("playback: store plan: %w", err)
	}
	if n == 0 {
		// Ended, or the playlist was served in between.
		return Session{}, false, nil
	}
	return cur, true, nil
}

// renditionFailureTTL is how long a rendition the worker refused as broken
// is answered from memory.
const renditionFailureTTL = 30 * time.Second

// renditionFailuresMax bounds the failure memory; expired entries are
// dropped first, and if it is still full it is cleared.
const renditionFailuresMax = 1024

type failureKey struct{ playSessionID, rendition string }

type failureEntry struct {
	err   *UnsupportedError
	until time.Time
}

// failedRendition returns the remembered failure of a rendition, if any
// and not expired.
func (s *Service) failedRendition(playSessionID, rendition string) error {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	k := failureKey{playSessionID, rendition}
	f, ok := s.failures[k]
	if !ok {
		return nil
	}
	if !s.now().Before(f.until) {
		delete(s.failures, k)
		return nil
	}
	return f.err
}

func (s *Service) rememberFailure(playSessionID, rendition string, err *UnsupportedError) {
	now := s.now()
	s.failMu.Lock()
	defer s.failMu.Unlock()
	if len(s.failures) >= renditionFailuresMax {
		for k, f := range s.failures {
			if !now.Before(f.until) {
				delete(s.failures, k)
			}
		}
		if len(s.failures) >= renditionFailuresMax {
			clear(s.failures)
		}
	}
	s.failures[failureKey{playSessionID, rendition}] = failureEntry{err: err, until: now.Add(renditionFailureTTL)}
}

// forgetFailures drops every remembered failure of a play session.
func (s *Service) forgetFailures(playSessionID string) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	for k := range s.failures {
		if k.playSessionID == playSessionID {
			delete(s.failures, k)
		}
	}
	for k := range s.copyRefusedLogged {
		if k.playSessionID == playSessionID {
			delete(s.copyRefusedLogged, k)
		}
	}
}

// requireUsable is requireLive for a play session, requireLiveDownload for
// a download grant.
func (s *Service) requireUsable(ctx context.Context, sess Session) error {
	if sess.download {
		return s.requireLiveDownload(ctx, sess.ID)
	}
	return s.requireLive(ctx, sess.ID)
}

// requireLive returns nil if the play session can still be used by a signed
// URL (the same test as ResolveSigned, without touching it), ErrNotFound if
// not.
func (s *Service) requireLive(ctx context.Context, playSessionID string) error {
	nowMs := s.now().UnixMilli()
	row, err := s.q.ResolvePlaySession(ctx, playbackdb.ResolvePlaySessionParams{
		ID: playSessionID, IdleBefore: nowMs - IdleTimeout.Milliseconds(),
		CreatedBefore: nowMs - MaxSessionAge.Milliseconds(), Now: nowMs,
	})
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: play session ended", ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("playback: check play session: %w", err)
	}
	a, err := s.access.For(ctx, row.PlaySession.UserID, 0)
	if err != nil {
		return err
	}
	if !a.Can(access.View, access.Ref{LibraryID: row.LibraryID, TitleID: row.TitleID}) {
		return ErrNotFound
	}
	return nil
}

// jobRequest builds the worker request of a rendition from the plan and
// the media file's current location and segment plan.
func (s *Service) jobRequest(ctx context.Context, sess Session, rendition string) (worker.HLSJobRequest, error) {
	idx, err := mediaRendition(sess.Plan, rendition)
	if err != nil {
		return worker.HLSJobRequest{}, err
	}
	loc, err := s.location(ctx, sess)
	if err != nil {
		return worker.HLSJobRequest{}, err
	}
	seg, err := s.segments(ctx, loc, sess.Plan)
	if err != nil {
		return worker.HLSJobRequest{}, err
	}
	req := worker.HLSJobRequest{
		Root: loc.Root, Path: rootPath(loc.FolderPath, loc.RelPath), SegmentStartsMS: seg.StartsMS, Group: sess.ID,
		Download: sess.download,
	}
	if idx < 0 {
		req.Kind, req.Stream, req.TagHVC1 = worker.HLSKindVideo, sess.Plan.Video.Stream, sess.Plan.Video.TagHVC1
		if vv, ok := sess.Plan.variant(rendition); ok && sess.Plan.Video.Encode != nil {
			e := sess.Plan.Video.Encode
			req.Video = &worker.HLSVideo{
				Mode: worker.HLSVideoHEVC, Width: vv.Width, Height: vv.Height, MaxRate: int(vv.MaxBitRate),
				Deinterlace: sess.Plan.Video.Deinterlace, Encoder: worker.HLSEncoderSoftware,
				CRF: e.CRF, Range: e.Range, Preset: e.Preset,
			}
		} else if ok {
			req.Video = &worker.HLSVideo{
				Mode: worker.HLSVideoH264, Width: vv.Width, Height: vv.Height,
				BitRate: int(vv.BitRate), MaxRate: int(vv.MaxBitRate), Deinterlace: sess.Plan.Video.Deinterlace,
				// The stored encoder, verbatim: a new plan always holds one;
				// an old plan's empty value is software by the contract and
				// equals what its jobs were created with, so a worker still
				// holding one does not answer a re-create as a conflict.
				Encoder: sess.Plan.Video.Encoder,
			}
		}
		return req, nil
	}
	ap, _ := sess.Plan.audio(idx)
	req.Kind, req.Stream = worker.HLSKindAudio, idx
	switch ap.Delivery {
	case DeliveryCopy:
		req.Audio = &worker.HLSAudio{Mode: worker.HLSAudioCopy}
	case DeliveryFLAC:
		req.Audio = &worker.HLSAudio{Mode: worker.HLSAudioFLAC, Channels: ap.OutChannels}
	case DeliveryEAC3:
		req.Audio = &worker.HLSAudio{Mode: worker.HLSAudioEAC3, Channels: ap.OutChannels}
	default:
		req.Audio = &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: ap.OutChannels}
	}
	return req, nil
}

// workerErr maps a worker error onto playback's errors.
func workerErr(err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var we *worker.Error
	if errors.As(err, &we) {
		switch we.Code {
		case worker.CodeNotFound:
			return fmt.Errorf("%w: %w", ErrNotFound, err)
		case worker.CodeUnsupported, worker.CodeFailed, worker.CodeTooLarge:
			return &UnsupportedError{Reason: ReasonMedia, Detail: "the media worker could not process the file"}
		case worker.CodeBadRequest, worker.CodeConflict, worker.CodeMethodNotAllowed:
			return fmt.Errorf("playback: media worker refused the request: %w", err)
		case worker.CodeBusy:
			return fmt.Errorf("%w: %w", ErrWorkerBusy, err)
		}
	}
	// Everything else, a protocol error (a redirect, a malformed answer)
	// included, means the worker could not give a verdict: retryable.
	return fmt.Errorf("%w: %w", ErrWorkerUnavailable, err)
}

// location finds the session's media file (access was checked when the
// session was resolved).
func (s *Service) location(ctx context.Context, sess Session) (library.FileLocation, error) {
	a, err := s.sessionScope(ctx, sess)
	if err != nil {
		return library.FileLocation{}, err
	}
	loc, err := s.lib.GetMediaFile(ctx, a, sess.MediaFileID)
	if err != nil {
		return library.FileLocation{}, libErr(err)
	}
	return loc, nil
}

// rootPath is the media-root-relative path of a file in a library folder.
func rootPath(folder, rel string) string {
	if folder == "" || folder == "." {
		return rel
	}
	return folder + "/" + rel
}

// openMedia opens a regular file on a named media root through os.Root, so
// no stored path can leave the root. Anything but a regular file is
// ErrNotFound.
func (s *Service) openMedia(root, folder, rel string) (*os.File, os.FileInfo, error) {
	dir, ok := s.roots[root]
	if !ok {
		return nil, nil, fmt.Errorf("%w: media root %q is not configured", ErrNotFound, root)
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: open media root %q: %w", ErrNotFound, root, logging.Pathless(err))
	}
	defer r.Close() // files opened through r stay open
	return openRegular(r, rootPath(folder, rel))
}

// openRegular opens name in r without blocking (see openReadFlags), then
// requires the opened file itself (fstat, not a second lookup) to be a
// regular file. Any failure is ErrNotFound. Errors carry no path, so a
// caller that logs one names no file.
func openRegular(r *os.Root, name string) (*os.File, os.FileInfo, error) {
	f, err := r.OpenFile(name, openReadFlags, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: open file: %w", ErrNotFound, logging.Pathless(err))
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, nil, fmt.Errorf("%w: not a regular file", ErrNotFound)
	}
	return f, st, nil
}

// statMedia returns the size and mtime (unix ms) of a media file.
func (s *Service) statMedia(loc library.FileLocation) (int64, int64, error) {
	f, st, err := s.openMedia(loc.Root, loc.FolderPath, loc.RelPath)
	if err != nil {
		return 0, 0, err
	}
	f.Close()
	return st.Size(), st.ModTime().UnixMilli(), nil
}

// ---------------------------------------------------------------- keyframes

// segments returns the segment plan of the session's video stream. A
// transcoded session has the fixed plan (FixedSegments) and never waits.
// For copied video the keyframe index normally comes from the scan; a file
// without one (or with one for another size or mtime) gets it built in the
// background, and if that does not finish within the prepare wait the
// answer is ErrPreparing.
func (s *Service) segments(ctx context.Context, loc library.FileLocation, p Plan) (Segments, error) {
	if p.Segments != nil {
		// A download's cut points, fixed when it became ready; a file
		// changed since revokes the grant before any request gets here.
		return Segments{StartsMS: p.Segments.StartsMS, DurationMs: p.Segments.DurationMs}, nil
	}
	if p.Transcoded() {
		return FixedSegments(p.transcodeEndMs())
	}
	// The cache is keyed by the file as it is on disk now, not as the last
	// scan saw it: a file replaced in place must not be cut at the old
	// file's keyframes.
	size, mtime, err := s.statMedia(loc)
	if err != nil {
		return Segments{}, err
	}
	loc.Size, loc.Mtime = size, mtime
	k := segKey{mediaFileID: loc.ID, stream: p.Video.Stream, size: loc.Size, mtime: loc.Mtime, planDuration: p.DurationMs}
	s.segMu.Lock()
	seg, ok := s.segCache[k]
	s.segMu.Unlock()
	if ok {
		return seg, nil
	}
	idx, err := s.keyframes(ctx, loc, p.Video.Stream)
	if err != nil {
		return Segments{}, err
	}
	dur := idx.DurationMs
	if dur <= 0 {
		dur = p.DurationMs
	}
	seg, err = PlanSegments(idx.TimesMS, dur)
	if err != nil {
		return Segments{}, err
	}
	s.segMu.Lock()
	if len(s.segCache) >= segCacheMax {
		clear(s.segCache)
	}
	s.segCache[k] = seg
	s.segMu.Unlock()
	return seg, nil
}

// keyframes returns the keyframe index of a video stream as stored for the
// file's current size and mtime, else waits for (starting if need be) the
// background build of it.
func (s *Service) keyframes(ctx context.Context, loc library.FileLocation, stream int) (library.KeyframeIndex, error) {
	return s.keyframesWait(ctx, loc, stream, s.prepareWait)
}

// keyframesWait is keyframes waiting up to wait for the build.
func (s *Service) keyframesWait(ctx context.Context, loc library.FileLocation, stream int, wait time.Duration) (library.KeyframeIndex, error) {
	idx, ok, err := s.lib.Keyframes(ctx, loc.ID, stream)
	if err != nil {
		return library.KeyframeIndex{}, fmt.Errorf("playback: read keyframe index: %w", err)
	}
	if ok && idx.Size == loc.Size && idx.Mtime == loc.Mtime {
		return idx, nil
	}
	key := fmt.Sprintf("%s/%d/%d/%d", loc.ID, stream, loc.Size, loc.Mtime)
	f := s.keyframeFlights.start(s, key, func(bg context.Context) (library.KeyframeIndex, error) {
		return s.buildKeyframes(bg, loc, stream)
	})
	idx, err, done := f.wait(ctx, wait)
	if !done {
		return library.KeyframeIndex{}, ErrPreparing
	}
	return idx, err
}

// buildKeyframes asks the worker for a stream's keyframe index, at the
// interactive priority (a player is waiting), and stores it. It runs under
// the service's lifetime, not a request's.
func (s *Service) buildKeyframes(ctx context.Context, loc library.FileLocation, stream int) (library.KeyframeIndex, error) {
	res, err := s.w.Keyframes(ctx, worker.KeyframesRequest{
		Root: loc.Root, Path: rootPath(loc.FolderPath, loc.RelPath), Stream: stream, Priority: worker.PriorityInteractive,
	})
	if err != nil {
		return library.KeyframeIndex{}, workerErr(err)
	}
	if len(res.TimesMS) == 0 {
		return library.KeyframeIndex{}, unsupported(ReasonNoKeyframes, "the video stream has no keyframes")
	}
	if len(res.TimesMS) > library.MaxKeyframes {
		return library.KeyframeIndex{}, unsupported(ReasonMedia, "the video stream has too many keyframes")
	}
	for i, t := range res.TimesMS {
		if t < 0 || (i > 0 && t <= res.TimesMS[i-1]) {
			return library.KeyframeIndex{}, fmt.Errorf("playback: worker returned unordered keyframe times for media file %s", loc.ID)
		}
	}
	idx := library.KeyframeIndex{Size: loc.Size, Mtime: loc.Mtime, TimesMS: res.TimesMS, DurationMs: res.DurationMS, GOPBytes: res.GOPBytes}
	if err := s.lib.SetKeyframes(ctx, loc.ID, stream, idx); err != nil {
		// The index is still good for the requests waiting on it; the next
		// request without it builds it again.
		s.log.WarnContext(ctx, "playback: write keyframe index", "media_file_id", loc.ID, "error", err)
	}
	return idx, nil
}

// ---------------------------------------------------------------- subtitles

// subtitleCacheName is where a converted subtitle is cached under the
// data directory: its directory, the prefix every version of it shares,
// and its name for this size and mtime of the source.
func subtitleCacheName(mediaFileID, key string, size, mtime int64) (dir, prefix, name string) {
	dir = "subtitles/" + mediaFileID[:2]
	prefix = mediaFileID + "-" + key + "-"
	return dir, prefix, fmt.Sprintf("%s%d-%d.vtt", prefix, size, mtime)
}

// prefetchSubtitles starts, after a session is created, the conversion of
// every embedded text subtitle of the file not already cached: one worker
// call for all of them, in the background, so the file is read once and
// the first subtitle request finds them ready.
func (s *Service) prefetchSubtitles(loc library.FileLocation, p Plan) {
	if s.dataDir == "" || !db.ValidID(loc.ID) {
		return
	}
	if slices.IndexFunc(p.Subtitles, func(sp SubtitlePlan) bool { return sp.Deliverable && !sp.External }) < 0 {
		return
	}
	size, mtime, err := s.statMedia(loc)
	if err != nil {
		return
	}
	loc.Size, loc.Mtime = size, mtime
	if len(s.uncachedEmbedded(loc, p)) == 0 {
		return
	}
	s.embeddedFlight(loc, p)
}

// uncachedEmbedded lists the embedded deliverable subtitle streams of p
// not yet cached for loc's size and mtime and not remembered as failed.
func (s *Service) uncachedEmbedded(loc library.FileLocation, p Plan) []int {
	var out []int
	for _, sp := range p.Subtitles {
		if !sp.Deliverable || sp.External || sp.Stream == nil {
			continue
		}
		dir, _, name := subtitleCacheName(loc.ID, sp.Key, loc.Size, loc.Mtime)
		if _, ok := s.readCache(dir + "/" + name); ok {
			continue
		}
		if s.failedSubtitle(subtitleFailureKey{loc.ID, loc.Size, loc.Mtime, *sp.Stream}) == nil {
			out = append(out, *sp.Stream)
		}
	}
	return out
}

// embeddedFlight starts (or joins) the background conversion of every
// embedded deliverable subtitle of a file at its current size and mtime.
// The result maps stream index to WebVTT; each track is cached as well.
func (s *Service) embeddedFlight(loc library.FileLocation, p Plan) *flight[map[int][]byte] {
	streams := map[int]string{}
	for _, sp := range p.Subtitles {
		if sp.Deliverable && !sp.External && sp.Stream != nil {
			streams[*sp.Stream] = sp.Key
		}
	}
	key := fmt.Sprintf("%s/%d/%d", loc.ID, loc.Size, loc.Mtime)
	return s.subtitleFlights.start(s, key, func(bg context.Context) (map[int][]byte, error) {
		list := make([]int, 0, len(streams))
		for st := range streams {
			list = append(list, st)
		}
		slices.Sort(list)
		if len(list) > worker.MaxSubtitleStreams {
			list = list[:worker.MaxSubtitleStreams]
		}
		res, err := s.w.Subtitles(bg, worker.SubtitlesRequest{Root: loc.Root, Path: rootPath(loc.FolderPath, loc.RelPath), Streams: list})
		if err != nil {
			err = workerErr(err)
			if subtitleVerdict(err) {
				s.rememberSubtitleFailures(loc, list, err)
			}
			return nil, err
		}
		out := make(map[int][]byte, len(res.Subtitles))
		for _, tr := range res.Subtitles {
			if _, asked := streams[tr.Stream]; !asked {
				continue
			}
			vtt := []byte(tr.VTT)
			out[tr.Stream] = vtt
			dir, prefix, name := subtitleCacheName(loc.ID, streams[tr.Stream], loc.Size, loc.Mtime)
			s.writeCache(bg, dir, prefix, name, vtt)
		}
		var missing []int
		for _, st := range list {
			if _, ok := out[st]; !ok {
				missing = append(missing, st)
			}
		}
		if len(missing) > 0 {
			s.rememberSubtitleFailures(loc, missing, ErrNotFound)
		}
		return out, nil
	})
}

// subtitleFailureKey names one embedded subtitle track of one version of
// a media file.
type subtitleFailureKey struct {
	mediaFileID string
	size, mtime int64
	stream      int
}

type subtitleFailureEntry struct {
	err   error
	until time.Time
}

// failedSubtitle returns the remembered failure of an embedded track, if
// any and not expired.
func (s *Service) failedSubtitle(k subtitleFailureKey) error {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	f, ok := s.subtitleFailures[k]
	if !ok {
		return nil
	}
	if !s.now().Before(f.until) {
		delete(s.subtitleFailures, k)
		return nil
	}
	return f.err
}

// rememberSubtitleFailures records embedded tracks of loc that the worker
// left out of its answer or failed with a verdict on the file, for
// renditionFailureTTL, bounded like the rendition failures. A worker that
// could not give a verdict (down, busy, broken protocol) is not
// remembered: the next request tries again.
func (s *Service) rememberSubtitleFailures(loc library.FileLocation, streams []int, err error) {
	now := s.now()
	s.failMu.Lock()
	defer s.failMu.Unlock()
	if len(s.subtitleFailures)+len(streams) > renditionFailuresMax {
		for k, f := range s.subtitleFailures {
			if !now.Before(f.until) {
				delete(s.subtitleFailures, k)
			}
		}
		if len(s.subtitleFailures)+len(streams) > renditionFailuresMax {
			clear(s.subtitleFailures)
		}
	}
	for _, st := range streams {
		s.subtitleFailures[subtitleFailureKey{loc.ID, loc.Size, loc.Mtime, st}] = subtitleFailureEntry{err: err, until: now.Add(renditionFailureTTL)}
	}
}

// subtitleVerdict reports whether a failed conversion call is a verdict on
// the file (remembered) rather than a worker that could not answer.
func subtitleVerdict(err error) bool {
	var unsup *UnsupportedError
	return errors.As(err, &unsup) || (errors.Is(err, ErrNotFound) && !errors.Is(err, ErrWorkerUnavailable))
}

// SubtitleVTT returns subtitle key of the session as WebVTT, from the cache
// in the data directory or converted by the worker. Only keys of
// deliverable tracks in the session's own plan are accepted. An embedded
// track comes from the file's one background conversion (started at
// create); a request that arrives before it finishes waits up to the
// prepare wait, then gets ErrPreparing. An external subtitle file is
// converted on the spot.
func (s *Service) SubtitleVTT(ctx context.Context, sess Session, key string) ([]byte, error) {
	if err := sess.preparing(); err != nil {
		return nil, err
	}
	sp, ok := sess.Plan.subtitle(key)
	if !ok || !safeName(key) {
		return nil, ErrNotFound
	}
	loc, err := s.location(ctx, sess)
	if err != nil {
		return nil, err
	}
	if !db.ValidID(loc.ID) {
		return nil, ErrNotFound
	}
	if !sp.External {
		size, mtime, err := s.statMedia(loc)
		if err != nil {
			return nil, err
		}
		loc.Size, loc.Mtime = size, mtime
		dir, _, name := subtitleCacheName(loc.ID, key, size, mtime)
		if b, ok := s.readCache(dir + "/" + name); ok {
			return b, nil
		}
		if sp.Stream == nil {
			return nil, ErrNotFound
		}
		if err := s.failedSubtitle(subtitleFailureKey{loc.ID, size, mtime, *sp.Stream}); err != nil {
			return nil, err
		}
		f := s.embeddedFlight(loc, sess.Plan)
		res, err, done := f.wait(ctx, s.prepareWait)
		if !done {
			return nil, ErrPreparing
		}
		if err != nil {
			return nil, err
		}
		b, ok := res[*sp.Stream]
		if !ok {
			return nil, ErrNotFound
		}
		return b, nil
	}

	a, err := s.sessionScope(ctx, sess)
	if err != nil {
		return nil, err
	}

	sl, err := s.lib.GetSubtitle(ctx, a, sp.SubtitleID)
	if err != nil {
		return nil, libErr(err)
	}
	if sl.ItemID != sess.ItemID {
		return nil, ErrNotFound
	}
	f, st, err := s.openMedia(sl.Root, sl.FolderPath, sl.RelPath)
	if err != nil {
		return nil, err
	}
	f.Close()
	dir, prefix, name := subtitleCacheName(loc.ID, key, st.Size(), st.ModTime().UnixMilli())
	if b, ok := s.readCache(dir + "/" + name); ok {
		return b, nil
	}
	res, err := s.w.Subtitle(ctx, worker.SubtitleRequest{Root: sl.Root, Path: rootPath(sl.FolderPath, sl.RelPath)})
	if err != nil {
		return nil, workerErr(err)
	}
	if len(res.VTT) > worker.MaxSubtitleBytes {
		return nil, unsupported(ReasonMedia, "the subtitle is too large")
	}
	vtt := []byte(res.VTT)
	s.writeCache(ctx, dir, prefix, name, vtt)
	return vtt, nil
}

// safeName accepts the characters subtitle keys are made of.
func safeName(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c == '-') {
			return false
		}
	}
	return true
}

func (s *Service) readCache(rel string) ([]byte, bool) {
	if s.dataDir == "" {
		return nil, false
	}
	r, err := os.OpenRoot(s.dataDir)
	if err != nil {
		return nil, false
	}
	defer r.Close()
	f, st, err := openRegular(r, rel)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if st.Size() > worker.MaxSubtitleBytes {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(f, worker.MaxSubtitleBytes+1))
	if err != nil || len(b) > worker.MaxSubtitleBytes {
		return nil, false
	}
	return b, true
}

// writeCache stores a converted subtitle (directories 0700, file 0600,
// written to a temporary name and renamed) and removes cached conversions
// of older versions of the same file. Failures are logged: the cache is
// an optimisation.
func (s *Service) writeCache(ctx context.Context, dir, prefix, name string, data []byte) {
	if s.dataDir == "" {
		return
	}
	fail := func(what string, err error) {
		s.log.WarnContext(ctx, "playback: subtitle cache: "+what, "error", logging.Pathless(err))
	}
	r, err := os.OpenRoot(s.dataDir)
	if err != nil {
		fail("open data dir", err)
		return
	}
	defer r.Close()
	if err := r.MkdirAll(dir, 0o700); err != nil {
		fail("create directory", err)
		return
	}
	for _, d := range []string{"subtitles", dir} {
		if err := r.Chmod(d, 0o700); err != nil {
			fail("chmod directory", err)
			return
		}
	}
	tmp := dir + "/." + name + "." + db.NewID() + ".tmp"
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		fail("create file", err)
		return
	}
	_, werr := f.Write(data)
	cerr := f.Chmod(0o600)
	if err := errors.Join(werr, cerr, f.Close()); err != nil {
		_ = r.Remove(tmp)
		fail("write file", err)
		return
	}
	if err := r.Rename(tmp, dir+"/"+name); err != nil {
		_ = r.Remove(tmp)
		fail("rename file", err)
		return
	}
	entries, err := fs.ReadDir(r.FS(), dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if n := e.Name(); strings.HasPrefix(n, prefix) && n != name && e.Type().IsRegular() {
			_ = r.Remove(dir + "/" + n)
		}
	}
}
