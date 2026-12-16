package api

import (
	"context"
	"net/http"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/auth"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/events"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// CreatePlaySession starts playing an item on the calling device.
func (s *Server) CreatePlaySession(ctx context.Context, req apigen.CreatePlaySessionRequestObject) (apigen.CreatePlaySessionResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, badRequest("a request body is required")
	}
	b := req.Body
	if b.ItemID == "" {
		return nil, badRequest("item_id is required")
	}
	if err := checkCapabilities(b.Capabilities); err != nil {
		return nil, err
	}
	cr := playback.CreateRequest{
		ItemID:          b.ItemID,
		MediaFileID:     deref(b.MediaFileID),
		AudioStream:     optInt(b.AudioStream),
		StartPositionMs: b.StartPositionMs,
		Capabilities:    fromCapabilities(b.Capabilities),
	}
	if b.Prefer != nil {
		cr.Prefer = string(*b.Prefer)
	}
	if cr.AudioStream != nil && *cr.AudioStream < 0 {
		return nil, badRequest("audio_stream must not be negative")
	}
	if cr.StartPositionMs != nil && *cr.StartPositionMs < 0 {
		return nil, badRequest("start_position_ms must not be negative")
	}
	v, err := s.d.Playback.Create(ctx, p, cr)
	if err != nil {
		return nil, err
	}
	return apigen.CreatePlaySession201JSONResponse(toPlaySession(v)), nil
}

// checkCapabilities enforces the schema's required lists, minimums and
// enumerations, which the generated decoder does not. Enum values are
// compared exactly as the spec writes them (lower case, no trimming), so a
// decision is never made on a value the server does not know.
func checkCapabilities(c apigen.Capabilities) error {
	for _, v := range c.VideoCodecs {
		if !v.Valid() {
			return badRequest("capabilities.video_codecs holds an unknown value " + quoteShort(string(v)))
		}
	}
	for _, a := range c.AudioCodecs {
		if !a.Valid() {
			return badRequest("capabilities.audio_codecs holds an unknown value " + quoteShort(string(a)))
		}
	}
	if c.Hdr != nil {
		for _, h := range *c.Hdr {
			if !h.Valid() {
				return badRequest("capabilities.hdr holds an unknown value " + quoteShort(string(h)))
			}
		}
	}
	if c.Containers != nil {
		for _, k := range *c.Containers {
			if !k.Valid() {
				return badRequest("capabilities.containers holds an unknown value " + quoteShort(string(k)))
			}
		}
	}
	switch {
	case len(c.VideoCodecs) == 0:
		return badRequest("capabilities.video_codecs must not be empty")
	case len(c.AudioCodecs) == 0:
		return badRequest("capabilities.audio_codecs must not be empty")
	case c.MaxWidth < 1 || c.MaxHeight < 1:
		return badRequest("capabilities.max_width and max_height must be at least 1")
	case c.MaxAudioChannels < 1:
		return badRequest("capabilities.max_audio_channels must be at least 1")
	case c.MaxVideoBitRate != nil && *c.MaxVideoBitRate < 0:
		return badRequest("capabilities.max_video_bit_rate must not be negative")
	}
	return nil
}

func fromCapabilities(c apigen.Capabilities) playback.Capabilities {
	out := playback.Capabilities{
		MaxWidth: int(c.MaxWidth), MaxHeight: int(c.MaxHeight), MaxAudioChannels: int(c.MaxAudioChannels),
		VideoCodecs: make([]string, 0, len(c.VideoCodecs)), AudioCodecs: make([]string, 0, len(c.AudioCodecs)),
	}
	for _, v := range c.VideoCodecs {
		out.VideoCodecs = append(out.VideoCodecs, string(v))
	}
	for _, a := range c.AudioCodecs {
		out.AudioCodecs = append(out.AudioCodecs, string(a))
	}
	if c.Hdr != nil {
		out.HDR = make([]string, 0, len(*c.Hdr))
		for _, h := range *c.Hdr {
			out.HDR = append(out.HDR, string(h))
		}
	}
	if c.MaxVideoBitRate != nil {
		out.MaxVideoBitRate = *c.MaxVideoBitRate
	}
	// Absent means the defaults; present and empty means never direct.
	if c.Containers != nil {
		out.Containers = make([]string, 0, len(*c.Containers))
		for _, k := range *c.Containers {
			out.Containers = append(out.Containers, string(k))
		}
	}
	return out
}

