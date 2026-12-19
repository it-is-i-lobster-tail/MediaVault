package playback

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbackdb"
)

// Lifetimes and intervals fixed by the design.
const (
	// IdleTimeout ends a play session without activity (an authenticated
	// request about it, or a media request within MediaKeepAlive of one).
	// A long pause counts as idle.
	IdleTimeout = 30 * time.Minute
	// MaxSessionAge ends every play session this long after creation. The
	// signed URLs are issued once, at create, and expire then.
	MaxSessionAge = 24 * time.Hour
	// MediaKeepAlive bounds how long media requests alone keep a session
	// alive: they count as activity only until this long after the last
	// authenticated request about the session (create, progress, get), so
	// with IdleTimeout on top a session fed only media requests stays
	// resolvable for 2 h 30 min after the last authenticated request.
	MediaKeepAlive = 2 * time.Hour
	// ProgressInterval is the shortest gap between two progress writes of
	// one play session with an unchanged state.
	ProgressInterval = 5 * time.Second
	// PrepareWait is how long a request waits for background preparation
	// (a keyframe index, embedded subtitles) before answering ErrPreparing.
	PrepareWait = 10 * time.Second
	// touchInterval throttles last_seen_at and last_api_at writes.
	touchInterval = time.Minute
	// endedRetention keeps ended rows so a late request is told the
	// session ended rather than that it never existed.
	endedRetention = 24 * time.Hour
	// cleanupTimeout bounds worker job deletions after a session ends.
	cleanupTimeout = 10 * time.Second
)

// PathPrefix starts every signed media URL:
// PathPrefix + play_session_id + "/" + token + "/" + resource.
const PathPrefix = "/api/v1/play/"

// Play session states. A session is playing or paused while live; it ends
// stopped (an explicit stop) or ended (anything else: idle, age, a new
// session on the device, sign-out).
const (
	StatePlaying = "playing"
	StatePaused  = "paused"
	StateStopped = "stopped"
	StateEnded   = "ended"
)

// Worker is the part of the media worker client playback uses.
// *worker.Client implements it.
type Worker interface {
	Keyframes(ctx context.Context, req worker.KeyframesRequest) (*worker.KeyframesResult, error)
	Subtitle(ctx context.Context, req worker.SubtitleRequest) (*worker.SubtitleResult, error)
	Subtitles(ctx context.Context, req worker.SubtitlesRequest) (*worker.SubtitlesResult, error)
	SubtitleImage(ctx context.Context, req worker.SubtitleImageRequest) (*worker.SubtitleImage, error)
	HLSCreate(ctx context.Context, id string, req worker.HLSJobRequest) (*worker.HLSJobInfo, error)
	HLSInit(ctx context.Context, id string) ([]byte, error)
	HLSSegment(ctx context.Context, id string, n int) (io.ReadCloser, int64, error)
	HLSDelete(ctx context.Context, id string) error
	// HLSStatus is read for an encoded download's progress
	// (encoded_segments).
	HLSStatus(ctx context.Context, id string) (*worker.HLSJobStatus, error)
	// Health is read when a transcode session is created, for the
	// encoder offer (see encoderOffer).
	Health(ctx context.Context) (*worker.HealthInfo, error)
}

var _ Worker = (*worker.Client)(nil)

// Deps is everything a Service needs.
type Deps struct {
	DB      *sql.DB
	Access  *access.Service
	Library *library.Store
	Worker  Worker
	Signer  *Signer
	// Roots maps a media root name to its absolute directory.
	Roots map[string]string
	// DataDir is MediaVault's data directory; converted subtitles are cached
	// below it. Empty disables the cache.
	DataDir string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// NewID mints play session and job ids; nil means db.NewID.
	NewID func() string
	// PrepareWait overrides PrepareWait (tests); 0 means PrepareWait.
	PrepareWait time.Duration
	// HealthTimeout overrides HealthTimeout (tests); 0 means HealthTimeout.
	HealthTimeout time.Duration
	// Downloads are the download settings; the zero value turns
	// downloads off.
	Downloads DownloadSettings
	Logger    *slog.Logger
}

// Service manages play sessions. Safe for concurrent use. Close it at
// shutdown: background work runs under its own lifetime.
type Service struct {
	db          *sql.DB
	q           *playbackdb.Queries
	access      *access.Service
	lib         *library.Store
	w           Worker
	signer      *Signer
	roots       map[string]string
	dataDir     string
	now         func() time.Time
	newID       func() string
	prepareWait time.Duration
	healthWait  time.Duration
	log         *slog.Logger

	// bg is the service's lifetime: background work (keyframe indexes,
	// subtitle conversions, worker job cleanup) runs under it, never under
	// a request's context.
	bg       context.Context
	bgCancel context.CancelFunc
	bgWG     sync.WaitGroup

	hookMu    sync.RWMutex
	playHooks []func(PlaybackEvent)
	udHooks   []func(UserDataEvent)
	dlHooks   []func(DownloadEvent)

	dl DownloadSettings
	// prepareFlights runs each preparing grant's preparation once at a
	// time; dlPrepRetry holds when a failed one may be tried again.
	prepareFlights flightGroup[struct{}]
	dlPrepMu       sync.Mutex
	dlPrepRetry    map[string]time.Time
	// dlSweepAfter is where the sweep's next batch of file checks starts.
	dlSweepMu    sync.Mutex
	dlSweepAfter string
	// dlWorkerDownSince (unix ms) is when download work first found the
	// worker unavailable since its last success; 0 when it has not.
	dlWorkerDownSince atomic.Int64
	// dlEncoded is each encoded grant's count of leading segments known to
	// have been encoded (served, or held by the worker), for
	// encoded_segments. In memory only: after a restart it is rebuilt from
	// what the worker holds and what is fetched next.
	dlEncMu   sync.Mutex
	dlEncoded map[string]encodedCount

	// sessLocks serialise progress and stop per play session (striped),
	// so "count the play once per session" holds under concurrent reports.
	// They guard database work only, never a worker call.
	sessLocks [64]sync.Mutex

	keyframeFlights flightGroup[library.KeyframeIndex]
	subtitleFlights flightGroup[map[int][]byte]
	imageFlights    flightGroup[struct{}]
	healthFlights   flightGroup[worker.HealthInfo]
	encCache        encoderCache
	// gpuMu serialises, in this process, the count of live nvenc
	// sessions and the insert of a session pinned to nvenc (Create), so
	// concurrent creates cannot promise the GPU pool more sessions than
	// it has. It is never held across a worker call.
	gpuMu sync.Mutex

	segMu    sync.Mutex
	segCache map[segKey]Segments

	// failures remembers renditions the worker refused as broken (see
	// withJob).
	failMu   sync.Mutex
	failures map[failureKey]failureEntry
	// copyRefusedLogged holds the renditions whose late copy refusal (the
	// playlist already served) was logged, so it is logged once per
	// session; guarded by failMu, emptied with the session's failures.
	copyRefusedLogged map[failureKey]bool
	// subtitleFailures remembers embedded subtitle tracks the worker
	// failed or left out, so a request for one does not start another
	// whole-file conversion (see rememberSubtitleFailures); guarded by
	// failMu.
	subtitleFailures map[subtitleFailureKey]subtitleFailureEntry
}

