package playback

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"math"
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/auth"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbackdb"
)

// Download grants (docs/downloads.md): a grant lets one device fetch one
// media file as fMP4 HLS through signed URLs until it expires. It is not a
// play session: it never ends one, writes no progress, sends no playback
// event and has no idle timeout. Its URLs resolve to a Session marked as a
// download, so the play route's media methods serve it; the grant's plan,
// cut points included, is fixed when it becomes ready.

// DownloadPathPrefix starts every signed download URL:
// DownloadPathPrefix + download_id + "/" + token + "/" + resource.
const DownloadPathPrefix = "/api/v1/dl/"

const (
	// DefaultDownloadLifetime is a grant's life from creation or renewal
	// when the settings name none.
	DefaultDownloadLifetime = 30 * 24 * time.Hour
	// DefaultDownloadsPerDevice is the live grants a device may hold when
	// the settings name no limit.
	DefaultDownloadsPerDevice = 200
	// downloadRetention keeps an ended grant listed and readable, so a
	// device that was away learns what became of it.
	downloadRetention = 7 * 24 * time.Hour
	// downloadCreateWait is how long create waits for a grant to become
	// ready before returning it preparing (or the prepare wait, if
	// shorter).
	downloadCreateWait = 5 * time.Second
	// prepareRetryAfter spaces attempts to prepare one grant after one
	// failed for a reason that may pass (the worker unavailable).
	prepareRetryAfter = 5 * time.Second
	// downloadFileChecks is how many live grants one sweep checks against
	// the file on disk; the next sweep carries on after the last.
	downloadFileChecks = 200
)

// DownloadSettings are the server's download settings.
type DownloadSettings struct {
	// Enabled turns downloads on. Off, the live grants are revoked
	// (downloads_disabled) and create, options and renew are refused.
	Enabled bool
	// Levels are the levels offered, in DownloadLevels order.
	Levels []string
	// LossyHDR offers the encoded levels of HDR sources.
	LossyHDR bool
	// MaxPerDevice bounds a device's live grants; 0 means the default.
	MaxPerDevice int
	// Lifetime is a grant's life from creation or renewal; 0 means the
	// default.
	Lifetime time.Duration
}

func (d DownloadSettings) withDefaults() DownloadSettings {
	if d.MaxPerDevice <= 0 {
		d.MaxPerDevice = DefaultDownloadsPerDevice
	}
	if d.Lifetime <= 0 {
		d.Lifetime = DefaultDownloadLifetime
	}
	d.Levels = slices.Clone(d.Levels)
	if !d.Enabled {
		d.Levels = []string{}
	}
	return d
}

// DownloadSettings returns the server's download settings.
func (s *Service) DownloadSettings() DownloadSettings {
	d := s.dl
	d.Levels = slices.Clone(d.Levels)
	return d
}

// DownloadEvent reports a grant's state changing (ready, failed or
// revoked; expiry is not announced).
type DownloadEvent struct {
	UserID     string
	DeviceID   string
	DownloadID string
	State      string
}

// OnDownloadChanged registers fn, called synchronously after the change is
// committed. fn must not block for long.
func (s *Service) OnDownloadChanged(fn func(DownloadEvent)) {
	s.hookMu.Lock()
	s.dlHooks = append(s.dlHooks, fn)
	s.hookMu.Unlock()
}

func (s *Service) fireDownload(e DownloadEvent) {
	s.hookMu.RLock()
	hooks := append([]func(DownloadEvent){}, s.dlHooks...)
	s.hookMu.RUnlock()
	for _, h := range hooks {
		h(e)
	}
}

// Download is a grant as the client sees it.
type Download struct {
	ID           string
	UserID       string
	DeviceID     string
	ItemID       string
	MediaFileID  string
	Level        string
	AudioMode    string
	DynamicRange string
	// State is as reported: a live grant past ExpiresAt reads as expired
	// before the sweep writes it.
	State         string
	FailureCode   string
	RevokedReason string
	CreatedAt     int64
	ExpiresAt     int64
	EndedAt       *int64
	// TotalSegments and EncodedSegments are nil while unknown.
	TotalSegments   *int
	EncodedSegments *int
	EstimatedBytes  int64
	// URL is the signed multivariant playlist; empty once ended.
	URL            string
	DurationMs     int64
	Part           PartPlan
	Video          VideoTrack
	AudioTracks    []AudioTrack
	SubtitleTracks []SubtitleTrack
	Chapters       []ChapterPlan
	// SourceMissing: the grant is live but a scan did not find its file
	// (marked missing, not yet removed). Its URLs answer
	// ErrMediaUnavailable until the file is back; a later scan that still
	// does not find it removes the file and so revokes the grant
	// (file_removed).
	SourceMissing bool
}

// DownloadRequest asks for a grant.
type DownloadRequest struct {
	ItemID string
	// MediaFileID picks a version or part; empty is the first part of the
	// first version.
	MediaFileID string
	Choice      DownloadChoice
	// Subtitles are the track keys to include; nil means every deliverable
	// text track and every image track, empty means none.
	Subtitles    []string
	Capabilities Capabilities
}

// DownloadOptions is what each level and audio mode would deliver.
type DownloadOptions struct {
	ItemID         string
	MediaFileID    string
	DurationMs     int64
	Part           PartPlan
	Levels         []LevelOption
	Audio          []AudioOption
	SubtitleTracks []SubtitleTrack
}

// DownloadPage is one page of a device's grants.
type DownloadPage struct {
	Downloads  []Download
	NextCursor string
}

// ---------------------------------------------------------------- gate

// downloadGate refuses download work while downloads are off on the server
// (ErrDownloadsDisabled) or for the user (ErrDownloadsNotPermitted).
func (s *Service) downloadGate(ctx context.Context, p auth.Principal) error {
	if p.UserID == "" || p.DeviceID == "" {
		return ErrNotFound
	}
	if !s.dl.Enabled {
		return ErrDownloadsDisabled
	}
	u, err := s.q.DownloadUser(ctx, p.UserID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("playback: read user: %w", err)
	}
	if u.MayDownload == 0 {
		return ErrDownloadsNotPermitted
	}
	return nil
}