func toPlaySession(v playback.View) apigen.PlaySession {
	part := v.Plan.Part
	out := apigen.PlaySession{
		ID: v.ID, ItemID: v.ItemID, MediaFileID: v.MediaFileID, DeviceID: v.DeviceID, Mode: apigen.PlaybackMode(v.Mode),
		State: apigen.PlaybackState(v.State), PositionMs: v.PositionMs, CreatedAt: v.CreatedAt, EndedAt: v.EndedAt,
		URL: optStr(v.URL), DurationMs: v.DurationMs, ResumePositionMs: v.ResumePositionMs,
		PartIndex: int32(part.Index), PartCount: int32(part.Count), PartOffsetMs: part.OffsetMs,
		NextMediaFileID: optStr(part.NextMediaFileID),
		Video: apigen.PlaybackVideo{
			Codec: apigen.VideoCodec(v.Video.Codec), Delivery: apigen.VideoDelivery(v.Video.Delivery),
			Width: int32(v.Video.Width), Height: int32(v.Video.Height), Hdr: apigen.VideoRange(v.Video.HDR),
			Profile: optStr(v.Video.Profile), SourceCodec: v.Video.SourceCodec,
			SourceWidth: int32(v.Video.SourceWidth), SourceHeight: int32(v.Video.SourceHeight),
			Variants: make([]apigen.VideoVariant, 0, len(v.Video.Variants)),
		},
		AudioTracks:    make([]apigen.PlaybackAudioTrack, 0, len(v.AudioTracks)),
		SubtitleTracks: make([]apigen.PlaybackSubtitleTrack, 0, len(v.SubtitleTracks)),
		Chapters:       make([]apigen.Chapter, 0, len(v.Chapters)),
		NextItemID:     optStr(v.NextItemID),
	}
	if v.ExpiresAt > 0 {
		exp := v.ExpiresAt
		out.ExpiresAt = &exp
	}
	if v.Video.Encoder != "" {
		enc := apigen.VideoEncoder(v.Video.Encoder)
		out.Video.Encoder = &enc
	}
	if v.Video.FrameRate > 0 {
		fr := v.Video.FrameRate
		out.Video.FrameRate = &fr
	}
	if v.Video.BitRate > 0 {
		br := v.Video.BitRate
		out.Video.BitRate = &br
	}
	if v.Video.BitDepth > 0 {
		bd := int32(v.Video.BitDepth)
		out.Video.BitDepth = &bd
	}
	for _, vv := range v.Video.Variants {
		out.Video.Variants = append(out.Video.Variants, apigen.VideoVariant{
			Name: vv.Name, Width: int32(vv.Width), Height: int32(vv.Height), BitRate: vv.BitRate,
			MaxBitRate: vv.MaxBitRate, FrameRate: vv.FrameRate, Codecs: vv.Codecs,
		})
	}
	for _, a := range v.AudioTracks {
		t := apigen.PlaybackAudioTrack{
			Stream: int32(a.Stream), Language: optStr(a.Language), Title: optStr(a.Title), Name: a.Name,
			Codec: apigen.AudioCodec(a.Codec), Channels: int32(a.Channels), Default: a.Default,
			Delivery: apigen.AudioDelivery(a.Delivery), Selected: a.Selected,
		}
		if a.BitRate > 0 {
			br := a.BitRate
			t.BitRate = &br
		}
		if a.Atmos {
			atmos := true
			t.Atmos = &atmos
		}
		out.AudioTracks = append(out.AudioTracks, t)
	}
	for _, t := range v.SubtitleTracks {
		st := apigen.PlaybackSubtitleTrack{
			Key: t.Key, Language: optStr(t.Language), Title: optStr(t.Title), Name: t.Name,
			Format: apigen.SubtitleFormat(t.Format), Forced: t.Forced, SDH: t.SDH, Default: t.Default,
			External: t.External, Deliverable: t.Deliverable, URL: optStr(t.URL),
			ImageURL: optStr(t.ImageURL), ImageIndexURL: optStr(t.ImageIndexURL),
		}
		if t.Image {
			image := true
			st.Image = &image
		}
		out.SubtitleTracks = append(out.SubtitleTracks, st)
	}
	for _, c := range v.Chapters {
		out.Chapters = append(out.Chapters, apigen.Chapter{StartMs: c.StartMs, Title: c.Title})
	}
	return out
}