type segKey struct {
	mediaFileID  string
	stream       int
	size, mtime  int64
	planDuration int64
}

const segCacheMax = 256

// New returns a Service.
func New(d Deps) (*Service, error) {
	if d.DB == nil || d.Access == nil || d.Library == nil || d.Worker == nil || d.Signer == nil {
		return nil, errors.New("playback: database, access, library, worker and signer are required")
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.NewID == nil {
		d.NewID = db.NewID
	}
	if d.PrepareWait <= 0 {
		d.PrepareWait = PrepareWait
	}
	if d.HealthTimeout <= 0 {
		d.HealthTimeout = HealthTimeout
	}
	if d.Logger == nil {
		d.Logger = logging.Discard()
	}
	roots := make(map[string]string, len(d.Roots))
	for k, v := range d.Roots {
		roots[k] = v
	}
	bg, cancel := context.WithCancel(context.Background())
	return &Service{
		db: d.DB, q: playbackdb.New(d.DB), access: d.Access, lib: d.Library, w: d.Worker, signer: d.Signer,
		roots: roots, dataDir: d.DataDir, now: d.Now, newID: d.NewID, prepareWait: d.PrepareWait, healthWait: d.HealthTimeout, log: d.Logger,
		bg: bg, bgCancel: cancel,
		segCache: map[segKey]Segments{}, failures: map[failureKey]failureEntry{}, copyRefusedLogged: map[failureKey]bool{},
		subtitleFailures: map[subtitleFailureKey]subtitleFailureEntry{},
		dl:               d.Downloads.withDefaults(), dlPrepRetry: map[string]time.Time{}, dlEncoded: map[string]encodedCount{},
	}, nil
}

// Close cancels background work and waits for it until ctx ends.
func (s *Service) Close(ctx context.Context) error {
	s.bgCancel()
	done := make(chan struct{})
	go func() { s.bgWG.Wait(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// background runs fn under the service's lifetime, bounded by timeout.
func (s *Service) background(timeout time.Duration, fn func(ctx context.Context)) {
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		ctx, cancel := context.WithTimeout(s.bg, timeout)
		defer cancel()
		fn(ctx)
	}()
}

// ---------------------------------------------------------------- hooks

// Playback event types.
const (
	EventStarted  = "playback.started"
	EventProgress = "playback.progress"
	EventStopped  = "playback.stopped"
)

// PlaybackEvent reports a play session starting, progressing or stopping.
type PlaybackEvent struct {
	Type          string // EventStarted, EventProgress or EventStopped
	UserID        string
	PlaySessionID string
	DeviceID      string
	ItemID        string
	// PositionMs is in the media file (see Session.PositionMs).
	PositionMs int64
	// State is StatePlaying or StatePaused while live, StateStopped or
	// StateEnded on EventStopped.
	State string
}

// UserDataEvent reports a user's data on an item changing.
type UserDataEvent struct {
	UserID   string
	ItemID   string
	UserData library.UserData
}

// OnPlayback registers fn, called synchronously after the change is
// committed. fn must not block for long.
func (s *Service) OnPlayback(fn func(PlaybackEvent)) {
	s.hookMu.Lock()
	s.playHooks = append(s.playHooks, fn)
	s.hookMu.Unlock()
}

// OnUserDataChanged registers fn, called synchronously after a progress
// write is committed. fn must not block for long.
func (s *Service) OnUserDataChanged(fn func(UserDataEvent)) {
	s.hookMu.Lock()
	s.udHooks = append(s.udHooks, fn)
	s.hookMu.Unlock()
}

func (s *Service) firePlayback(e PlaybackEvent) {
	s.hookMu.RLock()
	hooks := append([]func(PlaybackEvent){}, s.playHooks...)
	s.hookMu.RUnlock()
	for _, h := range hooks {
		h(e)
	}
}

func (s *Service) fireUserData(e UserDataEvent) {
	s.hookMu.RLock()
	hooks := append([]func(UserDataEvent){}, s.udHooks...)
	s.hookMu.RUnlock()
	for _, h := range hooks {
		h(e)
	}
}

// ---------------------------------------------------------------- types

// Session is a play session row.
type Session struct {
	ID            string
	UserID        string
	AuthSessionID string
	DeviceID      string
	ItemID        string
	MediaFileID   string
	Mode          string
	// AudioStream is the selected source audio stream; nil for none.
	AudioStream  *int
	Capabilities Capabilities
	Plan         Plan
	// PositionMs is the last stored position in the media file (for a
	// multi-part item, relative to this part's start).
	PositionMs int64
	State      string
	CreatedAt  int64
	LastSeenAt int64
	LastAPIAt  int64
	EndedAt    *int64
	// MasterServed is set once the multivariant playlist has been served;
	// from then on the plan does not change.
	MasterServed bool

	// scope lets media handlers reuse the access set checked for this request.
	scope access.Set
	// download marks a download grant resolved for its signed URLs (see
	// ResolveDownload): the media methods then read and check the grant
	// rather than a play session. State is then the grant's state.
	download bool
}

// View is a play session as the client sees it.
type View struct {
	Session
	// URL is the signed entry point (a path to append to the server's
	// base URL): .../file in direct mode, .../hls/master.m3u8 in HLS mode.
	// Empty once the session has ended.
	URL string
	// ExpiresAt is when the signed URLs stop working (unix ms, whole
	// seconds): MaxSessionAge after creation. 0 once ended.
	ExpiresAt int64
	// DurationMs is the media file's duration.
	DurationMs int64
	// ResumePositionMs is where the client should start in this file.
	ResumePositionMs int64
	Video            VideoTrack
	AudioTracks      []AudioTrack
	SubtitleTracks   []SubtitleTrack
	Chapters         []ChapterPlan
	// NextItemID is the next episode, if any.
	NextItemID string
}

// VideoTrack describes the delivered video.
type VideoTrack struct {
	Codec     string
	Profile   string
	Width     int
	Height    int
	HDR       string
	FrameRate float64
	BitRate   int64
	BitDepth  int
	// Delivery is DeliveryCopy or DeliveryTranscode.
	Delivery string
	// Encoder is a transcode's encoder (EncoderSoftware or EncoderNVENC),
	// empty for a copy.
	Encoder string
	// SourceCodec, SourceWidth and SourceHeight describe the source stream.
	SourceCodec  string
	SourceWidth  int
	SourceHeight int
	// Variants is the ladder of transcoded video, highest first; empty for
	// a copy. Codec, Width, Height, FrameRate and BitRate above are the top
	// rung's.
	Variants []VideoVariant
}

// AudioTrack is one audio track of a play session.
type AudioTrack struct {
	Stream   int
	Language string
	Title    string
	// Codec (one of the API's audio codec names, see AudioCodecName),
	// Channels and BitRate describe the audio as delivered.
	Codec    string
	Channels int
	BitRate  int64
	Default  bool
	// Delivery is DeliveryCopy, DeliveryFLAC, DeliveryEAC3 or DeliveryAAC.
	Delivery string
	// Atmos: the delivered track carries Dolby Atmos (AudioPlan.Atmos).
	Atmos    bool
	Selected bool
	// Name is the rendition's NAME in the multivariant playlist.
	Name string
}

// SubtitleTrack is one subtitle track of a play session.
type SubtitleTrack struct {
	Key      string
	Language string
	Title    string
	// Format is one of the API's subtitle formats (see SubtitleFormat).
	Format      string
	Forced      bool
	SDH         bool
	Default     bool
	External    bool
	Deliverable bool
	// Name is the rendition's NAME in the multivariant playlist.
	Name string
	// URL is the signed WebVTT path; empty when not deliverable.
	URL string
	// Image marks a PGS or VobSub track the client draws itself, from
	// ImageURL (the .sup or .sub) and, for VobSub, ImageIndexURL (the .idx).
	Image         bool
	ImageURL      string
	ImageIndexURL string
}

// CreateRequest asks for a play session.
type CreateRequest struct {
	ItemID string
	// MediaFileID picks a version or part; empty picks the first version
	// and, in it, the part that holds the item's resume position.
	MediaFileID string
	// AudioStream is the source audio stream index; nil picks the default.
	AudioStream *int
	// Prefer is PreferAuto (or empty), PreferDirect or PreferHLS.
	Prefer string
	// StartPositionMs overrides the resume position (in the played file).
	StartPositionMs *int64
	Capabilities    Capabilities
}

// ProgressReport is one progress report from the client.
type ProgressReport struct {
	// PositionMs is in the played file.
	PositionMs int64
	State      string // StatePlaying or StatePaused
}

// libErr maps library errors onto playback's.
func libErr(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, library.ErrNotFound):
		return fmt.Errorf("%w: %w", ErrNotFound, err)
	case errors.Is(err, library.ErrInvalid):
		var ie *library.InvalidError
		if errors.As(err, &ie) {
			return invalid(ie.Msg)
		}
		return invalid("invalid input")
	}
	return err
}

func playableKind(kind string) bool {
	switch kind {
	case library.ItemMovie, library.ItemEpisode, library.ItemVideo, library.ItemExtra:
		return true
	}
	return false
}

// ---------------------------------------------------------------- create

// Create starts a play session for the caller's device. The item must be
// visible to the caller (else ErrNotFound). The device's previous play
// session, if any, ends. In HLS mode a file without a keyframe index gets
// one built in the background; if it is not ready within the prepare wait
// Create returns ErrPreparing and the client asks again.
func (s *Service) Create(ctx context.Context, p auth.Principal, req CreateRequest) (View, error) {
	if p.UserID == "" || p.DeviceID == "" || p.SessionID == "" {
		return View{}, ErrNotFound
	}
	if err := req.Capabilities.Validate(); err != nil {
		return View{}, err
	}
	a, err := s.access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return View{}, err
	}
	item, err := s.lib.GetItem(ctx, a, req.ItemID)
	if err != nil {
		return View{}, libErr(err)
	}
	if !playableKind(item.Kind) {
		return View{}, invalid("the item is not playable")
	}
	parts, idx, err := pickPart(item, req.MediaFileID)
	if err != nil {
		return View{}, err
	}
	durs := partDurations(parts)
	itemDur := int64(0)
	for _, d := range durs {
		if d <= 0 {
			itemDur = 0
			break
		}
		itemDur += d
	}
	resumeItem := item.UserData.PositionMs
	if req.MediaFileID == "" {
		idx = partAt(durs, resumeItem)
	}
	part := parts[idx]
	if part.Missing {
		return View{}, fmt.Errorf("%w: media file is missing", ErrNotFound)
	}
	offset := int64(0)
	for _, d := range durs[:idx] {
		offset += max(d, 0)
	}

	loc, err := s.lib.GetMediaFile(ctx, a, part.MediaFileID)
	if err != nil {
		return View{}, libErr(err)
	}
	if len(part.Probe) == 0 {
		return View{}, unsupported(ReasonNotProbed, "the media file has not been probed")
	}
	var probe worker.ProbeResult
	if err := json.Unmarshal(part.Probe, &probe); err != nil {
		return View{}, fmt.Errorf("playback: media file %s: stored probe: %w", part.MediaFileID, err)
	}
	opts := Options{AudioStream: req.AudioStream, Prefer: req.Prefer}
	plan, err := Decide(&probe, req.Capabilities, opts)
	if err != nil {
		return View{}, err
	}
	gpuSlots := 0
	if plan.Transcoded() {
		// Only a transcode asks the worker what it offers, so copy and
		// direct sessions never wait on a health call. Decide is pure and
		// cheap: deciding again with the offer is the same plan with the
		// session's encoder in it.
		ch := s.encoderOffer(ctx, part.MediaFileID, p.DeviceID)
		opts.Encoders, gpuSlots = ch.offer, ch.slots
		if plan, err = Decide(&probe, req.Capabilities, opts); err != nil {
			return View{}, err
		}
	}
	if plan.DurationMs <= 0 && part.DurationMs != nil {
		plan.DurationMs = *part.DurationMs
	}
	if len(parts) == 1 {
		itemDur = plan.DurationMs
	}
	plan.Part = PartPlan{Index: idx, Count: len(parts), OffsetMs: offset, ItemDurationMs: itemDur}
	if idx+1 < len(parts) {
		plan.Part.NextMediaFileID = parts[idx+1].MediaFileID
	}
	ext := make([]ExternalSubtitle, 0, len(part.Subtitles))
	for _, x := range part.Subtitles {
		ext = append(ext, ExternalSubtitle{ID: x.ID, Format: x.Format, Language: x.Language, Title: x.Title, Forced: x.Forced, SDH: x.SDH, Default: x.Default})
	}
	plan.Subtitles = SubtitleTracks(&probe, ext)
	if plan.Mode == ModeHLS {
		// The segment plan is needed now so a file that cannot be
		// segmented fails here rather than at the first playlist.
		if _, err := s.segments(ctx, loc, plan); err != nil {
			return View{}, err
		}
		plan.Jobs = map[string]string{}
		if plan.Transcoded() {
			for _, vv := range plan.Variants {
				plan.Jobs[vv.Name] = s.newID()
			}
		} else {
			plan.Jobs[VideoRendition] = s.newID()
		}
		for _, ap := range plan.Audio {
			plan.Jobs[AudioRendition(ap.Stream)] = s.newID()
		}
	}

	// The resume position is the item's. A single file resumes there
	// (clamped to its duration); a part only if the position falls within
	// it.
	resume := int64(0)
	switch r := resumeItem - offset; {
	case len(parts) == 1 && plan.DurationMs > 0:
		resume = min(resumeItem, plan.DurationMs)
	case len(parts) == 1:
		resume = resumeItem
	case r >= 0 && (plan.DurationMs <= 0 || r < plan.DurationMs):
		resume = r
	}
	if req.StartPositionMs != nil {
		// The API refuses a negative start; a direct caller gets the start.
		if resume, err = boundPosition(max(*req.StartPositionMs, 0), plan.DurationMs); err != nil {
			return View{}, invalid("start_position_ms must not exceed 48 hours when the duration is unknown")
		}
	}
	unlockGPU := func() {}
	if IsHardwareEncoder(plan.Encoder()) {
		// The count encoderOffer made and the insert below are not one
		// transaction (the health call came between and must not hold
		// one), so a create pinned to nvenc counts again, and inserts,
		// under gpuMu: creates in this process cannot together exceed
		// the pool. The plan stays as decided but for the encoder, the
		// one field the offer chose.
		s.gpuMu.Lock()
		var once sync.Once
		unlockGPU = func() { once.Do(s.gpuMu.Unlock) }
		defer unlockGPU()
		live, err := s.liveGPU(ctx, p.DeviceID)
		if err != nil || live >= gpuSlots {
			if err != nil {
				s.log.WarnContext(ctx, "playback: count NVENC play sessions; the new one uses software", "error", err)
			}
			plan.Video.Encoder = EncoderSoftware
		}
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return View{}, fmt.Errorf("playback: encode plan: %w", err)
	}
	capsJSON, err := json.Marshal(req.Capabilities)
	if err != nil {
		return View{}, fmt.Errorf("playback: encode capabilities: %w", err)
	}
	nowMs := s.now().UnixMilli()
	sess := Session{
		ID: s.newID(), scope: a, UserID: p.UserID, AuthSessionID: p.SessionID, DeviceID: p.DeviceID,
		ItemID: item.ID, MediaFileID: part.MediaFileID, Mode: plan.Mode, Capabilities: req.Capabilities,
		Plan: plan, PositionMs: resume, State: StatePlaying, CreatedAt: nowMs, LastSeenAt: nowMs, LastAPIAt: nowMs,
	}
	audio := sql.NullInt64{}
	if plan.SelectedAudio >= 0 {
		sel := plan.SelectedAudio
		sess.AudioStream = &sel
		audio = sql.NullInt64{Int64: int64(sel), Valid: true}
	}

	var ended []endedSession
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		rows, err := q.EndDevicePlaySessions(ctx, playbackdb.EndDevicePlaySessionsParams{Now: nullMs(nowMs), DeviceID: p.DeviceID})
		if err != nil {
			return err
		}
		for _, r := range rows {
			ended = append(ended, endedFromRow(r.ID, r.UserID, r.DeviceID, r.ItemID, r.PositionMs, r.Plan, StateEnded))
		}
		return q.InsertPlaySession(ctx, playbackdb.InsertPlaySessionParams{
			ID: sess.ID, UserID: sess.UserID, SessionID: sess.AuthSessionID, DeviceID: sess.DeviceID,
			ItemID: sess.ItemID, MediaFileID: sess.MediaFileID, Mode: sess.Mode, AudioStream: audio,
			Capabilities: string(capsJSON), Plan: string(planJSON), PositionMs: resume, Now: nowMs,
		})
	})
	unlockGPU()
	if err != nil {
		if db.IsForeignKeyViolation(err) {
			// The auth session or device vanished under us (signed out).
			return View{}, fmt.Errorf("%w: auth session ended", ErrNotFound)
		}
		return View{}, fmt.Errorf("playback: create play session: %w", err)
	}
	s.finishEnded(ended)
	s.prefetchSubtitles(loc, plan)
	s.firePlayback(PlaybackEvent{Type: EventStarted, UserID: sess.UserID, PlaySessionID: sess.ID, DeviceID: sess.DeviceID, ItemID: sess.ItemID, PositionMs: resume, State: StatePlaying})
	return s.view(sess, item), nil
}

