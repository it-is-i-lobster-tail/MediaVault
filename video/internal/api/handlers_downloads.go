package api

import (
	"context"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback"
)

// Download grants (docs/downloads.md). The grant work is the playback
// service's; these handlers check the request's shape and map the types.
// The media of a grant is served by the signed /dl/ route (signed.go).

// downloadSettings is what ServerInfo reports.
func (s *Server) downloadSettings() apigen.DownloadSettings {
	d := s.d.Playback.DownloadSettings()
	out := apigen.DownloadSettings{
		Enabled: d.Enabled, Hdr: d.LossyHDR, MaxPerDevice: int32(d.MaxPerDevice), Levels: []apigen.DownloadLevel{},
	}
	for _, l := range d.Levels {
		out.Levels = append(out.Levels, apigen.DownloadLevel(l))
	}
	return out
}

// downloadStatus is ServerStatus.downloads. The worker's encode and cache
// numbers come from its health (cached for a few seconds) and are absent
// when it has no download encoder or does not answer.
func (s *Server) downloadStatus(ctx context.Context) apigen.DownloadStatus {
	out := apigen.DownloadStatus{Enabled: s.d.Playback.DownloadSettings().Enabled}
	if w := s.d.Playback.DownloadWorkerStatus(ctx); w != nil {
		running, maxEnc := int32(w.RunningEncodes), int32(w.MaxEncodes)
		cache, cacheMax := w.CacheBytes, w.CacheMaxBytes
		out.RunningEncodes, out.MaxEncodes, out.CacheBytes, out.CacheMaxBytes = &running, &maxEnc, &cache, &cacheMax
	}
	live, preparing, err := s.d.Playback.DownloadCounts(ctx)
	if err != nil {
		s.log.WarnContext(ctx, "api: count download grants", "error", err)
		return out
	}
	out.LiveGrants, out.PreparingGrants = live, preparing
	return out
}

// GetDownloadOptions lists what each level would deliver for a file.
func (s *Server) GetDownloadOptions(ctx context.Context, req apigen.GetDownloadOptionsRequestObject) (apigen.GetDownloadOptionsResponseObject, error) {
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
	o, err := s.d.Playback.GetDownloadOptions(ctx, p, b.ItemID, deref(b.MediaFileID), fromCapabilities(b.Capabilities))
	if err != nil {
		return nil, err
	}
	return apigen.GetDownloadOptions200JSONResponse(toDownloadOptions(o)), nil
}

// CreateDownload makes a download grant for the calling device.
func (s *Server) CreateDownload(ctx context.Context, req apigen.CreateDownloadRequestObject) (apigen.CreateDownloadResponseObject, error) {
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
	if !b.Level.Valid() {
		return nil, badRequest("level holds an unknown value " + quoteShort(string(b.Level)))
	}
	if err := checkCapabilities(b.Capabilities); err != nil {
		return nil, err
	}
	dr := playback.DownloadRequest{
		ItemID: b.ItemID, MediaFileID: deref(b.MediaFileID), Capabilities: fromCapabilities(b.Capabilities),
		Choice: playback.DownloadChoice{Level: string(b.Level)},
	}
	if b.DynamicRange != nil {
		if !b.DynamicRange.Valid() {
			return nil, badRequest("dynamic_range holds an unknown value " + quoteShort(string(*b.DynamicRange)))
		}
		dr.Choice.DynamicRange = string(*b.DynamicRange)
	}
	if a := b.Audio; a != nil {
		if a.Mode != nil {
			if !a.Mode.Valid() {
				return nil, badRequest("audio.mode holds an unknown value " + quoteShort(string(*a.Mode)))
			}
			dr.Choice.AudioMode = string(*a.Mode)
		}
		if a.Streams != nil {
			switch n := len(*a.Streams); {
			case n == 0:
				return nil, badRequest("audio.streams must name at least one stream (leave it out for every stream)")
			case n > 64:
				return nil, badRequest("audio.streams holds too many entries")
			}
			dr.Choice.AudioStreams = make([]int, 0, len(*a.Streams))
			for _, st := range *a.Streams {
				if st < 0 {
					return nil, badRequest("audio.streams must not hold a negative index")
				}
				dr.Choice.AudioStreams = append(dr.Choice.AudioStreams, int(st))
			}
		}
	}
	if b.Subtitles != nil {
		if len(*b.Subtitles) > 256 {
			return nil, badRequest("subtitles holds too many entries")
		}
		dr.Subtitles = append([]string{}, *b.Subtitles...)
	}
	d, err := s.d.Playback.CreateDownload(ctx, p, dr)
	if err != nil {
		return nil, err
	}
	return apigen.CreateDownload201JSONResponse(toDownload(d)), nil
}

// ListDownloads lists the calling device's grants, newest first.
func (s *Server) ListDownloads(ctx context.Context, req apigen.ListDownloadsRequestObject) (apigen.ListDownloadsResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	pg, err := page(req.Params.Cursor, req.Params.Limit)
	if err != nil {
		return nil, err
	}
	res, err := s.d.Playback.ListDownloads(ctx, p, pg.Cursor, pg.Limit)
	if err != nil {
		return nil, err
	}
	out := apigen.ListDownloads200JSONResponse{Items: make([]apigen.Download, 0, len(res.Downloads)), NextCursor: optStr(res.NextCursor)}
	for _, d := range res.Downloads {
		out.Items = append(out.Items, toDownload(d))
	}
	return out, nil
}

// GetDownload returns one of the calling device's grants.
func (s *Server) GetDownload(ctx context.Context, req apigen.GetDownloadRequestObject) (apigen.GetDownloadResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	d, err := s.d.Playback.GetDownload(ctx, p, req.DownloadID)
	if err != nil {
		return nil, err
	}
	return apigen.GetDownload200JSONResponse(toDownload(d)), nil
}