// ---------------------------------------------------------------- source

// downloadSource is the media file a download request names, with what
// deciding it needs.
type downloadSource struct {
	item  library.ItemDetail
	loc   library.FileLocation
	probe worker.ProbeResult
	part  PartPlan
	ext   []ExternalSubtitle
	// durationMs is the file's (the probe's, else the stored one).
	durationMs int64
}

func (s *Service) downloadSource(ctx context.Context, p auth.Principal, itemID, mediaFileID string) (downloadSource, error) {
	a, err := s.access.For(ctx, p.UserID, p.AccessRevision)
	if err != nil {
		return downloadSource{}, err
	}
	item, err := s.lib.GetItem(ctx, a, itemID)
	if err != nil {
		return downloadSource{}, libErr(err)
	}
	if !playableKind(item.Kind) {
		return downloadSource{}, invalid("the item is not playable")
	}
	parts, idx, err := pickPart(item, mediaFileID)
	if err != nil {
		return downloadSource{}, err
	}
	part := parts[idx]
	if part.Missing {
		return downloadSource{}, fmt.Errorf("%w: media file is missing", ErrNotFound)
	}
	loc, err := s.lib.GetMediaFile(ctx, a, part.MediaFileID)
	if err != nil {
		return downloadSource{}, libErr(err)
	}
	if len(part.Probe) == 0 {
		return downloadSource{}, unsupported(ReasonNotProbed, "the media file has not been probed")
	}
	src := downloadSource{item: item, loc: loc}
	if err := json.Unmarshal(part.Probe, &src.probe); err != nil {
		return downloadSource{}, fmt.Errorf("playback: media file %s: stored probe: %w", part.MediaFileID, err)
	}
	src.durationMs = src.probe.DurationMS
	if src.durationMs <= 0 && part.DurationMs != nil {
		src.durationMs = *part.DurationMs
	}
	durs := partDurations(parts)
	offset, itemDur := int64(0), int64(0)
	for i, d := range durs {
		if i < idx {
			offset += max(d, 0)
		}
		if d <= 0 || itemDur < 0 {
			itemDur = -1
			continue
		}
		itemDur += d
	}
	if len(parts) == 1 {
		itemDur = src.durationMs
	}
	src.part = PartPlan{Index: idx, Count: len(parts), OffsetMs: offset, ItemDurationMs: max(itemDur, 0)}
	if idx+1 < len(parts) {
		src.part.NextMediaFileID = parts[idx+1].MediaFileID
	}
	for _, x := range part.Subtitles {
		src.ext = append(src.ext, ExternalSubtitle{ID: x.ID, Format: x.Format, Language: x.Language, Title: x.Title, Forced: x.Forced, SDH: x.SDH, Default: x.Default})
	}
	return src, nil
}

// gopBytes is the copied video's size from the stored keyframe index of
// the file as it is on disk now, 0 when unknown.
func (s *Service) gopBytes(ctx context.Context, loc library.FileLocation, stream int) int64 {
	size, mtime, err := s.statMedia(loc)
	if err != nil {
		return 0
	}
	idx, ok, err := s.lib.Keyframes(ctx, loc.ID, stream)
	if err != nil || !ok || idx.Size != size || idx.Mtime != mtime || len(idx.GOPBytes) == 0 {
		return 0
	}
	var sum int64
	for _, b := range idx.GOPBytes {
		sum += b
	}
	return sum
}

// pickSubtitles keeps the tracks a download includes: keys nil means
// every deliverable text track and every image track, otherwise the named
// ones (each once, each deliverable or an image track), in file order.
func pickSubtitles(all []SubtitlePlan, keys []string) ([]SubtitlePlan, error) {
	usable := func(t SubtitlePlan) bool { return t.Deliverable || imageKind(t.Format) != "" }
	out := []SubtitlePlan{}
	if keys == nil {
		for _, t := range all {
			if usable(t) {
				out = append(out, t)
			}
		}
		return out, nil
	}
	want := map[string]bool{}
	for _, k := range keys {
		if want[k] {
			return nil, invalid("subtitles must name each track once")
		}
		want[k] = true
		i := slices.IndexFunc(all, func(t SubtitlePlan) bool { return t.Key == k })
		if i < 0 || !usable(all[i]) {
			return nil, invalid("subtitles must name deliverable text tracks or image tracks of this file")
		}
	}
	for _, t := range all {
		if want[t.Key] {
			out = append(out, t)
		}
	}
	return out, nil
}

// estimateBytes is a plan's estimated download size: the video from the
// keyframe index (else its bit rate), every audio rendition at its rate;
// text subtitles count as nothing.
func estimateBytes(p Plan, gopBytes int64) int64 {
	total := gopBytes
	if total <= 0 {
		total = bytesFor(p.Video.BitRate, p.DurationMs)
	}
	for _, a := range p.Audio {
		total += bytesFor(a.BitRate, p.DurationMs)
	}
	return total
}

// ---------------------------------------------------------------- options

// GetDownloadOptions lists what each level and audio mode would deliver
// for a file. It changes nothing.
func (s *Service) GetDownloadOptions(ctx context.Context, p auth.Principal, itemID, mediaFileID string, caps Capabilities) (DownloadOptions, error) {
	if err := s.downloadGate(ctx, p); err != nil {
		return DownloadOptions{}, err
	}
	if err := caps.Validate(); err != nil {
		return DownloadOptions{}, err
	}
	src, err := s.downloadSource(ctx, p, itemID, mediaFileID)
	if err != nil {
		return DownloadOptions{}, err
	}
	gop := int64(0)
	if len(src.probe.Video) > 0 {
		gop = s.gopBytes(ctx, src.loc, pickVideo(src.probe.Video).Index)
	}
	if src.probe.DurationMS <= 0 {
		src.probe.DurationMS = src.durationMs
	}
	levels, audio, err := DownloadOptionsFor(&src.probe, caps, RangeSource, s.dl, gop, s.downloadEncoder(ctx))
	if err != nil {
		return DownloadOptions{}, err
	}
	subs := SubtitleTracks(&src.probe, src.ext)
	_, _, tracks, _ := planTracks(Plan{Subtitles: subs}, "")
	return DownloadOptions{
		ItemID: src.item.ID, MediaFileID: src.loc.ID, DurationMs: src.durationMs, Part: src.part,
		Levels: levels, Audio: audio, SubtitleTracks: tracks,
	}, nil
}

