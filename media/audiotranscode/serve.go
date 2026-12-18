package audiotranscode

import (
	"context"
	"errors"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Response headers of profile requests (see docs/transcoding.md).
const (
	HeaderProfile       = "X-MediaVault-Profile"              // profile actually served
	HeaderState         = "X-MediaVault-Representation-State" // cached (complete file) | streaming (live)
	HeaderReady         = "X-MediaVault-Representation-Ready" // live: true when a complete cached file exists now
	HeaderReadyFinal    = "X-MediaVault-Representation-Final" // trailer of a live response: ready | pending
	HeaderStart         = "X-MediaVault-Start-Time"           // live: seconds of source time at output position 0
	HeaderDuration      = "X-MediaVault-Duration-MS"          // source duration
	HeaderMediaRevision = "X-MediaVault-Media-Revision"       // source digest the bytes derive from
)

var startPattern = regexp.MustCompile(`^[0-9]{1,6}(\.[0-9]{1,3})?$`)

// ParseStart parses ?t= (seconds, at most three decimals) into milliseconds.
func ParseStart(v string) (int64, error) {
	if !startPattern.MatchString(v) {
		return 0, errors.New("invalid start")
	}
	whole, frac, _ := strings.Cut(v, ".")
	s, _ := strconv.ParseInt(whole, 10, 64)
	ms := s * 1000
	if frac != "" {
		f, _ := strconv.ParseInt((frac + "00")[:3], 10, 64)
		ms += f
	}
	return ms, nil
}

// RangeStart returns the first byte of a single "bytes=N-[M]" range, -1 when
// there is no usable Range header (absent or not a byte range), and an error
// for several ranges.
func RangeStart(h http.Header) (int64, error) {
	vals := h.Values("Range")
	if len(vals) == 0 {
		return -1, nil
	}
	if len(vals) > 1 || strings.Contains(vals[0], ",") {
		return 0, audiocore.Problem{Status: 416, Code: "single_range_only"}
	}
	spec, ok := strings.CutPrefix(vals[0], "bytes=")
	if !ok {
		return -1, nil
	}
	first, last, ok := strings.Cut(spec, "-")
	if ok && strings.TrimSpace(first) == "" {
		if n, e := strconv.ParseInt(strings.TrimSpace(last), 10, 64); e == nil && n == 0 {
			return 0, audiocore.Problem{Status: 416, Code: "range_not_satisfiable"} // zero-length suffix
		}
	}
	if !ok || first == "" { // suffix range: counts from the unknown end
		return 1, nil
	}
	n, e := strconv.ParseInt(first, 10, 64)
	if e != nil || n < 0 {
		return -1, nil
	}
	return n, nil
}

var errPending = audiocore.Problem{Status: 409, Code: "representation_not_ready"}

// EntryGone reports a ServeEntry failure meaning the cached file vanished or
// failed verification before anything was written; the caller may rebuild.
func EntryGone(e error) bool {
	var prob audiocore.Problem
	return errors.As(e, &prob) && (prob.Code == "representation_evicted" || prob.Code == "representation_unavailable")
}

// errLimit: no live slot, the account's queue is full, or the service is
// stopping (429 with Retry-After: 5).
var errLimit = audiocore.Problem{Status: 429, Code: "transcode_limit"}

// ErrProfileUnavailable: a valid profile this item does not offer.
var ErrProfileUnavailable = audiocore.Problem{Status: 409, Code: "profile_unavailable"}

type profileRequest struct {
	ref     audiocore.MediaRef
	m       audiocore.MediaFile
	src     SourceInfo
	rep     Representation
	startMS int64
	hasT    bool
}

// ServeProfile implements ?profile= for every kind's audio route; it is
// what audiocore.App.ServeProfile reaches. See docs/transcoding.md for the exact
// status codes and headers.
func (s *Service) ServeProfile(w http.ResponseWriter, r *http.Request, p audiocore.Principal, ref audiocore.MediaRef) error {
	c, ok := ClassOf(ref.Kind)
	if !ok {
		return audiocore.ErrNotFound
	}
	q := r.URL.Query()
	if len(q["profile"]) > 1 || len(q["t"]) > 1 {
		return audiocore.ErrInvalid
	}
	prof, e := ParseProfile(c, q.Get("profile"))
	if e != nil {
		return audiocore.ErrInvalid
	}
	pr := profileRequest{ref: ref}
	if q.Has("t") {
		if pr.startMS, e = ParseStart(q.Get("t")); e != nil {
			return audiocore.ErrInvalid
		}
		pr.hasT = true
	}
	rangeStart, e := RangeStart(r.Header)
	if e != nil {
		return e
	}
	if pr.m, e = s.app.ResolveMedia(r.Context(), p, ref); e != nil {
		return e
	}
	var plan []Representation
	if pr.src, plan, e = s.PlanFor(r.Context(), ref, pr.m); e != nil {
		return e
	}
	if pr.rep, ok = Find(plan, prof); !ok {
		return ErrProfileUnavailable
	}
	if pr.hasT && pr.rep.Passthrough {
		return audiocore.Problem{Status: 400, Code: "t_requires_transcode"}
	}
	if pr.hasT && pr.startMS >= pr.src.DurationMS {
		return audiocore.Problem{Status: 400, Code: "start_out_of_range"}
	}
	h := w.Header()
	h.Set(HeaderProfile, pr.rep.Profile)
	h.Set(HeaderMediaRevision, pr.m.Digest)
	h.Set(HeaderDuration, strconv.FormatInt(pr.src.DurationMS, 10))
	if pr.rep.Passthrough {
		return s.ServeSource(w, r, p, ref, pr.m)
	}
	key := s.Key(pr.src, pr.rep)
	if _, cached := s.Cache.Peek(key); cached && pr.startMS == 0 {
		if pr.hasT {
			h.Set(HeaderStart, "0.000") // t=0 is the cached file itself
		}
		e := s.ServeEntry(w, r, p, ref, pr.m.Digest, key)
		if !EntryGone(e) {
			return e
		}
		// Evicted or damaged after the lookup (nothing was written yet):
		// continue as uncached.
	}
	if r.Method == http.MethodHead {
		// HEAD reports what a GET would answer and never starts work.
		if !s.Enabled() {
			return ErrProfileUnavailable
		}
		if code, ok := s.rememberedFailure(key); ok {
			return audiocore.Problem{Status: 409, Code: code}
		}
		_, cached := s.Cache.Peek(key)
		if !pr.hasT && rangeStart > 0 || !s.liveFor(ref.Kind) || pr.rep.Encoder.LiveMuxer == "" {
			h.Set("Retry-After", "5")
			return errPending
		}
		liveHeaders(h, pr, cached)
		w.WriteHeader(200)
		return nil
	}
	// Uncached (or a time offset): start background completion either way.
	if _, _, e = s.Ensure(r.Context(), ref, p.AccountID, pr.m, pr.src, pr.rep, PriorityFill, false); e != nil {
		var prob audiocore.Problem
		if errors.As(e, &prob) && (prob.Status == 429 || prob.Status == 503) {
			return errLimit // queue full or shutting down: retry shortly
		}
		return e
	}
	_, cached := s.Cache.Peek(key)
	if !pr.hasT && rangeStart > 0 || !s.liveFor(ref.Kind) || pr.rep.Encoder.LiveMuxer == "" {
		h.Set("Retry-After", "5")
		return errPending
	}
	return s.serveLive(w, r, p, pr, key, cached)
}

// ServeSource serves the stored file unchanged through core's ranged
// transport (strong ETag = source digest).
func (s *Service) ServeSource(w http.ResponseWriter, r *http.Request, p audiocore.Principal, ref audiocore.MediaRef, m audiocore.MediaFile) error {
	unavailable := audiocore.Problem{Status: 409, Code: "media_unavailable"}
	return s.app.ServeAudio(w, r, p, func(ctx context.Context) (audiocore.Stream, error) {
		now, e := s.app.ResolveMedia(ctx, p, ref)
		if e != nil {
			return audiocore.Stream{}, e
		}
		if now.Digest != m.Digest {
			return audiocore.Stream{}, audiocore.Problem{Status: 409, Code: "media_revision_changed"}
		}
		info := SourceInfo{Codec: now.Codec, Container: containerFromCodec(now.Codec)}
		if a, ok := s.cachedInfo(now.Digest); ok {
			info = a
		}
		return audiocore.Stream{Root: now.Root, Path: now.RelPath, Digest: now.Digest, Codec: now.Codec, Size: now.Size, MTimeNS: now.MTimeNS,
			Header: map[string]string{HeaderState: "cached", "Content-Type": sourceMIME(info)}, RootFailed: unavailable, OpenFailed: audiocore.Problem{Status: 409, Code: "media_revision_changed"}}, nil
	})
}

func (s *Service) cachedInfo(digest string) (SourceInfo, bool) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	i, ok := s.probes[digest]
	return i, ok
}