// GetPlaySession returns one of the caller's play sessions.
func (s *Server) GetPlaySession(ctx context.Context, req apigen.GetPlaySessionRequestObject) (apigen.GetPlaySessionResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	v, err := s.d.Playback.Get(ctx, p, req.PlaySessionID)
	if err != nil {
		return nil, err
	}
	return apigen.GetPlaySession200JSONResponse(toPlaySession(v)), nil
}

// ListPlaySessions returns the caller's live play sessions on every device.
func (s *Server) ListPlaySessions(ctx context.Context, req apigen.ListPlaySessionsRequestObject) (apigen.ListPlaySessionsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	res, err := s.d.Playback.List(ctx, p, pg.Cursor, pg.Limit)
	if err != nil {
		return nil, err
	}
	out := apigen.ListPlaySessions200JSONResponse{Items: make([]apigen.PlaySession, 0, len(res.Sessions)), NextCursor: optStr(res.NextCursor)}
	for _, v := range res.Sessions {
		out.Items = append(out.Items, toPlaySession(v))
	}
	return out, nil
}

// ReportProgress records the playback position of a play session.
func (s *Server) ReportProgress(ctx context.Context, req apigen.ReportProgressRequestObject) (apigen.ReportProgressResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, badRequest("a request body is required")
	}
	if err := s.d.Playback.Progress(ctx, p, req.PlaySessionID, playback.ProgressReport{
		PositionMs: req.Body.PositionMs, State: string(req.Body.State),
	}); err != nil {
		return nil, err
	}
	return apigen.ReportProgress204Response{}, nil
}

// StopPlaySession ends a play session, recording the final position when
// given.
func (s *Server) StopPlaySession(ctx context.Context, req apigen.StopPlaySessionRequestObject) (apigen.StopPlaySessionResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	var pos *int64
	if req.Body != nil {
		pos = req.Body.PositionMs
	}
	if err := s.d.Playback.Stop(ctx, p, req.PlaySessionID, pos); err != nil {
		return nil, err
	}
	return apigen.StopPlaySession204Response{}, nil
}

// SetItemProgress sets the resume position by hand.
func (s *Server) SetItemProgress(ctx context.Context, req apigen.SetItemProgressRequestObject) (apigen.SetItemProgressResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, badRequest("a request body is required")
	}
	if req.Body.PositionMs < 0 {
		return nil, badRequest("position_ms must not be negative")
	}
	if req.Body.At != nil && *req.Body.At < 0 {
		return nil, badRequest("at must not be negative")
	}
	ud, err := s.d.Playback.SetItemProgressAt(ctx, p, req.ItemID, req.Body.PositionMs, req.Body.At)
	if err != nil {
		return nil, err
	}
	return apigen.SetItemProgress200JSONResponse(toUserData(ud)), nil
}

// sessionCheckInterval is how often an open event stream asks whether its
// auth session is still valid. Revocations close streams at once through
// the auth hook; this catches sessions that simply expired.
const sessionCheckInterval = time.Minute

// StreamEvents opens the caller's server-sent event stream. The stream is
// tied to the auth session, not to the access token it was opened with.
func (s *Server) StreamEvents(ctx context.Context, _ apigen.StreamEventsRequestObject) (apigen.StreamEventsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	sub := s.d.Events.Subscribe(p.UserID, p.SessionID, p.DeviceID)
	// A revocation committed between authentication and Subscribe fired
	// its hook before this stream existed; asking again after subscribing
	// closes that gap.
	ok, err := s.d.Auth.SessionActive(ctx, p.SessionID)
	if err != nil {
		sub.Close()
		return nil, err
	}
	if !ok {
		sub.Close()
		return nil, auth.ErrUnauthenticated
	}
	return eventStream{s: s, ctx: ctx, sub: sub, sessionID: p.SessionID}, nil
}

// eventStream writes a subscriber's events as the response.
type eventStream struct {
	s         *Server
	ctx       context.Context
	sub       *events.Subscriber
	sessionID string
}

// VisitStreamEventsResponse implements apigen.StreamEventsResponseObject.
func (e eventStream) VisitStreamEventsResponse(w http.ResponseWriter) error {
	ctx, cancel := context.WithCancel(e.ctx)
	defer cancel()
	go func() {
		t := time.NewTicker(sessionCheckInterval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-e.sub.Done():
				return
			case <-t.C:
				ok, err := e.s.d.Auth.SessionActive(ctx, e.sessionID)
				if err == nil && !ok {
					e.s.d.Events.CloseSession(e.sessionID)
					return
				}
			}
		}
	}()
	return events.Stream(ctx, w, e.sub, e.s.streamOpts)
}