// ---------------------------------------------------------------- create

// CreateDownload makes a grant for the caller's device. The grant is
// preparing until its cut points are fixed and its copied audio checked
// against the worker; create waits a little for that and returns the grant
// as it is then. It never touches the device's play session.
func (s *Service) CreateDownload(ctx context.Context, p auth.Principal, req DownloadRequest) (Download, error) {
	if p.SessionID == "" {
		return Download{}, ErrNotFound
	}
	if err := s.downloadGate(ctx, p); err != nil {
		return Download{}, err
	}
	if err := req.Capabilities.Validate(); err != nil {
		return Download{}, err
	}
	choice, err := req.Choice.normalize()
	if err != nil {
		return Download{}, err
	}
	src, err := s.downloadSource(ctx, p, req.ItemID, req.MediaFileID)
	if err != nil {
		return Download{}, err
	}
	if src.probe.DurationMS <= 0 {
		src.probe.DurationMS = src.durationMs
	}
	var enc *worker.HealthDownloads
	if choice.Level != LevelHighest {
		enc = s.downloadEncoder(ctx)
	}
	gop := int64(0)
	if len(src.probe.Video) > 0 {
		gop = s.gopBytes(ctx, src.loc, pickVideo(src.probe.Video).Index)
	}
	plan, err := DecideDownload(&src.probe, req.Capabilities, choice, s.dl, gop, enc)
	if err != nil {
		return Download{}, err
	}
	plan.Part = src.part
	if plan.Subtitles, err = pickSubtitles(SubtitleTracks(&src.probe, src.ext), req.Subtitles); err != nil {
		return Download{}, err
	}
	plan.Jobs = map[string]string{}
	if plan.Transcoded() {
		for _, v := range plan.Variants {
			plan.Jobs[v.Name] = s.newID()
		}
	} else {
		plan.Jobs[VideoRendition] = s.newID()
	}
	for _, ap := range plan.Audio {
		plan.Jobs[AudioRendition(ap.Stream)] = s.newID()
	}
	size, mtime, err := s.statMedia(src.loc)
	if err != nil {
		return Download{}, err
	}
	planJSON, err := json.Marshal(plan)
	if err != nil {
		return Download{}, fmt.Errorf("playback: encode plan: %w", err)
	}
	capsJSON, err := json.Marshal(req.Capabilities)
	if err != nil {
		return Download{}, fmt.Errorf("playback: encode capabilities: %w", err)
	}
	// The source's index sizes the copy, not an encode.
	est := estimateBytes(plan, 0)
	if !plan.Transcoded() {
		est = estimateBytes(plan, s.gopBytes(ctx, src.loc, plan.Video.Stream))
	}
	now := s.now().UnixMilli()
	id := s.newID()
	err = db.Tx(ctx, s.db, func(tx *sql.Tx) error {
		q := s.q.WithTx(tx)
		n, err := q.CountDeviceLiveDownloads(ctx, playbackdb.CountDeviceLiveDownloadsParams{DeviceID: p.DeviceID, Now: now})
		if err != nil {
			return err
		}
		if n >= int64(s.dl.MaxPerDevice) {
			return ErrDownloadLimit
		}
		return q.InsertDownload(ctx, playbackdb.InsertDownloadParams{
			ID: id, UserID: p.UserID, DeviceID: p.DeviceID, AuthSessionID: sql.NullString{String: p.SessionID, Valid: true},
			ItemID: src.item.ID, MediaFileID: src.loc.ID, FileSize: size, FileMtime: mtime,
			Level: choice.Level, AudioMode: choice.AudioMode, DynamicRange: choice.DynamicRange,
			Capabilities: string(capsJSON), Plan: string(planJSON), State: DownloadPreparing,
			EstimatedBytes: est, Now: now, ExpiresAt: now + s.dl.Lifetime.Milliseconds(),
		})
	})
	switch {
	case errors.Is(err, ErrDownloadLimit):
		return Download{}, err
	case db.IsForeignKeyViolation(err):
		// The auth session or device vanished under us (signed out).
		return Download{}, fmt.Errorf("%w: auth session ended", ErrNotFound)
	case err != nil:
		return Download{}, fmt.Errorf("playback: create download: %w", err)
	}
	if f := s.startPrepare(id); f != nil {
		f.wait(ctx, min(downloadCreateWait, s.prepareWait))
	}
	row, err := s.q.GetDownload(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		// Deleted or its device revoked in between.
		return Download{}, ErrNotFound
	}
	if err != nil {
		return Download{}, fmt.Errorf("playback: read download: %w", err)
	}
	return s.downloadViewNow(ctx, row)
}

// ---------------------------------------------------------------- read

// GetDownload returns one of the device's grants. It changes nothing.
func (s *Service) GetDownload(ctx context.Context, p auth.Principal, id string) (Download, error) {
	row, err := s.deviceDownload(ctx, p, id)
	if err != nil {
		return Download{}, err
	}
	return s.downloadViewNow(ctx, row)
}

func (s *Service) deviceDownload(ctx context.Context, p auth.Principal, id string) (playbackdb.Download, error) {
	if p.DeviceID == "" || !db.ValidID(id) {
		return playbackdb.Download{}, ErrNotFound
	}
	row, err := s.q.GetDeviceDownload(ctx, playbackdb.GetDeviceDownloadParams{ID: id, DeviceID: p.DeviceID})
	if errors.Is(err, sql.ErrNoRows) {
		return playbackdb.Download{}, ErrNotFound
	}
	if err != nil {
		return playbackdb.Download{}, fmt.Errorf("playback: read download: %w", err)
	}
	return row, nil
}