// ServeEntry serves a published cache entry with byte ranges, a strong ETag
// (the entry's SHA-256) and If-Range, after rechecking the grant and that
// the source digest is unchanged. The entry cannot be evicted while served.
func (s *Service) ServeEntry(w http.ResponseWriter, r *http.Request, p audiocore.Principal, ref audiocore.MediaRef, sourceDigest, key string) error {
	return s.ServeDownload(w, r, p, ref, sourceDigest, key, "", 0)
}

// ServeDownload checks any published manifest against the exact entry held
// for the response. Another replica may have produced different bytes.
func (s *Service) ServeDownload(w http.ResponseWriter, r *http.Request, p audiocore.Principal, ref audiocore.MediaRef, sourceDigest, key, sha string, size int64) error {
	gone := audiocore.Problem{Status: 409, Code: "representation_evicted"}
	var corrupt = audiocore.Problem{Status: 409, Code: "representation_unavailable"}
	e := s.app.ServeAudio(w, r, p, func(ctx context.Context) (audiocore.Stream, error) {
		now, e := s.app.ResolveMedia(ctx, p, ref)
		if e != nil {
			return audiocore.Stream{}, e
		}
		if now.Digest != sourceDigest {
			return audiocore.Stream{}, audiocore.Problem{Status: 409, Code: "media_revision_changed"}
		}
		ent, release, ok := s.Cache.Acquire(key)
		if !ok {
			return audiocore.Stream{}, gone
		}
		if sha != "" && (ent.SHA256 != sha || ent.Size != size) {
			release()
			return audiocore.Stream{}, audiocore.Problem{Status: 409, Code: "media_revision_changed"}
		}
		return audiocore.Stream{Root: s.Cache.ObjectsDir(), Path: ent.RelPath(), Digest: ent.SHA256, Size: ent.Size, MTimeNS: ent.MTimeNS(),
			Header: map[string]string{HeaderState: "cached", "Content-Type": ent.MIME}, RootFailed: gone, OpenFailed: corrupt, Release: release}, nil
	})
	if errors.Is(e, corrupt) {
		s.Cache.Remove(key)
		s.counter("cache_corrupt")
	}
	return e
}