// pickPart finds the version holding the requested media file and the
// file's index in it, or, with no media file asked for, the first version
// whose first part is present (index 0; Create then picks the part that
// holds the resume position).
func pickPart(item library.ItemDetail, mediaFileID string) ([]library.MediaPart, int, error) {
	for _, v := range item.Versions {
		for i, pt := range v.Parts {
			if mediaFileID != "" && pt.MediaFileID == mediaFileID {
				if pt.Missing {
					return nil, 0, fmt.Errorf("%w: media file is missing", ErrNotFound)
				}
				return v.Parts, i, nil
			}
		}
		if mediaFileID == "" && len(v.Parts) > 0 && !v.Parts[0].Missing {
			return v.Parts, 0, nil
		}
	}
	return nil, 0, fmt.Errorf("%w: no such media file", ErrNotFound)
}

// partDurations is each part's duration (the stored one, else the probe's),
// 0 when unknown.
func partDurations(parts []library.MediaPart) []int64 {
	out := make([]int64, len(parts))
	for i, pt := range parts {
		if pt.DurationMs != nil && *pt.DurationMs > 0 {
			out[i] = *pt.DurationMs
			continue
		}
		var pr struct {
			DurationMS int64 `json:"duration_ms"`
		}
		if len(pt.Probe) > 0 && json.Unmarshal(pt.Probe, &pr) == nil && pr.DurationMS > 0 {
			out[i] = pr.DurationMS
		}
	}
	return out
}