// ListDownloads returns the device's grants, newest first: the live ones
// and those ended within the retention. limit 0 means 50, at most 200.
func (s *Service) ListDownloads(ctx context.Context, p auth.Principal, cursor string, limit int) (DownloadPage, error) {
	if p.DeviceID == "" {
		return DownloadPage{}, ErrNotFound
	}
	switch {
	case limit < 0:
		return DownloadPage{}, invalid("limit must not be negative")
	case limit == 0:
		limit = defaultListLimit
	}
	limit = min(limit, maxListLimit)
	after := listCursor{CreatedAt: 1<<62 - 1}
	if cursor != "" {
		b, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || len(b) > 256 || json.Unmarshal(b, &after) != nil || !db.ValidID(after.ID) {
			return DownloadPage{}, ErrInvalidCursor
		}
	}
	now := s.now().UnixMilli()
	rows, err := s.q.ListDeviceDownloads(ctx, playbackdb.ListDeviceDownloadsParams{
		DeviceID: p.DeviceID, EndedAfter: nullMs(now - downloadRetention.Milliseconds()),
		AfterCreatedAt: after.CreatedAt, AfterID: after.ID, Lim: int64(limit + 1),
	})
	if err != nil {
		return DownloadPage{}, fmt.Errorf("playback: list downloads: %w", err)
	}
	out := DownloadPage{Downloads: []Download{}}
	if len(rows) > limit {
		last := rows[limit-1]
		b, _ := json.Marshal(listCursor{CreatedAt: last.CreatedAt, ID: last.ID})
		out.NextCursor = base64.RawURLEncoding.EncodeToString(b)
		rows = rows[:limit]
	}
	for _, r := range rows {
		d, err := s.downloadView(r)
		if err != nil {
			return DownloadPage{}, err
		}
		out.Downloads = append(out.Downloads, d)
	}
	if err := s.markSourceMissing(ctx, out.Downloads); err != nil {
		return DownloadPage{}, err
	}
	return out, nil
}

// downloadViewNow is downloadView with SourceMissing filled in.
func (s *Service) downloadViewNow(ctx context.Context, r playbackdb.Download) (Download, error) {
	d, err := s.downloadView(r)
	if err != nil {
		return Download{}, err
	}
	ds := []Download{d}
	if err := s.markSourceMissing(ctx, ds); err != nil {
		return Download{}, err
	}
	var plan Plan
	if err := json.Unmarshal([]byte(r.Plan), &plan); err == nil {
		s.fillEncoded(ctx, ds, []Plan{plan})
	}
	return ds[0], nil
}

// markSourceMissing sets SourceMissing on the live grants whose media
// file a scan marked missing.
func (s *Service) markSourceMissing(ctx context.Context, ds []Download) error {
	var ids []string
	for _, d := range ds {
		if d.URL != "" {
			ids = append(ids, d.MediaFileID)
		}
	}
	if len(ids) == 0 {
		return nil
	}
	b, err := json.Marshal(ids)
	if err != nil {
		return fmt.Errorf("playback: encode ids: %w", err)
	}
	missing, err := s.q.MissingMediaFiles(ctx, string(b))
	if err != nil {
		return fmt.Errorf("playback: read missing files: %w", err)
	}
	for i := range ds {
		ds[i].SourceMissing = ds[i].URL != "" && slices.Contains(missing, ds[i].MediaFileID)
	}
	return nil
}

// liveState reports whether a grant can be fetched at now.
func liveState(state string, expiresAt, now int64) bool {
	return (state == DownloadPreparing || state == DownloadReady) && expiresAt > now
}

func (s *Service) downloadView(r playbackdb.Download) (Download, error) {
	var plan Plan
	if err := json.Unmarshal([]byte(r.Plan), &plan); err != nil {
		return Download{}, fmt.Errorf("playback: download %s: stored plan: %w", r.ID, err)
	}
	d := Download{
		ID: r.ID, UserID: r.UserID, DeviceID: r.DeviceID, ItemID: r.ItemID, MediaFileID: r.MediaFileID,
		Level: r.Level, AudioMode: r.AudioMode, DynamicRange: r.DynamicRange, State: r.State,
		FailureCode: r.FailureCode.String, RevokedReason: r.RevokedReason.String,
		CreatedAt: r.CreatedAt, ExpiresAt: r.ExpiresAt, EstimatedBytes: r.EstimatedBytes,
		DurationMs: plan.DurationMs, Part: plan.Part,
	}
	if r.EndedAt.Valid {
		e := r.EndedAt.Int64
		d.EndedAt = &e
	}
	now := s.now().UnixMilli()
	live := liveState(r.State, r.ExpiresAt, now)
	if !live && (r.State == DownloadPreparing || r.State == DownloadReady) {
		// Past its expiry; the sweep has not written it yet.
		d.State = DownloadExpired
		e := r.ExpiresAt
		d.EndedAt = &e
	}
	if r.TotalSegments.Valid {
		n := int(r.TotalSegments.Int64)
		d.TotalSegments = &n
		switch {
		case plan.Video.Encode != nil:
			// Encoded as the grant is fetched (or ahead, into the
			// worker's cache): what is known so far. GetDownload asks
			// the worker too (fillEncoded); lists use what is
			// remembered.
			e := min(s.noteEncoded(r.ID, -1, nil), n)
			d.EncodedSegments = &e
		case r.State == DownloadReady || r.State == DownloadExpired || r.State == DownloadRevoked:
			// A copy can serve every segment once ready.
			e := n
			d.EncodedSegments = &e
		}
	}
	if d.Part.Count == 0 {
		d.Part = PartPlan{Count: 1, ItemDurationMs: plan.DurationMs}
	}
	base := ""
	if live {
		base = DownloadPathPrefix + r.ID + "/" + s.signer.SignDownload(r.ID) + "/"
		d.URL = base + "hls/master.m3u8"
	}
	d.Video, d.AudioTracks, d.SubtitleTracks, d.Chapters = planTracks(plan, base)
	return d, nil
}