// liveFirstByte bounds how long a live encode may take to produce output.
var liveFirstByte = 20 * time.Second

func (s *Service) serveLive(w http.ResponseWriter, r *http.Request, p audiocore.Principal, pr profileRequest, key string, cached bool) error {
	select {
	case s.live <- struct{}{}:
	default:
		s.counter("live_refused")
		return errLimit
	}
	s.mu.Lock()
	s.liveN++
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.liveN--
		s.mu.Unlock()
		<-s.live
	}()
	ctx, done, e := s.app.AdmitStream(w, r, p, func(ctx context.Context) (func(), error) {
		now, e := s.app.ResolveMedia(ctx, p, pr.ref)
		if e != nil {
			return nil, e
		}
		if now.Digest != pr.m.Digest {
			return nil, audiocore.Problem{Status: 409, Code: "media_revision_changed"}
		}
		return nil, nil
	})
	if e != nil {
		return e
	}
	defer done()
	h := w.Header()
	liveHeaders(h, pr, cached)
	f, verify, e := s.app.OpenMediaDeferred(ctx, pr.m)
	if e != nil {
		return audiocore.Problem{Status: 409, Code: "media_revision_changed"}
	}
	defer f.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var badSource atomic.Bool
	verified := make(chan struct{})
	go func() {
		defer close(verified)
		if verify(ctx) != nil && ctx.Err() == nil {
			badSource.Store(true)
			cancel()
		}
	}()
	// Runs before f.Close: the verifier reads f until cancelled.
	defer func() {
		cancel()
		<-verified
	}()
	rd, wr := io.Pipe()
	req := EncodeRequest{Src: f, Info: pr.src, Rep: pr.rep, StartMS: pr.startMS, Timeout: s.jobTimeout(pr.src.DurationMS - pr.startMS)}
	encDone := make(chan error, 1)
	go func() {
		e := s.run.Live(ctx, req, wr)
		if e == nil {
			e = io.EOF
		}
		wr.CloseWithError(e)
		encDone <- e
	}()
	defer func() {
		cancel()
		rd.Close()
		<-encDone
	}()
	// Hold the status line until a full buffer (or the whole output) is
	// encoded: a source that fails to decode early, or a short one that
	// fails at all, gets a problem response instead of a 200 that breaks.
	first := time.AfterFunc(liveFirstByte, cancel)
	buf := make([]byte, 32<<10)
	n, e := io.ReadFull(rd, buf)
	first.Stop()
	if errors.Is(e, io.ErrUnexpectedEOF) {
		e = io.EOF
	}
	if n == 0 || e != nil && !errors.Is(e, io.EOF) || errors.Is(e, io.EOF) && badSource.Load() {
		switch {
		case badSource.Load():
			return audiocore.Problem{Status: 409, Code: "media_revision_changed"}
		case r.Context().Err() != nil || ctx.Err() != nil && errors.Is(e, context.Canceled):
			return audiocore.Problem{Status: 403, Code: "stream_ended"}
		}
		// The encoder refused or failed before anything was sent: a
		// predictable refusal is a problem code, never a 500.
		s.counter("live_failed")
		code := "encode_failed"
		if errCode(e) == "output_verification_failed" {
			code = "output_verification_failed"
		}
		return audiocore.Problem{Status: 409, Code: code}
	}
	s.counter("live_started")
	h.Set("Trailer", HeaderReadyFinal)
	w.WriteHeader(200)
	out := s.app.StreamWriter(ctx, w)
	flush := http.NewResponseController(w)
	for {
		if _, we := out.Write(buf[:n]); we != nil {
			panic(http.ErrAbortHandler) // client gone or revoked: drop the connection
		}
		_ = flush.Flush()
		if e != nil {
			break
		}
		n, e = rd.Read(buf)
		if n == 0 && e == nil {
			continue
		}
	}
	if !errors.Is(e, io.EOF) || badSource.Load() || ctx.Err() != nil {
		// Truncated output must never look complete: abort the connection so
		// the client sees a transport error, not a clean end of body.
		s.counter("live_aborted")
		panic(http.ErrAbortHandler)
	}
	final := "pending"
	if _, ok := s.Cache.Peek(key); ok {
		final = "ready"
	}
	h.Set(HeaderReadyFinal, final)
	return nil
}