// partAt is the index of the part that holds item position pos: the first
// whose end lies past it, the last if none does (or a duration is unknown
// before it is reached).
func partAt(durs []int64, pos int64) int {
	end := int64(0)
	for i, d := range durs {
		if d <= 0 {
			return i
		}
		end += d
		if pos < end {
			return i
		}
	}
	return len(durs) - 1
}

// ---------------------------------------------------------------- read

// Get returns one of the caller's live play sessions and counts as
// activity. An ended one is ErrSessionEnded; another user's is
// ErrNotFound.
func (s *Service) Get(ctx context.Context, p auth.Principal, id string) (View, error) {
	sess, item, err := s.loadOwn(ctx, p, id)
	if err != nil {
		return View{}, err
	}
	now := s.now()
	if !s.live(sess, now) {
		return View{}, ErrSessionEnded
	}
	s.touchAPI(ctx, sess, now.UnixMilli())
	return s.view(sess, item), nil
}

// touchAPI records an authenticated request about a live session, at most
// once per touchInterval.
func (s *Service) touchAPI(ctx context.Context, sess Session, nowMs int64) {
	if nowMs-sess.LastAPIAt < touchInterval.Milliseconds() {
		return
	}
	if err := s.touch(ctx, func(q *playbackdb.Queries) error {
		return q.TouchPlaySessionAPI(ctx, playbackdb.TouchPlaySessionAPIParams{Now: nowMs, ID: sess.ID})
	}); err != nil {
		s.log.WarnContext(ctx, "playback: touch play session", "play_session_id", sess.ID, "error", err)
	}
}