// DownloadCounts returns the live grants on every device and, of those,
// the ones still preparing.
func (s *Service) DownloadCounts(ctx context.Context) (live, preparing int64, err error) {
	r, err := s.q.CountLiveDownloads(ctx, s.now().UnixMilli())
	if err != nil {
		return 0, 0, fmt.Errorf("playback: count downloads: %w", err)
	}
	return r.Live, r.Preparing, nil
}

// ---------------------------------------------------------------- delete, renew

// DeleteDownload ends and deletes one of the device's grants, whatever its
// state, and drops its worker jobs.
func (s *Service) DeleteDownload(ctx context.Context, p auth.Principal, id string) error {
	if p.DeviceID == "" || !db.ValidID(id) {
		return ErrNotFound
	}
	var raw string
	err := s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		raw, err = q.DeleteDeviceDownload(ctx, playbackdb.DeleteDeviceDownloadParams{ID: id, DeviceID: p.DeviceID})
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("playback: delete download: %w", err)
	}
	s.finishDownloads([]endedDownload{endedDownloadFromRow(id, p.UserID, p.DeviceID, raw, "")})
	return nil
}

// RenewDownload moves a live grant's expiry to the lifetime from now; its
// URL does not change. An ended grant is ErrDownloadEnded.
func (s *Service) RenewDownload(ctx context.Context, p auth.Principal, id string) (Download, error) {
	if err := s.downloadGate(ctx, p); err != nil {
		return Download{}, err
	}
	row, err := s.deviceDownload(ctx, p, id)
	if err != nil {
		return Download{}, err
	}
	now := s.now().UnixMilli()
	if !liveState(row.State, row.ExpiresAt, now) {
		return Download{}, ErrDownloadEnded
	}
	var n int64
	err = s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		n, err = q.RenewDownload(ctx, playbackdb.RenewDownloadParams{ExpiresAt: now + s.dl.Lifetime.Milliseconds(), ID: id, Now: now})
		return err
	})
	if err != nil {
		return Download{}, fmt.Errorf("playback: renew download: %w", err)
	}
	if n == 0 {
		return Download{}, ErrDownloadEnded
	}
	return s.GetDownload(ctx, p, id)
}

// ---------------------------------------------------------------- ending

// endedDownload is a grant that just ended (or was deleted), for cleanup
// and events.
type endedDownload struct {
	id, userID, deviceID string
	jobs                 []string
	// state is the event to send (DownloadFailed, DownloadRevoked), empty
	// for none (expired, deleted).
	state string
}

func endedDownloadFromRow(id, userID, deviceID, planJSON, state string) endedDownload {
	e := endedDownload{id: id, userID: userID, deviceID: deviceID, state: state}
	var p Plan
	if json.Unmarshal([]byte(planJSON), &p) == nil {
		e.jobs = jobIDs(p)
	}
	return e
}

// finishDownloads runs after grants ended: it forgets their failures,
// sends their events and deletes their worker jobs in the background.
func (s *Service) finishDownloads(ended []endedDownload) {
	var jobs []string
	for _, e := range ended {
		s.forgetFailures(e.id)
		s.forgetPrepare(e.id)
		s.forgetEncoded(e.id)
		jobs = append(jobs, e.jobs...)
		if e.state != "" {
			s.fireDownload(DownloadEvent{UserID: e.userID, DeviceID: e.deviceID, DownloadID: e.id, State: e.state})
		}
	}
	s.deleteJobs(jobs)
}

// revokeDownload revokes one live grant for reason.
func (s *Service) revokeDownload(ctx context.Context, id, reason string) error {
	var r playbackdb.RevokeDownloadRow
	err := s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		r, err = q.RevokeDownload(ctx, playbackdb.RevokeDownloadParams{
			Reason: sql.NullString{String: reason, Valid: true}, Now: nullMs(s.now().UnixMilli()), ID: id,
		})
		return err
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil // ended already
	}
	if err != nil {
		return fmt.Errorf("playback: revoke download: %w", err)
	}
	s.finishDownloads([]endedDownload{endedDownloadFromRow(r.ID, r.UserID, r.DeviceID, r.Plan, DownloadRevoked)})
	return nil
}

