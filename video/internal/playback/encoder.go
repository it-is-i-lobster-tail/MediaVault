package playback

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbackdb"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// The encoder of a transcode is fixed per play session (phase 4). libx264
// and each hardware encoder (NVENC, VA-API, VideoToolbox) write different
// parameter sets, so their init segments
// differ, and a player may hold a rendition's init long after the worker
// dropped the job behind it (jobs go after 60 s idle and are re-created on
// the next request). A rendition must therefore never change encoder, so
// the choice is made once, when the session is created, stored in the
// plan, and sent on every create of every variant. The worker obeys or
// refuses; when the GPU it was given has gone (or does not take the file),
// the session's video fails and the client starts a new session, which is
// software (gpuFailed).

// Video encoders of a transcode (VideoPlan.Encoder).
const (
	EncoderSoftware     = worker.HLSEncoderSoftware
	EncoderNVENC        = worker.HLSEncoderNVENC
	EncoderVAAPI        = worker.HLSEncoderVAAPI
	EncoderVideoToolbox = worker.HLSEncoderVideoToolbox
)

// IsHardwareEncoder reports whether e is a GPU encoder, one whose sessions
// count against the worker's GPU pool.
func IsHardwareEncoder(e string) bool { return worker.IsHardwareEncoder(e) }

// EncoderOffer is what the worker offers a new transcode: an input of
// Decide, so the decision stays a pure function of its arguments.
type EncoderOffer struct {
	// Hardware is the worker's hardware encoder (a worker.HardwareEncoders
	// name) when it is usable, its GPU pool has room for another session,
	// and nothing remembered rules it out for the file; else empty.
	Hardware string
}

// encoder is the encoder Decide stores for a transcode given offer and
// the transcode's ladder: the hardware encoder only if offered and every
// rung suits it (gpuFits).
func (o EncoderOffer) encoder(variants []VideoVariant) string {
	if IsHardwareEncoder(o.Hardware) && gpuFits(variants) {
		return o.Hardware
	}
	return EncoderSoftware
}

// The smallest picture a GPU rendition may have: the worker's start-up
// check encodes 256x144 (args_nvenc.go, nvencCheckWidth and
// nvencCheckHeight) with every hardware encoder, so that is the size the
// encoder is known to take; its own minimum depends on the GPU. A ladder with any
// rung below it (a tiny or very narrow source) is software.
const (
	gpuMinSide       = 144
	gpuMinLongerSide = 256
)

// gpuFits reports whether every rung has both sides at least
// gpuMinSide and its longer side at least gpuMinLongerSide.
func gpuFits(variants []VideoVariant) bool {
	for _, v := range variants {
		if min(v.Width, v.Height) < gpuMinSide || max(v.Width, v.Height) < gpuMinLongerSide {
			return false
		}
	}
	return true
}

// OfferFromHealth reads the worker's health answer, given the number of
// live play sessions already pinned to a hardware encoder. A failed call,
// no usable GPU or a GPU pool already promised to that many sessions
// offers software only. The pool's size (HWSlots), not its free slots, is
// what counts: a session that is between runs holds no slot, yet will
// want one.
func OfferFromHealth(h *worker.HealthInfo, err error, liveGPU int) EncoderOffer {
	if err != nil || h == nil {
		return EncoderOffer{}
	}
	enc, slots := h.Video.Hardware()
	if !IsHardwareEncoder(enc) || liveGPU >= slots {
		return EncoderOffer{}
	}
	return EncoderOffer{Hardware: enc}
}

// Encoder is the encoder of a transcoded plan: software for a plan stored
// before the field existed. Empty for a copy.
func (p Plan) Encoder() string {
	switch {
	case !p.Transcoded():
		return ""
	case p.Video.Encoder == "":
		return EncoderSoftware
	}
	return p.Video.Encoder
}