// Page is one page of play sessions.
type Page struct {
	Sessions   []View
	NextCursor string // empty on the last page
}

const (
	defaultListLimit = 50
	maxListLimit     = 200
)

type listCursor struct {
	CreatedAt int64  `json:"c"`
	ID        string `json:"i"`
}

// List returns the caller's live play sessions on every device, newest
// first, one page at a time (limit 0 means 50, at most 200). A session
// whose item the caller can no longer see is left out. A cursor that this
// list did not issue is ErrInvalidCursor.
func (s *Service) List(ctx context.Context, p auth.Principal, cursor string, limit int) (Page, error) {
	a, err := s.access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return Page{}, err
	}
	if p.UserID == "" {
		return Page{}, ErrNotFound
	}
	switch {
	case limit < 0:
		return Page{}, invalid("limit must not be negative")
	case limit == 0:
		limit = defaultListLimit
	}
	limit = min(limit, maxListLimit)
	after := listCursor{CreatedAt: 1<<62 - 1}
	if cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(b) > 256 || json.Unmarshal(b, &after) != nil || !db.ValidID(after.ID) {
			return Page{}, ErrInvalidCursor
		}
	}
	nowMs := s.now().UnixMilli()
	libs, titles := a.View.Args()
	rows, err := s.q.ListUserLivePlaySessions(ctx, playbackdb.ListUserLivePlaySessionsParams{Libs: libs, Titles: titles,
		UserID: p.UserID, IdleBefore: nowMs - IdleTimeout.Milliseconds(), CreatedBefore: nowMs - MaxSessionAge.Milliseconds(),
		AfterCreatedAt: after.CreatedAt, AfterID: after.ID, Lim: int64(limit + 1),
	})
	if err != nil {
		return Page{}, fmt.Errorf("playback: list play sessions: %w", err)
	}
	out := Page{Sessions: []View{}}
	if len(rows) > limit {
		last := rows[limit-1]
		b, _ := json.Marshal(listCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		out.NextCursor = base64.RawURLEncoding.EncodeToString(b)
		rows = rows[:limit]
	}
	for _, r := range rows {
		sess, err := sessionFromRow(r)
		if err != nil {
			return Page{}, err
		}
		item, err := s.lib.GetItem(ctx, a, sess.ItemID)
		if errors.Is(err, library.ErrNotFound) {
			continue
		}
		if err != nil {
			return Page{}, fmt.Errorf("playback: list play sessions: %w", err)
		}
		out.Sessions = append(out.Sessions, s.view(sess, item))
	}
	return out, nil
}

// live reports whether a session has not ended and is within its idle and
// age limits (Sweep may not have run yet).
func (s *Service) live(sess Session, now time.Time) bool {
	ms := now.UnixMilli()
	return sess.EndedAt == nil && sess.LastSeenAt >= ms-IdleTimeout.Milliseconds() && sess.CreatedAt >= ms-MaxSessionAge.Milliseconds()
}

func (s *Service) loadOwn(ctx context.Context, p auth.Principal, id string) (Session, library.ItemDetail, error) {
	a, err := s.access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return Session{}, library.ItemDetail{}, err
	}
	if p.UserID == "" || !db.ValidID(id) {
		return Session{}, library.ItemDetail{}, ErrNotFound
	}
	row, err := s.q.GetUserPlaySession(ctx, playbackdb.GetUserPlaySessionParams{ID: id, UserID: p.UserID})
	if errors.Is(err, sql.ErrNoRows) {
		return Session{}, library.ItemDetail{}, ErrNotFound
	}
	if err != nil {
		return Session{}, library.ItemDetail{}, fmt.Errorf("playback: get play session: %w", err)
	}
	sess, err := sessionFromRow(row)
	if err != nil {
		return Session{}, library.ItemDetail{}, err
	}
	item, err := s.lib.GetItem(ctx, a, sess.ItemID)
	if err != nil {
		return Session{}, library.ItemDetail{}, libErr(err)
	}
	return sess, item, nil
}

// urlExpiry is when a session's signed URLs expire: MaxSessionAge after
// creation, in whole seconds (the token carries seconds).
func urlExpiry(createdAtMs int64) time.Time {
	return time.UnixMilli(createdAtMs).Add(MaxSessionAge).Truncate(time.Second)
}

func (s *Service) view(sess Session, item library.ItemDetail) View {
	pl := sess.Plan
	v := View{Session: sess, DurationMs: pl.DurationMs, ResumePositionMs: sess.PositionMs}
	if pl.Part.Count == 0 {
		v.Plan.Part = PartPlan{Count: 1, ItemDurationMs: pl.DurationMs}
	}
	if item.Kind == library.ItemEpisode {
		v.NextItemID = item.NextID
	}
	base := ""
	if sess.EndedAt == nil {
		exp := urlExpiry(sess.CreatedAt)
		v.ExpiresAt = exp.UnixMilli()
		base = PathPrefix + sess.ID + "/" + s.signer.Sign(sess.ID, exp) + "/"
		if sess.Mode == ModeDirect {
			v.URL = base + "file"
		} else {
			v.URL = base + "hls/master.m3u8"
		}
	}
	v.Video, v.AudioTracks, v.SubtitleTracks, v.Chapters = planTracks(pl, base)
	return v
}