// failDownload ends a grant the server cannot produce.
func (s *Service) failDownload(ctx context.Context, row playbackdb.Download, code string) error {
	var n int64
	err := s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		n, err = q.FailDownload(ctx, playbackdb.FailDownloadParams{
			FailureCode: sql.NullString{String: code, Valid: true}, Now: nullMs(s.now().UnixMilli()), ID: row.ID,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("playback: fail download: %w", err)
	}
	if n > 0 {
		s.finishDownloads([]endedDownload{endedDownloadFromRow(row.ID, row.UserID, row.DeviceID, row.Plan, DownloadFailed)})
	}
	return nil
}

// RevokeUserDownloads revokes every live grant of a user
// (downloads_disabled): the user may no longer download.
func (s *Service) RevokeUserDownloads(ctx context.Context, userID string) error {
	var rows []playbackdb.RevokeUserDownloadsRow
	err := s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		rows, err = q.RevokeUserDownloads(ctx, playbackdb.RevokeUserDownloadsParams{
			Reason: sql.NullString{String: RevokedDownloadsDisabled, Valid: true}, Now: nullMs(s.now().UnixMilli()), UserID: userID,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("playback: revoke user downloads: %w", err)
	}
	ended := make([]endedDownload, 0, len(rows))
	for _, r := range rows {
		ended = append(ended, endedDownloadFromRow(r.ID, r.UserID, r.DeviceID, r.Plan, DownloadRevoked))
	}
	s.finishDownloads(ended)
	return nil
}

// endedRows turns RETURNING rows of the revoke and expire queries into
// ended grants; they all share one shape.
func endedRows[T interface {
	playbackdb.ExpireDownloadsRow | playbackdb.RevokeAllDownloadsRow | playbackdb.RevokeRemovedDownloadsRow |
		playbackdb.RevokeHiddenDownloadsRow | playbackdb.RevokeNotPermittedDownloadsRow | playbackdb.RevokeAuthDownloadsRow
}](rows []T, state string) []endedDownload {
	out := make([]endedDownload, 0, len(rows))
	for _, r := range rows {
		c := playbackdb.ExpireDownloadsRow(r)
		out = append(out, endedDownloadFromRow(c.ID, c.UserID, c.DeviceID, c.Plan, state))
	}
	return out
}

// SweepDownloads ends grants that can no longer be fetched and purges
// ended ones past the retention. The server calls it at start and then
// every minute. While downloads are off it revokes every live grant. It
// expires grants past expires_at (no event); revokes those whose item or
// file a scan removed, whose user lost access to the item or may no longer
// download; checks a batch of live grants against the file on disk
// (file_changed; a signed request checks its own grant every time); and
// starts the preparation of preparing grants it meets (after a restart,
// or a worker that was down). It returns the number of grants ended.
func (s *Service) SweepDownloads(ctx context.Context) (int, error) {
	now := nullMs(s.now().UnixMilli())
	var ended []endedDownload
	err := s.tx(ctx, func(q *playbackdb.Queries) error {
		ended = ended[:0]
		if !s.dl.Enabled {
			rows, err := q.RevokeAllDownloads(ctx, playbackdb.RevokeAllDownloadsParams{Reason: sql.NullString{String: RevokedDownloadsDisabled, Valid: true}, Now: now})
			if err != nil {
				return err
			}
			ended = append(ended, endedRows(rows, DownloadRevoked)...)
		}
		exp, err := q.ExpireDownloads(ctx, now)
		if err != nil {
			return err
		}
		ended = append(ended, endedRows(exp, "")...)
		removed, err := q.RevokeRemovedDownloads(ctx, now)
		if err != nil {
			return err
		}
		ended = append(ended, endedRows(removed, DownloadRevoked)...)
		hidden, err := q.RevokeHiddenDownloads(ctx, now)
		if err != nil {
			return err
		}
		ended = append(ended, endedRows(hidden, DownloadRevoked)...)
		barred, err := q.RevokeNotPermittedDownloads(ctx, now)
		if err != nil {
			return err
		}
		ended = append(ended, endedRows(barred, DownloadRevoked)...)
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("playback: sweep downloads: %w", err)
	}
	s.finishDownloads(ended)
	n := len(ended)
	if s.dl.Enabled {
		c, err := s.checkDownloadFiles(ctx)
		n += c
		if err != nil {
			return n, err
		}
	}
	if err := s.tx(ctx, func(q *playbackdb.Queries) error {
		_, err := q.PurgeEndedDownloads(ctx, nullMs(now.Int64-downloadRetention.Milliseconds()))
		return err
	}); err != nil {
		return n, fmt.Errorf("playback: purge ended downloads: %w", err)
	}
	return n, nil
}

// checkDownloadFiles compares the next batch of live grants with their
// files on disk, revoking those whose file changed, and starts preparing
// the preparing ones. A file that cannot be read now is left alone (a
// media root briefly unmounted must not end every grant).
func (s *Service) checkDownloadFiles(ctx context.Context) (int, error) {
	s.dlSweepMu.Lock()
	after := s.dlSweepAfter
	s.dlSweepMu.Unlock()
	rows, err := s.q.ListLiveDownloadsAfter(ctx, playbackdb.ListLiveDownloadsAfterParams{AfterID: after, Lim: downloadFileChecks})
	if err != nil {
		return 0, fmt.Errorf("playback: list live downloads: %w", err)
	}
	next := ""
	if len(rows) == downloadFileChecks {
		next = rows[len(rows)-1].ID
	}
	s.dlSweepMu.Lock()
	s.dlSweepAfter = next
	s.dlSweepMu.Unlock()
	n := 0
	for _, r := range rows {
		loc, err := s.lib.GetMediaFile(ctx, access.System, r.MediaFileID)
		if err != nil {
			continue // a removed file is revoked by the queries above
		}
		size, mtime, err := s.statMedia(loc)
		if err != nil {
			continue
		}
		if size != r.FileSize || mtime != r.FileMtime {
			if err := s.revokeDownload(ctx, r.ID, RevokedFileChanged); err != nil {
				return n, err
			}
			n++
			continue
		}
		if r.State == DownloadPreparing {
			s.startPrepare(r.ID)
		}
	}
	return n, nil
}

// ---------------------------------------------------------------- prepare

// startPrepare starts (or joins) the preparation of a grant in the
// background. It returns nil when a recent attempt failed for a reason
// that may pass, so that a downloader asking every second does not make a
// worker call every second.
func (s *Service) startPrepare(id string) *flight[struct{}] {
	s.dlPrepMu.Lock()
	until, backoff := s.dlPrepRetry[id]
	if backoff && s.now().Before(until) {
		s.dlPrepMu.Unlock()
		return nil
	}
	delete(s.dlPrepRetry, id)
	s.dlPrepMu.Unlock()
	return s.prepareFlights.start(s, id, func(ctx context.Context) (struct{}, error) {
		if err := s.prepare(ctx, id); err != nil {
			if ctx.Err() == nil {
				s.log.WarnContext(ctx, "playback: prepare download", "download_id", id, "error", err)
			}
			s.dlPrepMu.Lock()
			if len(s.dlPrepRetry) >= renditionFailuresMax {
				clear(s.dlPrepRetry)
			}
			s.dlPrepRetry[id] = s.now().Add(prepareRetryAfter)
			s.dlPrepMu.Unlock()
			return struct{}{}, err
		}
		return struct{}{}, nil
	})
}

func (s *Service) forgetPrepare(id string) {
	s.dlPrepMu.Lock()
	delete(s.dlPrepRetry, id)
	s.dlPrepMu.Unlock()
}

// prepare makes a preparing grant ready: it waits for the file's keyframe
// index (building it if need be), fixes the cut points in the plan,
// creates each copied audio rendition's worker job so that audio the
// worker will not copy is converted before the multivariant playlist can
// be served, recomputes the size estimate and stores the plan. A file the
// worker cannot process fails the grant (source_unsupported); an error
// that may pass (the worker unavailable) leaves it preparing for the next
// attempt.
func (s *Service) prepare(ctx context.Context, id string) error {
	row, err := s.q.GetDownload(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read download: %w", err)
	}
	if row.State != DownloadPreparing {
		return nil
	}
	var plan Plan
	if err := json.Unmarshal([]byte(row.Plan), &plan); err != nil {
		return fmt.Errorf("download %s: stored plan: %w", id, err)
	}
	var caps Capabilities
	if err := json.Unmarshal([]byte(row.Capabilities), &caps); err != nil {
		return fmt.Errorf("download %s: stored capabilities: %w", id, err)
	}
	loc, err := s.grantFile(ctx, row.UserID, row.MediaFileID)
	switch {
	case errors.Is(err, ErrNotFound):
		return s.revokeDownload(ctx, id, RevokedFileRemoved)
	case err != nil:
		// Missing for now: tried again later.
		return err
	}
	size, mtime, err := s.statMedia(loc)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMediaUnavailable, err)
	}
	if size != row.FileSize || mtime != row.FileMtime {
		return s.revokeDownload(ctx, id, RevokedFileChanged)
	}
	loc.Size, loc.Mtime = size, mtime
	verdict := func(err error) error {
		s.noteDownloadWorker(err)
		var ue *UnsupportedError
		if errors.As(err, &ue) {
			return s.failDownload(ctx, row, FailureSourceUnsupported)
		}
		return err
	}
	var seg Segments
	gop := int64(0)
	if plan.Transcoded() {
		// An encoded level is cut on the fixed plan: no keyframe index.
		if seg, err = FixedSegments(plan.transcodeEndMs()); err != nil {
			return verdict(err)
		}
	} else {
		idx, err := s.keyframesWait(ctx, loc, plan.Video.Stream, time.Duration(math.MaxInt64))
		if err != nil {
			return verdict(err)
		}
		s.noteDownloadWorker(nil)
		dur := idx.DurationMs
		if dur <= 0 {
			dur = plan.DurationMs
		}
		if seg, err = PlanSegments(idx.TimesMS, dur); err != nil {
			return verdict(err)
		}
		for _, b := range idx.GOPBytes {
			gop += b
		}
	}
	plan.Segments = &SegmentPlan{StartsMS: seg.StartsMS, DurationMs: seg.DurationMs}
	sess := grantSession(row, plan, caps)
	// The jobs are created only to learn whether the worker copies the
	// audio, and deleted at once (before the grant is ready, so before
	// any fetch can create them again): a grant nobody fetches yet must
	// hold none of the worker's download jobs, whose cap is shared by
	// every grant. The first fetch creates them again.
	var checked []string
	defer func() { s.deleteJobsNow(ctx, checked) }()
	for i, ap := range plan.Audio {
		if ap.Delivery != DeliveryCopy {
			continue
		}
		r := AudioRendition(ap.Stream)
		req, err := s.jobRequest(ctx, sess, r)
		if err != nil {
			return verdict(err)
		}
		_, err = s.w.HLSCreate(ctx, plan.Jobs[r], req)
		var we *worker.Error
		switch {
		case err == nil:
			s.noteDownloadWorker(nil)
			checked = append(checked, plan.Jobs[r])
		case errors.As(err, &we) && we.Code == worker.CodeUnsupported:
			// The audio does not cover the video: converted, it is
			// filled with silence.
			convertDownloadAudio(&plan.Audio[i], row.AudioMode, caps)
			plan.Jobs[r] = s.newID()
		default:
			return verdict(workerErr(err))
		}
	}
	b, err := json.Marshal(plan)
	if err != nil {
		return fmt.Errorf("encode plan: %w", err)
	}
	s.deleteJobsNow(ctx, checked)
	checked = nil
	var n int64
	err = s.tx(ctx, func(q *playbackdb.Queries) (err error) {
		n, err = q.SetDownloadReady(ctx, playbackdb.SetDownloadReadyParams{
			Plan: string(b), TotalSegments: sql.NullInt64{Int64: int64(seg.Len()), Valid: true},
			EstimatedBytes: estimateBytes(plan, gop), ID: id,
		})
		return err
	})
	if err != nil {
		return fmt.Errorf("store plan: %w", err)
	}
	if n == 0 {
		// Ended or deleted meanwhile: its jobs go with it (none should
		// exist, but a fetch is not prevented from making one).
		s.deleteJobs(jobIDs(plan))
		return nil
	}
	s.fireDownload(DownloadEvent{UserID: row.UserID, DeviceID: row.DeviceID, DownloadID: id, State: DownloadReady})
	return nil
}

// deleteJobsNow deletes worker jobs and returns once the worker answered
// (or the cleanup timeout passed); a job it could not delete idles out.
func (s *Service) deleteJobsNow(ctx context.Context, jobs []string) {
	if len(jobs) == 0 {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	for _, j := range jobs {
		if err := s.w.HLSDelete(cctx, j); err != nil && !worker.IsJobNotFound(err) {
			s.log.WarnContext(ctx, "playback: delete worker job", "job_id", j, "error", err)
		}
	}
}

// grantSession is the Session through which the media methods serve a
// grant.
func grantSession(r playbackdb.Download, plan Plan, caps Capabilities) Session {
	return Session{
		ID: r.ID, UserID: r.UserID, AuthSessionID: r.AuthSessionID.String, DeviceID: r.DeviceID, ItemID: r.ItemID,
		MediaFileID: r.MediaFileID, Mode: ModeHLS, Capabilities: caps, Plan: plan, State: r.State,
		CreatedAt: r.CreatedAt, MasterServed: r.MasterServed != 0, download: true,
	}
}

// preparing answers ErrPreparing for a grant that is not ready yet.
func (sess Session) preparing() error {
	if sess.download && sess.State != DownloadReady {
		return ErrPreparing
	}
	return nil
}

// ---------------------------------------------------------------- resolve

// ResolveDownload verifies a signed download URL and returns its grant as
// a Session for the media methods. The token's HMAC is checked first (no
// database access for a forged token), then the grant: it must be
// preparing or ready and not past expires_at, its sign-in session alive,
// its user enabled and allowed to download, its item and file present,
// the item visible to the user, and the file on disk as it was when the
// grant was made. A grant that fails one of the last four for good is
// revoked on the spot. Every failure is ErrNotFound. Media requests extend
// nothing. A preparing grant's preparation is started if it is not
// running (after a restart, say); its media methods answer ErrPreparing.
func (s *Service) ResolveDownload(ctx context.Context, id, token string) (Session, error) {
	if !db.ValidID(id) || s.signer.VerifyDownload(token, id) != nil {
		return Session{}, ErrNotFound
	}
	row, err := s.checkDownload(ctx, id, true)
	if err != nil {
		return Session{}, err
	}
	var plan Plan
	if err := json.Unmarshal([]byte(row.Plan), &plan); err != nil {
		return Session{}, fmt.Errorf("playback: download %s: stored plan: %w", id, err)
	}
	var caps Capabilities
	if err := json.Unmarshal([]byte(row.Capabilities), &caps); err != nil {
		return Session{}, fmt.Errorf("playback: download %s: stored capabilities: %w", id, err)
	}
	d := playbackdb.Download{
		ID: row.ID, UserID: row.UserID, DeviceID: row.DeviceID, AuthSessionID: row.AuthSessionID, ItemID: row.ItemID,
		MediaFileID: row.MediaFileID, State: row.State, CreatedAt: row.CreatedAt, MasterServed: row.MasterServed,
	}
	if row.State == DownloadPreparing {
		s.startPrepare(id)
	}
	return grantSession(d, plan, caps), nil
}

// checkDownload loads a grant and checks that its URLs may be used. With
// revoke, a grant that can never be used again is revoked; with it, the
// file on disk is checked too.
func (s *Service) checkDownload(ctx context.Context, id string, revoke bool) (playbackdb.ResolveDownloadRow, error) {
	now := s.now().UnixMilli()
	row, err := s.q.ResolveDownload(ctx, playbackdb.ResolveDownloadParams{Now: now, ID: id})
	if errors.Is(err, sql.ErrNoRows) {
		return row, ErrNotFound
	}
	if err != nil {
		return row, fmt.Errorf("playback: resolve download: %w", err)
	}
	if !liveState(row.State, row.ExpiresAt, now) || row.SessionOk == 0 || row.UserOk == 0 || !s.dl.Enabled {
		return row, ErrNotFound
	}
	reason := ""
	switch {
	case row.MayDownload == 0:
		reason = RevokedDownloadsDisabled
	case row.FileOk == 0:
		reason = RevokedFileRemoved
	case row.AccessOk == 0:
		reason = RevokedAccessRemoved
	}
	if reason == "" && revoke {
		loc, err := s.grantFile(ctx, row.UserID, row.MediaFileID)
		if err != nil {
			return row, err
		}
		size, mtime, err := s.statMedia(loc)
		if err != nil {
			// Unreadable now is not changed: no revocation, and the
			// client is told to come back.
			return row, fmt.Errorf("%w: %v", ErrMediaUnavailable, err)
		}
		if size != row.FileSize || mtime != row.FileMtime {
			reason = RevokedFileChanged
		}
	}
	if reason == "" {
		return row, nil
	}
	if revoke {
		if err := s.revokeDownload(ctx, id, reason); err != nil {
			s.log.WarnContext(ctx, "playback: revoke download", "download_id", id, "reason", reason, "error", err)
		}
	}
	return row, ErrNotFound
}

// grantFile finds a live grant's media file. A file a scan marked missing
// (the library hides it, but has not removed it) is ErrMediaUnavailable:
// it may come back, and only its removal revokes the grant.
func (s *Service) grantFile(ctx context.Context, userID, mediaFileID string) (library.FileLocation, error) {
	a, err := s.access.For(ctx, userID, 0)
	if err != nil {
		return library.FileLocation{}, err
	}
	loc, err := s.lib.GetMediaFile(ctx, a, mediaFileID)
	if err == nil {
		return loc, nil
	}
	if !errors.Is(err, library.ErrNotFound) {
		return loc, fmt.Errorf("playback: read media file: %w", err)
	}
	b, _ := json.Marshal([]string{mediaFileID})
	missing, merr := s.q.MissingMediaFiles(ctx, string(b))
	switch {
	case merr != nil:
		return loc, fmt.Errorf("playback: read missing files: %w", merr)
	case len(missing) == 1:
		return loc, ErrMediaUnavailable
	}
	// Neither visible nor marked missing: a scan may have found the file
	// again between the two reads. Only a file still not visible has been
	// removed; a grant answered 404 for a file that came back would make
	// the downloader give up.
	if loc, err = s.lib.GetMediaFile(ctx, a, mediaFileID); err == nil {
		return loc, nil
	}
	return loc, fmt.Errorf("%w: %w", ErrNotFound, err)
}

// requireLiveDownload is requireLive for a grant: nil while its URLs may
// be used, ErrNotFound when not.
func (s *Service) requireLiveDownload(ctx context.Context, id string) error {
	_, err := s.checkDownload(ctx, id, false)
	return err
}

// noteDownloadWorker records whether the worker answered a download's
// call: an ErrWorkerUnavailable starts the outage clock, a success or a
// busy answer (the worker is up, only at a limit) stops it; other errors
// (a verdict on a file) leave it.
func (s *Service) noteDownloadWorker(err error) {
	switch {
	case err == nil, errors.Is(err, ErrWorkerBusy):
		s.dlWorkerDownSince.Store(0)
	case errors.Is(err, ErrWorkerUnavailable):
		s.dlWorkerDownSince.CompareAndSwap(0, s.now().UnixMilli())
	}
}

// DownloadWorkerDownFor is how long download work has found the media
// worker unavailable without a success in between; 0 when it has not.
func (s *Service) DownloadWorkerDownFor() time.Duration {
	since := s.dlWorkerDownSince.Load()
	if since == 0 {
		return 0
	}
	return time.Duration(s.now().UnixMilli()-since) * time.Millisecond
}