func liveHeaders(h http.Header, pr profileRequest, cached bool) {
	h.Set(HeaderState, "streaming")
	h.Set(HeaderReady, strconv.FormatBool(cached))
	h.Set(HeaderStart, strconv.FormatFloat(float64(pr.startMS)/1000, 'f', 3, 64))
	h.Set("Content-Type", pr.rep.Encoder.LiveMIME)
	h.Set("Accept-Ranges", "none")
	h.Set("Cache-Control", "no-store")
}

// AudioPath is the audio route of a playable item.
func AudioPath(ref audiocore.MediaRef) string {
	switch ref.Kind {
	case audiocore.KindMusic:
		return "/v1/music/tracks/" + ref.ID + "/audio"
	case audiocore.KindPodcast:
		return "/v1/episodes/" + ref.ID + "/audio"
	}
	return "/v1/tracks/" + ref.ID + "/audio"
}

// ItemRepresentations is the representations list of one playable file.
type ItemRepresentations struct {
	Kind            string           `json:"kind"`
	ID              string           `json:"id"`
	MediaRevision   string           `json:"media_revision"`
	EditionID       string           `json:"edition_id,omitempty"` // podcast episodes only
	DurationMS      int64            `json:"duration_ms"`
	Source          SourceView       `json:"source"`
	LiveStreaming   bool             `json:"live_streaming"`
	Representations []Representation `json:"representations"`
}