// planTracks describes a plan's tracks as delivered, with signed subtitle
// URLs under base (none when base is empty: the session or grant ended).
func planTracks(pl Plan, base string) (VideoTrack, []AudioTrack, []SubtitleTrack, []ChapterPlan) {
	video := VideoTrack{
		Codec: pl.Video.Codec, Profile: pl.Video.Profile, Width: pl.Video.Width, Height: pl.Video.Height,
		HDR: pl.Video.HDR, FrameRate: pl.Video.FrameRate, BitRate: pl.Video.BitRate, BitDepth: pl.Video.BitDepth,
		Delivery: DeliveryCopy, SourceCodec: pl.Video.SourceCodec, SourceWidth: pl.Video.SourceWidth,
		SourceHeight: pl.Video.SourceHeight, Variants: pl.Variants,
	}
	audioTracks, subtitleTracks, chapters := []AudioTrack{}, []SubtitleTrack{}, pl.Chapters
	if pl.Transcoded() {
		video.Delivery, video.Encoder = DeliveryTranscode, pl.Encoder()
	} else if video.SourceCodec == "" {
		// A plan stored before the source fields existed: a copy, so the
		// source is what is delivered.
		video.SourceCodec, video.SourceWidth, video.SourceHeight = pl.Video.Codec, pl.Video.Width, pl.Video.Height
	}
	if chapters == nil {
		chapters = []ChapterPlan{}
	}
	audio := pl.Audio
	if len(audio) > 0 && audio[0].Name == "" {
		audio = append([]AudioPlan(nil), audio...)
		nameAudio(audio)
	}
	subs := pl.Subtitles
	if len(subs) > 0 && subs[0].Name == "" {
		subs = append([]SubtitlePlan(nil), subs...)
		nameSubtitles(subs)
	}
	for _, a := range audio {
		audioTracks = append(audioTracks, AudioTrack{
			Stream: a.Stream, Language: a.Language, Title: a.Title, Codec: AudioCodecName(a.OutCodec), Channels: a.OutChannels,
			BitRate: a.BitRate, Default: a.Default, Delivery: a.Delivery, Atmos: a.Atmos, Selected: a.Selected, Name: a.Name,
		})
	}
	for _, t := range subs {
		st := SubtitleTrack{
			Key: t.Key, Language: t.Language, Title: t.Title, Format: SubtitleFormat(t.Format), Forced: t.Forced,
			SDH: t.SDH, Default: t.Default, External: t.External, Deliverable: t.Deliverable, Name: t.Name,
		}
		if t.Deliverable && base != "" {
			st.URL = base + "subs/" + t.Key + ".vtt"
		}
		if kind := imageKind(t.Format); kind != "" {
			st.Image = true
			if base != "" {
				st.ImageURL = base + "subs/" + t.Key + imageDataExt(kind)
				if kind == worker.SubtitleImageVobSub {
					st.ImageIndexURL = base + "subs/" + t.Key + ".idx"
				}
			}
		}
		subtitleTracks = append(subtitleTracks, st)
	}
	return video, audioTracks, subtitleTracks, chapters
}

// ---------------------------------------------------------------- progress

func (s *Service) sessLock(id string) *sync.Mutex {
	h := fnv.New32a()
	h.Write([]byte(id))
	return &s.sessLocks[h.Sum32()%uint32(len(s.sessLocks))]
}

// itemProgress turns a position in the played file into the item's
// position and duration: for a multi-part item, the earlier parts come
// first.
func itemProgress(p Plan, filePos int64) (pos, dur int64) {
	if p.Part.Count <= 1 {
		return filePos, p.DurationMs
	}
	return p.Part.OffsetMs + filePos, p.Part.ItemDurationMs
}

// Progress records a progress report on one of the caller's play sessions.
// Writes are throttled to one per ProgressInterval unless the state
// changes; a write updates the user's data (library.SetProgress on the
// item's position, counting the play at most once per session) and the
// session in one transaction, then fires the hooks. An ended session is
// ErrSessionEnded.
func (s *Service) Progress(ctx context.Context, p auth.Principal, id string, r ProgressReport) error {
	a, err := s.access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return err
	}
	if r.State != StatePlaying && r.State != StatePaused {
		return invalid("state must be playing or paused")
	}
	if r.PositionMs < 0 {
		return invalid("position_ms must not be negative")
	}
	if p.UserID == "" || !db.ValidID(id) {
		return ErrNotFound
	}
	mu := s.sessLock(id)
	mu.Lock()
	defer mu.Unlock()
	row, err := s.q.GetUserPlaySession(ctx, playbackdb.GetUserPlaySessionParams{ID: id, UserID: p.UserID})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("playback: get play session: %w", err)
	}
	sess, err := sessionFromRow(row)
	if err != nil {
		return err
	}
	if err := s.checkItem(ctx, a, sess.ItemID, access.View); err != nil {
		return err
	}
	now := s.now()
	if !s.live(sess, now) {
		return ErrSessionEnded
	}
	pos, err := boundPosition(r.PositionMs, sess.Plan.DurationMs)
	if err != nil {
		return err
	}
	nowMs := now.UnixMilli()
	if r.State == row.State && row.ProgressWrittenAt.Valid && nowMs-row.ProgressWrittenAt.Int64 < ProgressInterval.Milliseconds() {
		s.touchAPI(ctx, sess, nowMs)
		return nil
	}
	itemPos, itemDur := itemProgress(sess.Plan, pos)
	ended := false
	res, err := s.lib.SetProgressWith(ctx, a, sess.ItemID, itemPos, itemDur, row.PlayedCounted == 0,
		func(tx *sql.Tx, res library.ProgressResult) error {
			counted := int64(0)
			if res.Counted {
				counted = 1
			}
			n, err := s.q.WithTx(tx).UpdatePlayProgress(ctx, playbackdb.UpdatePlayProgressParams{
				PositionMs: pos, State: r.State, Now: nowMs, Counted: counted, ID: id,
			})
			if err != nil {
				return fmt.Errorf("playback: update play session: %w", err)
			}
			if n == 0 {
				// Ended since it was read (sweep, a new session on the
				// device): nothing of the report is kept.
				ended = true
				return ErrSessionEnded
			}
			return nil
		})
	if ended {
		return ErrSessionEnded
	}
	if err != nil {
		return libErr(err)
	}
	s.fireUserData(UserDataEvent{UserID: p.UserID, ItemID: sess.ItemID, UserData: res.UserData})
	s.firePlayback(PlaybackEvent{Type: EventProgress, UserID: p.UserID, PlaySessionID: id, DeviceID: sess.DeviceID, ItemID: sess.ItemID, PositionMs: pos, State: r.State})
	return nil
}