const (
	// HealthCacheTTL is how long the worker's health answer is reused: a
	// burst of session creates asks the worker once. The sessions already
	// pinned to NVENC are counted afresh by every create.
	HealthCacheTTL = 10 * time.Second
	// HealthTimeout bounds the health call a create waits on; a worker
	// slower than that is answered with software.
	HealthTimeout = 2 * time.Second
	// GPUFailureSoftware is how long every new transcode is software
	// after a video rendition of an nvenc session failed with a verdict
	// (the GPU may have gone; the worker's own re-check takes a while to
	// say so), and GPUFileFailureSoftware how long the file of that
	// rendition is (the failure may be the file's: a stream the GPU takes
	// badly). Without them a client's new session, made at once, could be
	// pinned to nvenc again by a worker that has not noticed yet.
	GPUFailureSoftware     = 30 * time.Second
	GPUFileFailureSoftware = 10 * time.Minute
	// gpuFileFailuresMax bounds the files remembered.
	gpuFileFailuresMax = 1024
)

// encoderCache holds the last health answer and the remembered NVENC
// failures. Its mutex guards the fields only, never the health call,
// which runs as a flight shared by the creates that miss the cache
// together.
type encoderCache struct {
	mu     sync.Mutex
	at     time.Time
	health worker.HealthInfo
	ok     bool // the health call succeeded
	valid  bool
	// gen counts gpuFailed calls: a health flight stores its answer
	// only if none happened since it started, so an answer read before a
	// failure cannot undo it.
	gen uint64
	// softUntil: every transcode is software until then; softFiles: a
	// media file's transcodes are software until its time.
	softUntil time.Time
	softFiles map[string]time.Time
}

// encoderChoice is what a create learns before deciding: the offer, and
// for an nvenc offer the GPU pool's size, against which the create counts
// the live nvenc sessions again when it stores the session.
type encoderChoice struct {
	offer EncoderOffer
	slots int
}

// encoderOffer returns the worker's current offer for a new transcode of
// mediaFileID by deviceID, from a health answer under HealthCacheTTL old
// and a count of the live sessions pinned to NVENC. It never fails: a
// worker that errs or does not answer within HealthTimeout offers
// software, and that answer is cached too, so creates during an outage do
// not each wait for the timeout; a failed count is software as well. It
// is called outside every transaction.
func (s *Service) encoderOffer(ctx context.Context, mediaFileID, deviceID string) encoderChoice {
	c := &s.encCache
	now := s.now()
	c.mu.Lock()
	if now.Before(c.softUntil) || now.Before(c.softFiles[mediaFileID]) {
		c.mu.Unlock()
		return encoderChoice{}
	}
	gen := c.gen
	c.mu.Unlock()
	info, ok := s.readHealth(ctx, gen)
	if !ok {
		return encoderChoice{}
	}
	c.mu.Lock()
	later := c.gen != gen
	c.mu.Unlock()
	if later {
		// A GPU failure came in while the answer was on its way.
		return encoderChoice{}
	}
	h := info.Video
	enc, slots := h.Hardware()
	if enc == "" || slots <= 0 {
		return encoderChoice{}
	}
	live, err := s.liveGPU(ctx, deviceID)
	if err != nil {
		s.log.WarnContext(ctx, "playback: count GPU play sessions; the new one uses software", "err", err)
		return encoderChoice{}
	}
	o := OfferFromHealth(&worker.HealthInfo{Video: h}, nil, live)
	if o.Hardware == "" {
		return encoderChoice{}
	}
	return encoderChoice{offer: o, slots: slots}
}