// DeleteDownload ends and deletes one of the calling device's grants.
func (s *Server) DeleteDownload(ctx context.Context, req apigen.DeleteDownloadRequestObject) (apigen.DeleteDownloadResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	if err := s.d.Playback.DeleteDownload(ctx, p, req.DownloadID); err != nil {
		return nil, err
	}
	return apigen.DeleteDownload204Response{}, nil
}

// RenewDownload moves a live grant's expiry; its URL stays.
func (s *Server) RenewDownload(ctx context.Context, req apigen.RenewDownloadRequestObject) (apigen.RenewDownloadResponseObject, error) {
	p, err := principal(ctx)
	if err != nil {
		return nil, err
	}
	d, err := s.d.Playback.RenewDownload(ctx, p, req.DownloadID)
	if err != nil {
		return nil, err
	}
	return apigen.RenewDownload200JSONResponse(toDownload(d)), nil
}

// toDownload maps a grant; its tracks are a play session's.
func toDownload(d playback.Download) apigen.Download {
	ps := toPlaySession(playback.View{
		Session: playback.Session{Plan: playback.Plan{Part: d.Part}}, Video: d.Video,
		AudioTracks: d.AudioTracks, SubtitleTracks: d.SubtitleTracks, Chapters: d.Chapters,
	})
	out := apigen.Download{
		ID: d.ID, ItemID: d.ItemID, MediaFileID: d.MediaFileID, DeviceID: d.DeviceID,
		Level: apigen.DownloadLevel(d.Level), AudioMode: apigen.DownloadAudioMode(d.AudioMode),
		DynamicRange: apigen.DownloadDynamicRange(d.DynamicRange), State: apigen.DownloadState(d.State),
		CreatedAt: d.CreatedAt, ExpiresAt: d.ExpiresAt, EndedAt: d.EndedAt, EstimatedBytes: d.EstimatedBytes,
		URL: optStr(d.URL), DurationMs: d.DurationMs, SourceMissing: d.SourceMissing,
		PartIndex: int32(d.Part.Index), PartCount: int32(d.Part.Count), PartOffsetMs: d.Part.OffsetMs,
		NextMediaFileID: optStr(d.Part.NextMediaFileID),
		Video:           ps.Video, AudioTracks: ps.AudioTracks, SubtitleTracks: ps.SubtitleTracks, Chapters: ps.Chapters,
	}
	if d.FailureCode != "" {
		fc := apigen.DownloadFailureCode(d.FailureCode)
		out.FailureCode = &fc
	}
	if d.RevokedReason != "" {
		rr := apigen.DownloadRevokedReason(d.RevokedReason)
		out.RevokedReason = &rr
	}
	if d.TotalSegments != nil {
		n := int32(*d.TotalSegments)
		out.TotalSegments = &n
	}
	if d.EncodedSegments != nil {
		n := int32(*d.EncodedSegments)
		out.EncodedSegments = &n
	}
	return out
}

func toDownloadOptions(o playback.DownloadOptions) apigen.DownloadOptions {
	ps := toPlaySession(playback.View{SubtitleTracks: o.SubtitleTracks})
	out := apigen.DownloadOptions{
		ItemID: o.ItemID, MediaFileID: o.MediaFileID, DurationMs: o.DurationMs,
		PartIndex: int32(o.Part.Index), PartCount: int32(o.Part.Count), PartOffsetMs: o.Part.OffsetMs,
		NextMediaFileID: optStr(o.Part.NextMediaFileID), SubtitleTracks: ps.SubtitleTracks,
		Levels: make([]apigen.DownloadLevelOption, 0, len(o.Levels)), Audio: make([]apigen.DownloadAudioOption, 0, len(o.Audio)),
	}
	for _, l := range o.Levels {
		lo := apigen.DownloadLevelOption{Level: apigen.DownloadLevel(l.Level), Available: l.Available}
		if l.Reason != "" {
			r := apigen.DownloadUnavailableReason(l.Reason)
			lo.Reason = &r
		}
		if v := l.Video; v != nil {
			vo := &apigen.DownloadVideoOption{
				Codec: apigen.VideoCodec(v.Codec), Delivery: apigen.VideoDelivery(v.Delivery), Hdr: apigen.VideoRange(v.HDR),
				Width: int32(v.Width), Height: int32(v.Height), Profile: optStr(v.Profile),
				BitRate: optPosI64(v.BitRate), MaxBitRate: optPosI64(v.MaxBitRate), BitDepth: optPosI32(v.BitDepth),
			}
			lo.Video = vo
			lo.VideoEstimatedBytes = optPosI64(l.VideoBytes)
			lo.EstimatedBytes = optPosI64(l.Bytes)
		}
		out.Levels = append(out.Levels, lo)
	}
	for _, a := range o.Audio {
		ao := apigen.DownloadAudioOption{
			Stream: int32(a.Stream), SourceCodec: a.SourceCodec, Channels: int32(a.Channels), Default: a.Default,
			Language: optStr(a.Language), Title: optStr(a.Title), Name: a.Name,
			Modes: make([]apigen.DownloadAudioModeOption, 0, len(a.Modes)),
		}
		for _, m := range a.Modes {
			ao.Modes = append(ao.Modes, apigen.DownloadAudioModeOption{
				Mode: apigen.DownloadAudioMode(m.Mode), Codec: apigen.AudioCodec(m.Codec), Channels: int32(m.Channels),
				Delivery: apigen.AudioDelivery(m.Delivery), BitRate: optPosI64(m.BitRate), EstimatedBytes: m.Bytes,
			})
		}
		out.Audio = append(out.Audio, ao)
	}
	return out
}