// Stop ends one of the caller's play sessions, recording positionMs (in
// the played file) first when given, in the same transaction. Stopping an
// ended session (idle or past its age limit included) is ErrSessionEnded. The session's worker jobs are deleted
// in the background.
func (s *Service) Stop(ctx context.Context, p auth.Principal, id string, positionMs *int64) error {
	a, err := s.access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return err
	}
	if positionMs != nil && *positionMs < 0 {
		return invalid("position_ms must not be negative")
	}
	if p.UserID == "" || !db.ValidID(id) {
		return ErrNotFound
	}
	mu := s.sessLock(id)
	mu.Lock()
	defer mu.Unlock()
	row, err := s.q.GetUserPlaySession(ctx, playbackdb.GetUserPlaySessionParams{ID: id, UserID: p.UserID})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("playback: get play session: %w", err)
	}
	sess, err := sessionFromRow(row)
	if err != nil {
		return err
	}
	if err := s.checkItem(ctx, a, sess.ItemID, access.View); err != nil {
		return err
	}
	now := s.now()
	if !s.live(sess, now) {
		// Ended, or past its idle or age limit before the sweep got to it:
		// the same answer get and progress give.
		return ErrSessionEnded
	}
	nowMs := now.UnixMilli()
	pos := sess.PositionMs
	var newPos sql.NullInt64
	end := func(q *playbackdb.Queries) (int64, error) {
		return q.EndPlaySession(ctx, playbackdb.EndPlaySessionParams{Now: nullMs(nowMs), PositionMs: newPos, ID: id})
	}
	var n int64
	if positionMs != nil {
		if pos, err = boundPosition(*positionMs, sess.Plan.DurationMs); err != nil {
			return err
		}
		newPos = sql.NullInt64{Int64: pos, Valid: true}
		itemPos, itemDur := itemProgress(sess.Plan, pos)
		res, err := s.lib.SetProgressWith(ctx, a, sess.ItemID, itemPos, itemDur, row.PlayedCounted == 0,
			func(tx *sql.Tx, _ library.ProgressResult) error {
				var err error
				n, err = end(s.q.WithTx(tx))
				return err
			})
		switch {
		case err == nil:
			if n > 0 {
				s.fireUserData(UserDataEvent{UserID: p.UserID, ItemID: sess.ItemID, UserData: res.UserData})
			}
		case errors.Is(err, library.ErrNotFound):
			// The item went away or out of reach; the session still ends.
			if n, err = end(s.q); err != nil {
				return fmt.Errorf("playback: end play session: %w", err)
			}
		default:
			return libErr(err)
		}
	} else if n, err = end(s.q); err != nil {
		return fmt.Errorf("playback: end play session: %w", err)
	}
	if n == 0 {
		return ErrSessionEnded // ended concurrently (sweep, new session on the device)
	}
	s.finishEnded([]endedSession{{
		id: id, userID: sess.UserID, deviceID: sess.DeviceID, itemID: sess.ItemID, positionMs: pos,
		jobs: jobIDs(sess.Plan), state: StateStopped,
	}})
	return nil
}

// boundPosition applies the position rules of the playback service: a
// negative position is invalid; with a known duration a later position is
// clamped to it; with an unknown one (0) a position above
// library.MaxUnknownDurationPositionMs is invalid. It is checked before the
// progress throttle so a bad report is refused whether or not it would have
// been written.
func boundPosition(positionMs, durationMs int64) (int64, error) {
	switch {
	case positionMs < 0:
		return 0, invalid("position_ms must not be negative")
	case durationMs > 0:
		return min(positionMs, durationMs), nil
	case positionMs > library.MaxUnknownDurationPositionMs:
		return 0, invalid("position_ms must not exceed 48 hours when the duration is unknown")
	}
	return positionMs, nil
}

// SetItemProgress records a manual progress report (no play session) and
// fires the user-data hook.
func (s *Service) SetItemProgress(ctx context.Context, p auth.Principal, itemID string, positionMs int64) (library.UserData, error) {
	return s.SetItemProgressAt(ctx, p, itemID, positionMs, nil)
}

// SetItemProgressAt is SetItemProgress for a change made at at (unix ms;
// nil means now), for changes made offline and sent later: one older than
// the item's last applied played-state change is not applied, and then
// no hook fires (library.SetProgressAt).
func (s *Service) SetItemProgressAt(ctx context.Context, p auth.Principal, itemID string, positionMs int64, at *int64) (library.UserData, error) {
	a, err := s.access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return library.UserData{}, err
	}
	res, err := s.lib.SetProgressAt(ctx, a, itemID, positionMs, 0, true, at)
	if err != nil {
		return library.UserData{}, libErr(err)
	}
	if !res.Skipped {
		s.fireUserData(UserDataEvent{UserID: p.UserID, ItemID: itemID, UserData: res.UserData})
	}
	return res.UserData, nil
}

// ---------------------------------------------------------------- ending

// endedSession is a play session that just ended, for cleanup and hooks.
type endedSession struct {
	id, userID, deviceID, itemID string
	positionMs                   int64
	jobs                         []string
	state                        string // StateStopped or StateEnded
}

func endedFromRow(id, userID, deviceID, itemID string, pos int64, planJSON, state string) endedSession {
	e := endedSession{id: id, userID: userID, deviceID: deviceID, itemID: itemID, positionMs: pos, state: state}
	var p Plan
	if json.Unmarshal([]byte(planJSON), &p) == nil {
		e.jobs = jobIDs(p)
	}
	return e
}

func jobIDs(p Plan) []string {
	out := make([]string, 0, len(p.Jobs))
	for _, id := range p.Jobs {
		out = append(out, id)
	}
	return out
}

// finishEnded runs after an ending is committed: it forgets the sessions'
// failures, fires the stopped hooks and deletes their worker jobs in the
// background (bounded, logged), so no request waits on the worker.
func (s *Service) finishEnded(ended []endedSession) {
	var jobs []string
	for _, e := range ended {
		s.forgetFailures(e.id)
		jobs = append(jobs, e.jobs...)
		s.firePlayback(PlaybackEvent{Type: EventStopped, UserID: e.userID, PlaySessionID: e.id, DeviceID: e.deviceID, ItemID: e.itemID, PositionMs: e.positionMs, State: e.state})
	}
	s.deleteJobs(jobs)
}