// readHealth returns the worker's health answer from the cache when it is
// under HealthCacheTTL old, else from one call shared by every caller that
// misses the cache together (one flight per gen, so a create after a GPU
// failure does not share a call that started before it). ok is false when
// the worker erred or did not answer within HealthTimeout; that answer is
// cached too, so callers during an outage do not each wait for the
// timeout. A flight stores its answer only while gen is current.
func (s *Service) readHealth(ctx context.Context, gen uint64) (worker.HealthInfo, bool) {
	c := &s.encCache
	now := s.now()
	c.mu.Lock()
	h, ok, fresh := c.health, c.ok, c.valid && now.Sub(c.at) < HealthCacheTTL
	c.mu.Unlock()
	if fresh {
		return h, ok
	}
	f := s.healthFlights.start(s, "health:"+strconv.FormatUint(gen, 10), func(bg context.Context) (worker.HealthInfo, error) {
		hctx, cancel := context.WithTimeout(bg, s.healthWait)
		defer cancel()
		hi, err := s.w.Health(hctx)
		if err != nil {
			s.log.Warn("media worker health check failed; new transcodes use software", "err", err)
		}
		var info worker.HealthInfo
		if err == nil && hi != nil {
			info = *hi
		}
		c.mu.Lock()
		if c.gen == gen {
			c.at, c.health, c.ok, c.valid = s.now(), info, err == nil && hi != nil, true
		}
		c.mu.Unlock()
		if err == nil && hi == nil {
			err = errors.New("playback: no health answer")
		}
		return info, err
	})
	info, err, done := f.wait(ctx, s.healthWait)
	if !done || err != nil {
		return worker.HealthInfo{}, false
	}
	return info, true
}

// liveGPU counts the live play sessions pinned to NVENC, other than
// deviceID's (a create ends the device's previous session).
func (s *Service) liveGPU(ctx context.Context, deviceID string) (int, error) {
	nowMs := s.now().UnixMilli()
	n, err := s.q.CountLiveGPUPlaySessions(ctx, playbackdb.CountLiveGPUPlaySessionsParams{
		IdleBefore: nowMs - IdleTimeout.Milliseconds(), CreatedBefore: nowMs - MaxSessionAge.Milliseconds(), DeviceID: deviceID,
	})
	if err != nil {
		return 0, fmt.Errorf("playback: count GPU play sessions: %w", err)
	}
	return int(n), nil
}

// gpuFailed records that a video rendition of an nvenc session of
// mediaFileID failed with a verdict: for GPUFailureSoftware every new
// transcode is software, for GPUFileFailureSoftware that file's are,
// and the cached health answer (and any health call on its way) is
// dropped.
func (s *Service) gpuFailed(mediaFileID string) {
	now := s.now()
	c := &s.encCache
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gen++
	c.valid = false
	c.softUntil = now.Add(GPUFailureSoftware)
	if c.softFiles == nil {
		c.softFiles = map[string]time.Time{}
	}
	if _, ok := c.softFiles[mediaFileID]; !ok && len(c.softFiles) >= gpuFileFailuresMax {
		for k, until := range c.softFiles {
			if !now.Before(until) {
				delete(c.softFiles, k)
			}
		}
		if len(c.softFiles) >= gpuFileFailuresMax {
			clear(c.softFiles)
		}
	}
	c.softFiles[mediaFileID] = now.Add(GPUFileFailureSoftware)
}

// noteVideoVerdict looks at err, from the worker about rendition of sess,
// and returns the error to go on with. A verdict on an nvenc video
// rendition (the worker refused the job, CodeUnsupported, or its run
// failed, CodeFailed) calls gpuFailed; a busy worker, one that could not
// answer, or a refused request is no verdict on the GPU. A verdict on an
// encoded download's video fails the grant (encodeFailed); but when the
// worker offers no download encoder now, the refusal is the worker's, not
// the file's, and it is returned as a worker outage (CodeUnavailable,
// retryable: the download route holds the request and then answers 503),
// never as the 422 a downloader may take for final.
func (s *Service) noteVideoVerdict(sess Session, rendition string, err error) error {
	var we *worker.Error
	if err == nil || !errors.As(err, &we) {
		return err
	}
	verdict := we.Code == worker.CodeUnsupported || we.Code == worker.CodeFailed
	if sess.download && sess.Plan.Video.Encode != nil {
		if _, ok := sess.Plan.variant(rendition); ok && verdict && !s.encodeFailed(sess) {
			return &worker.Error{Status: we.Status, Code: worker.CodeUnavailable,
				Message: "the media worker offers no download encoder now: " + we.Message}
		}
		return err
	}
	if !IsHardwareEncoder(sess.Plan.Encoder()) {
		return err
	}
	if _, ok := sess.Plan.variant(rendition); ok && verdict {
		s.gpuFailed(sess.MediaFileID)
	}
	return err
}