// SourceView describes the stored file.
type SourceView struct {
	Codec      string `json:"codec"`
	Container  string `json:"container"`
	BitRate    int64  `json:"bitrate"`
	SampleRate int    `json:"sample_rate"`
	Channels   int    `json:"channels"`
	Lossless   bool   `json:"lossless"`
}

// Representations lists what a resolved item offers, with exact sizes and
// digests for cached entries.
func (s *Service) Representations(ctx context.Context, p audiocore.Principal, ref audiocore.MediaRef) (ItemRepresentations, error) {
	m, e := s.app.ResolveMedia(ctx, p, ref)
	if e != nil {
		return ItemRepresentations{}, e
	}
	src, plan, e := s.PlanFor(ctx, ref, m)
	if e != nil {
		return ItemRepresentations{}, e
	}
	out := ItemRepresentations{Kind: ref.Kind, ID: ref.ID, MediaRevision: m.Digest, EditionID: m.EditionID, DurationMS: src.DurationMS,
		Source:        SourceView{Codec: src.Codec, Container: src.Container, BitRate: src.BitRate, SampleRate: src.SampleRate, Channels: src.Channels, Lossless: src.Lossless()},
		LiveStreaming: s.liveFor(ref.Kind)}
	for i := range plan {
		plan[i].URL = AudioPath(ref) + "?profile=" + plan[i].Profile
		if plan[i].Passthrough {
			continue
		}
		if ent, ok := s.Cache.Peek(s.Key(src, plan[i])); ok {
			size, sum := ent.Size, ent.SHA256
			plan[i].ExactBytes, plan[i].SHA256, plan[i].Ready = &size, &sum, true
		}
	}
	out.Representations = plan
	return out, nil
}

func (s *Service) liveFor(kind string) bool {
	return s.liveStreaming() && s.Cache.Policies().For(kind).Mode == "on_demand"
}

// liveStreaming reports whether uncached profiles and ?t= stream live.
func (s *Service) liveStreaming() bool {
	return s.Enabled() && !s.S.UncachedOriginalOnly && s.enc != nil && s.enc.LiveMuxer != ""
}

// Capabilities describes the service for GET /v1/me; ok is false when only
// originals are served.
func (s *Service) Capabilities() (audiocore.Transcoding, bool) {
	if !s.Enabled() || s.enc == nil {
		return audiocore.Transcoding{}, false
	}
	t := audiocore.Transcoding{LossyCodec: s.enc.ID, Profiles: map[string][]string{}}
	if s.lossless != nil {
		t.LosslessCodec = s.lossless.ID
	}
	policies := s.Cache.Policies()
	for _, k := range []string{audiocore.KindAudiobook, audiocore.KindPodcast, audiocore.KindMusic} {
		c, _ := ClassOf(k)
		policy := policies.For(k)
		t.Profiles[k] = []string{Original}
		if policy.Mode != "original" {
			for _, name := range Profiles(c)[1:] {
				if slices.Contains(policy.Profiles, name) {
					t.Profiles[k] = append(t.Profiles[k], name)
				}
			}
			t.LiveStreaming = t.LiveStreaming || policy.Mode == "on_demand" && s.liveStreaming()
		}
	}
	return t, true
}
