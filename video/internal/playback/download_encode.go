package playback

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/playback/playbackdb"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// EncodePlan is an encoded download's x265 settings. They are copied from
// the worker's health when the grant is made and sent on every create of
// its job, so every run of the grant encodes alike (and writes the same
// init segment) even if the worker is reconfigured meanwhile. The x265
// build itself is not pinned: a worker image with another libx265 could
// write different bytes for the same settings, so an upgrade of the
// worker image during a download may break that download's splice.
type EncodePlan struct {
	CRF    int    `json:"crf"`
	Preset string `json:"preset"`
	// Range is worker.HLSRangeSDR, HLSRangePQ or HLSRangeHLG.
	Range string `json:"range"`
}

// decideEncoded plans an encoded level: one HEVC variant (v0) at the
// level's size (the display picture's shorter side at the level's lines,
// never upscaled), CRF under the level's peak (its ceiling, or lower for a
// source whose video is smaller: encodedPeak) with worker.EncodeBufSize of
// buffer, Main for SDR and Main 10 for PQ and HLG,
// the level from worker.PickHEVCLevel (which the worker writes too) and
// CODECS from worker.HEVCCodecs. Its segments are the fixed 6 s plan of a
// transcode (FixedSegments), ending with the video. Audio is the caller's.
func decideEncoded(probe *worker.ProbeResult, caps Capabilities, choice DownloadChoice, set DownloadSettings, gopBytes int64, enc *worker.HealthDownloads) (Plan, error) {
	reason, vo := encodedOption(choice.Level, probe, caps, choice.DynamicRange, set, gopBytes, enc)
	if reason != "" {
		return Plan{}, &DownloadUnavailableError{Reason: reason, Detail: unavailableDetail(reason)}
	}
	if vo == nil || enc == nil {
		// encodedOption answers available only with both.
		return Plan{}, &DownloadUnavailableError{Reason: UnavailableEncoderUnavailable, Detail: unavailableDetail(UnavailableEncoderUnavailable)}
	}
	v := pickVideo(probe.Video)
	rng, videoRange, profile, name := worker.HLSRangeSDR, "SDR", worker.HEVCMain, "Main"
	switch vo.HDR {
	case worker.HDR10:
		rng, videoRange, profile, name = worker.HLSRangePQ, "PQ", worker.HEVCMain10, "Main 10"
	case worker.HDRHLG:
		rng, videoRange, profile, name = worker.HLSRangeHLG, "HLG", worker.HEVCMain10, "Main 10"
	}
	maxRate := vo.MaxBitRate
	buf := int64(worker.EncodeBufSize(int(maxRate)))
	idc := worker.PickHEVCLevel(vo.Width, vo.Height, v.FrameRate, int(maxRate), int(buf))
	codecs := worker.HEVCCodecs(profile, idc)
	crf := enc.CRF[choice.Level]
	if crf < 1 || crf > worker.MaxHLSVideoCRF || !slices.Contains(worker.X265Presets, enc.Preset) {
		return Plan{}, &DownloadUnavailableError{Reason: UnavailableEncoderUnavailable, Detail: unavailableDetail(UnavailableEncoderUnavailable)}
	}
	vv := VideoVariant{
		Name: VariantRendition(0), Width: vo.Width, Height: vo.Height, BitRate: vo.BitRate, MaxBitRate: maxRate,
		FrameRate: v.FrameRate, Codecs: codecs, BufSize: buf,
	}
	vp := VideoPlan{
		Stream: v.Index, Codec: "hevc", Profile: name, Width: vo.Width, Height: vo.Height, FrameRate: v.FrameRate,
		BitDepth: vo.BitDepth, HDR: vo.HDR, VideoRange: videoRange, BitRate: vo.BitRate, Codecs: codecs,
		Delivery: DeliveryTranscode, SourceCodec: strings.ToLower(v.Codec), SourceWidth: v.Width, SourceHeight: v.Height,
		Deinterlace: v.Interlaced, EndMs: videoEndMs(v, probe), Encoder: EncoderSoftware,
		Encode: &EncodePlan{CRF: crf, Preset: enc.Preset, Range: rng},
	}
	if _, err := FixedSegments(vp.EndMs); err != nil {
		return Plan{}, &DownloadUnavailableError{Reason: UnavailableVideoUnsupported, Detail: fmt.Sprintf("video_unsupported: %v", err)}
	}
	p := Plan{
		Mode: ModeHLS, Container: normContainer(strings.ToLower(probe.Container)), DurationMs: probe.DurationMS,
		Video: vp, Variants: []VideoVariant{vv}, SelectedAudio: -1, Subtitles: []SubtitlePlan{},
	}
	audio := make([]AudioPlan, 0, len(probe.Audio))
	for _, a := range probe.Audio {
		audio = append(audio, AudioPlan{Stream: a.Index, Codec: a.Codec, Profile: a.Profile, Channels: a.Channels, Language: a.Language, Title: a.Title})
	}
	nameAudio(audio)
	p.Audio = audio // names only; DecideDownload replaces the renditions
	for _, c := range probe.Chapters {
		p.Chapters = append(p.Chapters, ChapterPlan{StartMs: max(c.StartMS, 0), Title: c.Title})
	}
	return p, nil
}