// deleteJobs deletes worker jobs in the background. The worker drops idle
// jobs on its own; this only frees them sooner.
func (s *Service) deleteJobs(jobs []string) {
	if len(jobs) == 0 {
		return
	}
	s.background(cleanupTimeout, func(ctx context.Context) {
		for _, j := range jobs {
			if err := s.w.HLSDelete(ctx, j); err != nil && !worker.IsJobNotFound(err) {
				s.log.WarnContext(ctx, "playback: delete worker job", "job_id", j, "error", err)
			}
		}
	})
}

// EndAuthSessions ends every play session of auth sessions that are about
// to be deleted, and revokes their live download grants (signed_out). It
// is an auth.SessionEndHook (auth.BeforeSessionsEnd): it runs inside
// auth's transaction, before the auth session rows (and with them, by
// cascade, the play session rows) are deleted, and returns the cleanup,
// stopped and download events to run after the commit. The grant rows
// stay (their auth session reference goes NULL), so the device learns
// what happened when it signs in again.
func (s *Service) EndAuthSessions(ctx context.Context, tx *sql.Tx, authSessionIDs []string) (func(), error) {
	q := s.q.WithTx(tx)
	now := nullMs(s.now().UnixMilli())
	var ended []endedSession
	var grants []endedDownload
	for _, id := range authSessionIDs {
		rows, err := q.EndAuthPlaySessions(ctx, playbackdb.EndAuthPlaySessionsParams{Now: now, SessionID: id})
		if err != nil {
			return nil, fmt.Errorf("playback: end play sessions of auth session: %w", err)
		}
		for _, r := range rows {
			ended = append(ended, endedFromRow(r.ID, r.UserID, r.DeviceID, r.ItemID, r.PositionMs, r.Plan, StateEnded))
		}
		revoked, err := q.RevokeAuthDownloads(ctx, playbackdb.RevokeAuthDownloadsParams{Now: now, AuthSessionID: sql.NullString{String: id, Valid: true}})
		if err != nil {
			return nil, fmt.Errorf("playback: revoke downloads of auth session: %w", err)
		}
		grants = append(grants, endedRows(revoked, DownloadRevoked)...)
	}
	if len(ended) == 0 && len(grants) == 0 {
		return nil, nil
	}
	return func() {
		s.finishEnded(ended)
		s.finishDownloads(grants)
	}, nil
}

// Sweep ends play sessions idle for IdleTimeout, older than MaxSessionAge,
// or whose item or media file a scan has deleted, and purges rows ended
// over a day ago. The server calls it every minute. It returns the number
// of sessions ended. (A deleted item or file stops the session's signed
// URLs at once; the sweep sends playback.stopped and deletes its jobs.)
//
// Play sessions of an auth session that ends are ended by auth's
// transaction (EndAuthSessions), so no in-memory record of live sessions
// is needed.
func (s *Service) Sweep(ctx context.Context) (int, error) {
	nowMs := s.now().UnixMilli()
	var rows []playbackdb.EndIdlePlaySessionsRow
	err := s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		rows, err = q.EndIdlePlaySessions(ctx, playbackdb.EndIdlePlaySessionsParams{
			Now: nullMs(nowMs), IdleBefore: nowMs - IdleTimeout.Milliseconds(), CreatedBefore: nowMs - MaxSessionAge.Milliseconds(),
		})
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("playback: end idle play sessions: %w", err)
	}
	ended := make([]endedSession, 0, len(rows))
	for _, r := range rows {
		ended = append(ended, endedFromRow(r.ID, r.UserID, r.DeviceID, r.ItemID, r.PositionMs, r.Plan, StateEnded))
	}
	s.finishEnded(ended)
	if err := s.tx(ctx, func(q *playbackdb.Queries) error {
		_, err := q.PurgeEndedPlaySessions(ctx, nullMs(nowMs-endedRetention.Milliseconds()))
		return err
	}); err != nil {
		return len(ended), fmt.Errorf("playback: purge ended play sessions: %w", err)
	}
	n, err := s.cleanAccess(ctx, access.Change{Everyone: true}, true, false)
	return len(ended) + n, err
}

// ---------------------------------------------------------------- helpers

// tx runs fn in a short write transaction (db.Tx: every write of the
// process takes its turn at the writer gate).
func (s *Service) tx(ctx context.Context, fn func(q *playbackdb.Queries) error) error {
	return db.Tx(ctx, s.db, func(tx *sql.Tx) error { return fn(s.q.WithTx(tx)) })
}

// touchWait bounds how long a best-effort activity touch waits for the
// writer gate: media requests and session reads must not stall behind a
// long write. A skipped touch is made by the next request (the stored
// value still lags past the throttle), and the idle timeout (30 min) is
// far longer than the throttle (1 min).
const touchWait = 250 * time.Millisecond

// touch runs a best-effort write: at most touchWait at the gate, and a
// busy gate is not an error (the write is skipped).
func (s *Service) touch(ctx context.Context, fn func(q *playbackdb.Queries) error) error {
	err := db.TryTx(ctx, s.db, touchWait, func(tx *sql.Tx) error { return fn(s.q.WithTx(tx)) })
	if errors.Is(err, db.ErrGateBusy) {
		return nil
	}
	return err
}

func sessionFromRow(r playbackdb.PlaySession) (Session, error) {
	sess := Session{
		ID: r.ID, UserID: r.UserID, AuthSessionID: r.SessionID, DeviceID: r.DeviceID, ItemID: r.ItemID,
		MediaFileID: r.MediaFileID, Mode: r.Mode, PositionMs: r.PositionMs, State: r.State,
		CreatedAt: r.CreatedAt, LastSeenAt: r.LastSeenAt, LastAPIAt: r.LastApiAt, MasterServed: r.MasterServed != 0,
	}
	if r.AudioStream.Valid {
		a := int(r.AudioStream.Int64)
		sess.AudioStream = &a
	}
	if r.EndedAt.Valid {
		e := r.EndedAt.Int64
		sess.EndedAt = &e
	}
	if err := json.Unmarshal([]byte(r.Plan), &sess.Plan); err != nil {
		return Session{}, fmt.Errorf("playback: play session %s: stored plan: %w", r.ID, err)
	}
	if err := json.Unmarshal([]byte(r.Capabilities), &sess.Capabilities); err != nil {
		return Session{}, fmt.Errorf("playback: play session %s: stored capabilities: %w", r.ID, err)
	}
	return sess, nil
}

func nullMs(ms int64) sql.NullInt64 { return sql.NullInt64{Int64: ms, Valid: true} }