// downloadEncoder is the worker's download encoder from its health answer
// (cached like the transcode offer's, HealthCacheTTL), nil when the worker
// has none or did not answer: the encoded levels are then
// encoder_unavailable. Called outside every transaction.
func (s *Service) downloadEncoder(ctx context.Context) *worker.HealthDownloads {
	s.encCache.mu.Lock()
	gen := s.encCache.gen
	s.encCache.mu.Unlock()
	info, ok := s.readHealth(ctx, gen)
	if !ok {
		return nil
	}
	return info.Downloads
}

// DownloadWorkerStatus is the worker's download encode state for admin
// status; nil when the worker has no download encoder or did not answer.
func (s *Service) DownloadWorkerStatus(ctx context.Context) *worker.HealthDownloads {
	return s.downloadEncoder(ctx)
}

// dlEncodedMax bounds the grants whose encode progress is remembered. An
// entry goes when its grant ends (finishDownloads); past the bound, the
// entry updated least recently makes room (the worker's status refills it
// when that grant is read again).
const dlEncodedMax = 10_000

// encodedCount is one grant's remembered count of leading encoded
// segments and when it last changed.
type encodedCount struct {
	n  int
	at time.Time
}

// encodedStatusWait bounds the worker status calls of one grant view.
const encodedStatusWait = time.Second

// noteEncoded raises grant id's count of leading encoded segments: by
// segment n having been served (only when it is the next one: the count
// is contiguous from the start), and then by the segments the worker
// holds (stored, ascending). It returns the count.
func (s *Service) noteEncoded(id string, n int, stored []int) int {
	s.dlEncMu.Lock()
	defer s.dlEncMu.Unlock()
	c, ok := s.dlEncoded[id]
	if !ok && len(s.dlEncoded) >= dlEncodedMax {
		var oldest string
		for k, v := range s.dlEncoded {
			if oldest == "" || v.at.Before(s.dlEncoded[oldest].at) {
				oldest = k
			}
		}
		delete(s.dlEncoded, oldest)
	}
	k := c.n
	if n >= 0 && n <= k {
		k = max(k, n+1)
	}
	for _, x := range stored {
		if x == k {
			k++
		}
	}
	if !ok || k != c.n {
		c.at = s.now()
	}
	c.n = k
	s.dlEncoded[id] = c
	return k
}

// encodedNoted is grant id's remembered count, without remembering it.
func (s *Service) encodedNoted(id string) int {
	s.dlEncMu.Lock()
	defer s.dlEncMu.Unlock()
	return s.dlEncoded[id].n
}

// forgetEncoded drops grant id's count: it ended.
func (s *Service) forgetEncoded(id string) {
	s.dlEncMu.Lock()
	defer s.dlEncMu.Unlock()
	delete(s.dlEncoded, id)
}

// fillEncoded sets EncodedSegments of the encoded grants among ds: for a
// live, ready one from what was served and what the worker holds now,
// asking the worker (within encodedStatusWait for all of them together; a
// worker that does not answer leaves what is remembered); for any other,
// what is remembered, without remembering it. plans are ds's plans.
func (s *Service) fillEncoded(ctx context.Context, ds []Download, plans []Plan) {
	var wctx context.Context
	for i := range ds {
		d, p := &ds[i], plans[i]
		if p.Video.Encode == nil || d.TotalSegments == nil {
			continue
		}
		if d.URL == "" || d.State != DownloadReady {
			k := min(s.encodedNoted(d.ID), *d.TotalSegments)
			d.EncodedSegments = &k
			continue
		}
		if wctx == nil {
			var cancel context.CancelFunc
			wctx, cancel = context.WithTimeout(ctx, encodedStatusWait)
			defer cancel()
		}
		var stored []int
		if st, err := s.w.HLSStatus(wctx, p.Jobs[VariantRendition(0)]); err == nil {
			stored = st.Stored
		}
		k := min(s.noteEncoded(d.ID, -1, stored), *d.TotalSegments)
		d.EncodedSegments = &k
	}
}

// encodeFailed fails an encoded grant (encode_failed) whose video the
// worker gave a verdict on: x265 failed on this file, and would again. A
// worker that has stopped offering a download encoder (an image without
// libx265) refuses every encode, which says nothing about the file: the
// grant is then left as it is, and encodeFailed reports false.
func (s *Service) encodeFailed(sess Session) bool {
	ctx, cancel := context.WithTimeout(context.Background(), cleanupTimeout)
	defer cancel()
	if s.downloadEncoder(ctx) == nil {
		return false
	}
	b, err := json.Marshal(sess.Plan)
	if err != nil {
		return true
	}
	row := playbackdb.Download{ID: sess.ID, UserID: sess.UserID, DeviceID: sess.DeviceID, Plan: string(b)}
	if err := s.failDownload(ctx, row, FailureEncodeFailed); err != nil {
		s.log.WarnContext(ctx, "playback: fail encoded download", "download_id", sess.ID, "err", err)
		return true
	}
	s.log.WarnContext(ctx, "playback: the encode of a download failed; the grant failed", "download_id", sess.ID, "media_file_id", sess.MediaFileID)
	return true
}
