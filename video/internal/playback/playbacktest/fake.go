// Package playbacktest provides an in-process stand-in for the media
// worker's phase 2 to 4 calls, for tests of the playback service and the signed
// routes. It holds HLS jobs the way the worker does (by id, forgotten on
// delete or Forget) and records every call.
package playbacktest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"sync"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// FakeWorker implements playback.Worker.
type FakeWorker struct {
	mu sync.Mutex
	// segEncode is the encode the download jobs' segments are of
	// (SetSegmentEncode).
	segEncode int
	// KeyframeStepMs spaces the keyframes it reports (default 2000).
	KeyframeStepMs int64
	// DurationMs is the stream duration it reports (default 600000).
	DurationMs int64
	// VTT is the converted subtitle it returns.
	VTT string
	// Err, when set, is returned by every call. Set it with SetErr once
	// the fake is in use: background work of the service may be calling.
	Err error
	// JobErr, when set, is returned by init and segment requests for a job
	// that exists, and the job is then forgotten: the worker answers the
	// requests waiting on a failed job with its failure and removes it, so
	// the next request gets CodeJobNotFound. Set it with SetJobErr once the
	// fake is in use.
	JobErr error
	// KeyframesGate, when set, holds every Keyframes call until it is
	// closed (or the call's context ends): a worker slower than any
	// request deadline.
	// GOPBytes, when set, gives the bytes of the keyframe interval
	// starting at t (ms) in keyframe answers.
	GOPBytes      func(t int64) int64
	KeyframesGate chan struct{}
	// SubtitlesGate does the same for Subtitles calls.
	SubtitlesGate chan struct{}
	// ImageGate does the same for SubtitleImage calls.
	ImageGate chan struct{}
	// ImageData is the .sup or .sub SubtitleImage returns, and ImageIndex
	// the .idx of a VobSub answer (defaults: short fixed bytes).
	ImageData, ImageIndex []byte
	// RefuseCopyAudio makes every create of a copy-mode audio job fail
	// with CodeUnsupported, as the worker does when the audio does not
	// cover the first or last planned segment. Set it before use.
	RefuseCopyAudio bool
	// BusyTranscode makes init and segment requests of transcoding jobs
	// answer CodeBusy, as the worker does at its transcode cap. Set it
	// with SetBusyTranscode once the fake is in use.
	BusyTranscode bool
	// HealthGate, when set, holds every Health call until it is closed (or
	// the call's context ends): a worker too slow to answer.
	HealthGate chan struct{}

	// health is the answer of Health (no GPU by default), healthErr its
	// error; see SetHealth and SetHealthErr. A create with the nvenc
	// encoder is refused as unsupported unless health offers nvenc.
	health      worker.HealthInfo
	healthErr   error
	healthCalls int

	badRequests    []string
	jobs           map[string]worker.HLSJobRequest
	refusedCopies  int
	keyframeCalls  int
	keyframeReqs   []worker.KeyframesRequest
	subtitleCalls  int
	subtitlesReqs  []worker.SubtitlesRequest
	imageReqs      []worker.SubtitleImageRequest
	created        []string
	createdReqs    []worker.HLSJobRequest
	deleted        []string
	initCalls      int
	segmentCalls   int
	lastSegmentReq map[string]int
	stored         map[string][]int
}

// New returns a FakeWorker with the defaults.
func New() *FakeWorker {
	return &FakeWorker{
		KeyframeStepMs: 2000, DurationMs: 600_000, VTT: "WEBVTT\n\n00:00.000 --> 00:01.000\nhello\n",
		jobs: map[string]worker.HLSJobRequest{}, lastSegmentReq: map[string]int{}, stored: map[string][]int{},
		health: worker.HealthInfo{FFmpegVersion: "fake", FFprobeVersion: "fake"},
	}
}

func jobNotFound() error {
	return &worker.Error{Status: http.StatusNotFound, Code: worker.CodeJobNotFound, Message: "no such job"}
}

// wait holds a call at gate (when set) until it is closed or ctx ends.
func wait(ctx context.Context, gate chan struct{}) error {
	if gate == nil {
		return nil
	}
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// SetErr sets Err under the fake's lock.
func (f *FakeWorker) SetErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Err = err
}

// SetJobErr sets JobErr under the fake's lock.
func (f *FakeWorker) SetJobErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.JobErr = err
}

// SetBusyTranscode sets BusyTranscode under the fake's lock.
func (f *FakeWorker) SetBusyTranscode(busy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.BusyTranscode = busy
}

// SetHealth sets the hardware state Health reports, under the fake's
// lock. The hardware encoder it names (HealthVideo.Hardware) is also the
// only one whose creates are accepted, as on the worker.
func (f *FakeWorker) SetHealth(v worker.HealthVideo) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.health.Video = v
}

// SetDownloads sets the download encoder Health reports (nil: none, the
// default; HEVC creates are then refused as unsupported).
func (f *FakeWorker) SetDownloads(d *worker.HealthDownloads) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.health.Downloads = d
}

// SetStored sets the segments HLSStatus reports job id holding.
func (f *FakeWorker) SetStored(id string, stored []int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stored[id] = slices.Clone(stored)
}

// HLSStatus reports a known job's segments and those set with SetStored.
func (f *FakeWorker) HLSStatus(_ context.Context, id string) (*worker.HLSJobStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	req, ok := f.jobs[id]
	if !ok {
		return nil, jobNotFound()
	}
	return &worker.HLSJobStatus{ID: id, Segments: len(req.SegmentStartsMS), Stored: slices.Clone(f.stored[id])}, nil
}

// SetHealthErr makes Health fail with err (nil to answer again).
func (f *FakeWorker) SetHealthErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.healthErr = err
}

// Health reports the state set with SetHealth.
func (f *FakeWorker) Health(ctx context.Context) (*worker.HealthInfo, error) {
	f.mu.Lock()
	f.healthCalls++
	gate := f.HealthGate
	f.mu.Unlock()
	if err := wait(ctx, gate); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.Err != nil:
		return nil, f.Err
	case f.healthErr != nil:
		return nil, f.healthErr
	}
	h := f.health
	h.Roots = slices.Clone(f.health.Roots)
	if h.Downloads != nil {
		d := *h.Downloads
		h.Downloads = &d
	}
	return &h, nil
}

func busy() error {
	return &worker.Error{Status: http.StatusServiceUnavailable, Code: worker.CodeBusy, Message: "transcode cap reached"}
}

// transcoding reports whether a job re-encodes its video.
func transcoding(req worker.HLSJobRequest) bool {
	return req.Video != nil && (req.Video.Mode == worker.HLSVideoH264 || req.Video.Mode == worker.HLSVideoHEVC)
}

// maxStartMS is the latest planned start the worker accepts.
const maxStartMS = 7 * 24 * 3600 * 1000

// checkJob applies the contract's rules for a job request (internal/worker
// hls.go), so a server that sends a wrong one fails its test.
func checkJob(req worker.HLSJobRequest) string {
	n := len(req.SegmentStartsMS)
	if n == 0 || req.SegmentStartsMS[0] != 0 {
		return "segment starts must begin at 0"
	}
	if n > worker.MaxHLSSegments {
		return fmt.Sprintf("more than %d segments", worker.MaxHLSSegments)
	}
	// The worker refuses a planned start past a week.
	if req.SegmentStartsMS[n-1] > maxStartMS {
		return "a segment starts past a week"
	}
	if req.Group != "" && !worker.ValidJobID(req.Group) {
		return "group must be a UUID"
	}
	if req.Stream < 0 || req.Stream > 100_000 {
		return "stream out of range"
	}
	for i := 1; i < n; i++ {
		if req.SegmentStartsMS[i] <= req.SegmentStartsMS[i-1] {
			return "segment starts must increase"
		}
	}
	switch req.Kind {
	case worker.HLSKindAudio:
		if req.Audio == nil || req.Video != nil || req.TagHVC1 {
			return "an audio job takes audio and nothing for video"
		}
		return ""
	case worker.HLSKindVideo:
		if req.Audio != nil {
			return "a video job takes no audio"
		}
	default:
		return "unknown kind"
	}
	v := req.Video
	if v == nil {
		return ""
	}
	switch v.Mode {
	case worker.HLSVideoCopy:
		if *v != (worker.HLSVideo{Mode: worker.HLSVideoCopy}) {
			return "copy takes no other video field"
		}
		return ""
	case worker.HLSVideoH264:
		if v.CRF != 0 || v.Range != "" || v.Preset != "" {
			return "an H.264 transcode takes no crf, range or preset"
		}
	case worker.HLSVideoHEVC:
		switch {
		case !req.Download:
			return "an HEVC encode is a download's"
		case v.Encoder != "" && v.Encoder != worker.HLSEncoderSoftware:
			return "an HEVC encode is software"
		case v.BitRate != 0:
			return "an HEVC encode takes no bit rate"
		case v.CRF < worker.MinHLSVideoCRF || v.CRF > worker.MaxHLSVideoCRF:
			return "crf out of bounds"
		case v.Range != worker.HLSRangeSDR && v.Range != worker.HLSRangePQ && v.Range != worker.HLSRangeHLG:
			return "unknown range"
		case !slices.Contains(worker.X265Presets, v.Preset):
			return "unknown preset"
		}
	default:
		return "unknown video mode"
	}
	switch v.Encoder {
	case "", worker.HLSEncoderSoftware, worker.HLSEncoderNVENC, worker.HLSEncoderVAAPI, worker.HLSEncoderVideoToolbox:
	default:
		return "unknown encoder"
	}
	switch {
	case req.TagHVC1:
		return "a transcoding job cannot tag hvc1"
	case v.Width < 2 || v.Width > worker.MaxHLSVideoWidth || v.Width%2 != 0,
		v.Height < 2 || v.Height > worker.MaxHLSVideoHeight || v.Height%2 != 0:
		return fmt.Sprintf("picture %dx%d is not even or out of bounds", v.Width, v.Height)
	case v.Mode == worker.HLSVideoH264 && (v.BitRate < worker.MinHLSVideoBitRate || v.BitRate > worker.MaxHLSVideoBitRate):
		return fmt.Sprintf("bit rate %d out of bounds", v.BitRate)
	case v.Mode == worker.HLSVideoHEVC && v.MaxRate < worker.MinHLSVideoBitRate:
		return fmt.Sprintf("max rate %d out of bounds", v.MaxRate)
	case v.MaxRate < v.BitRate || v.MaxRate > worker.MaxHLSVideoBitRate:
		return fmt.Sprintf("max rate %d under the bit rate or out of bounds", v.MaxRate)
	}
	if n > 1 {
		step := req.SegmentStartsMS[1]
		if step < worker.MinHLSVideoStepMS || step > worker.MaxHLSVideoStepMS {
			return fmt.Sprintf("segment step %d ms out of bounds", step)
		}
		for i, t := range req.SegmentStartsMS {
			if t != int64(i)*step {
				return "segment starts of a transcoding job must be uniform"
			}
		}
	}
	return ""
}

// Keyframes reports evenly spaced keyframes.
func (f *FakeWorker) Keyframes(ctx context.Context, req worker.KeyframesRequest) (*worker.KeyframesResult, error) {
	f.mu.Lock()
	f.keyframeCalls++
	f.keyframeReqs = append(f.keyframeReqs, req)
	gate := f.KeyframesGate
	f.mu.Unlock()
	if err := wait(ctx, gate); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	var times, gop []int64
	for t := int64(0); t < f.DurationMs; t += f.KeyframeStepMs {
		times = append(times, t)
		if f.GOPBytes != nil {
			gop = append(gop, f.GOPBytes(t))
		}
	}
	return &worker.KeyframesResult{TimesMS: times, DurationMS: f.DurationMs, GOPBytes: gop}, nil
}

// Subtitle returns VTT.
func (f *FakeWorker) Subtitle(_ context.Context, _ worker.SubtitleRequest) (*worker.SubtitleResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.subtitleCalls++
	if f.Err != nil {
		return nil, f.Err
	}
	return &worker.SubtitleResult{VTT: f.VTT}, nil
}

// SubtitleImage answers with ImageData, as PGS unless the request names a
// .sub file or an embedded stream while ImageIndex is set.
func (f *FakeWorker) SubtitleImage(ctx context.Context, req worker.SubtitleImageRequest) (*worker.SubtitleImage, error) {
	f.mu.Lock()
	f.imageReqs = append(f.imageReqs, req)
	gate := f.ImageGate
	f.mu.Unlock()
	if err := wait(ctx, gate); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	data := f.ImageData
	if data == nil {
		data = []byte("PG fake sup")
	}
	res := &worker.SubtitleImage{Format: worker.SubtitleImagePGS, DataSize: int64(len(data)), Data: io.NopCloser(bytes.NewReader(data))}
	if f.ImageIndex != nil {
		res.Format, res.Index = worker.SubtitleImageVobSub, f.ImageIndex
	}
	return res, nil
}

// Subtitles returns VTT for every requested stream, in request order.
func (f *FakeWorker) Subtitles(ctx context.Context, req worker.SubtitlesRequest) (*worker.SubtitlesResult, error) {
	f.mu.Lock()
	f.subtitlesReqs = append(f.subtitlesReqs, req)
	gate := f.SubtitlesGate
	f.mu.Unlock()
	if err := wait(ctx, gate); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	out := &worker.SubtitlesResult{}
	for _, st := range req.Streams {
		out.Subtitles = append(out.Subtitles, worker.SubtitleTrack{Stream: st, VTT: f.VTT})
	}
	return out, nil
}

// HLSCreate stores the job; an existing id with another request is a
// conflict, as on the worker. A request that breaks the contract is
// CodeBadRequest and counted in Counts.BadRequests.
func (f *FakeWorker) HLSCreate(_ context.Context, id string, req worker.HLSJobRequest) (*worker.HLSJobInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return nil, f.Err
	}
	if why := checkJob(req); why != "" {
		f.badRequests = append(f.badRequests, why)
		return nil, &worker.Error{Status: http.StatusBadRequest, Code: worker.CodeBadRequest, Message: why}
	}
	if req.Video != nil && req.Video.Mode == worker.HLSVideoHEVC && f.health.Downloads == nil {
		return nil, &worker.Error{Status: http.StatusUnprocessableEntity, Code: worker.CodeUnsupported,
			Message: "this worker cannot encode downloads"}
	}
	if req.Video != nil && worker.IsHardwareEncoder(req.Video.Encoder) {
		if enc, _ := f.health.Video.Hardware(); enc != req.Video.Encoder {
			return nil, &worker.Error{Status: http.StatusUnprocessableEntity, Code: worker.CodeUnsupported,
				Message: "the " + req.Video.Encoder + " encoder is not available"}
		}
	}
	if f.RefuseCopyAudio && req.Audio != nil && req.Audio.Mode == worker.HLSAudioCopy {
		f.refusedCopies++
		return nil, &worker.Error{Status: http.StatusUnprocessableEntity, Code: worker.CodeUnsupported,
			Message: "the audio stream does not cover the video; use a converting mode"}
	}
	if old, ok := f.jobs[id]; ok && !SameJob(old, req) {
		return nil, &worker.Error{Status: http.StatusConflict, Code: worker.CodeConflict, Message: "different request"}
	}
	f.jobs[id] = req
	f.created = append(f.created, id)
	f.createdReqs = append(f.createdReqs, req)
	return &worker.HLSJobInfo{ID: id, Segments: len(req.SegmentStartsMS)}, nil
}

// SameJob reports whether two create requests are the same job, as the
// worker judges a create for an id it holds: by value (the video and
// audio parts compared through their pointers), a copy-mode video part
// the same as none, and an empty encoder the same as software.
func SameJob(a, b worker.HLSJobRequest) bool {
	type scalars struct {
		root, path, kind, group string
		stream                  int
		tagHVC1                 bool
	}
	video := func(v *worker.HLSVideo) *worker.HLSVideo {
		if v == nil || v.Mode == worker.HLSVideoCopy {
			return nil
		}
		c := *v
		if c.Encoder == "" {
			c.Encoder = worker.HLSEncoderSoftware
		}
		return &c
	}
	ka := scalars{a.Root, a.Path, a.Kind, a.Group, a.Stream, a.TagHVC1}
	kb := scalars{b.Root, b.Path, b.Kind, b.Group, b.Stream, b.TagHVC1}
	va, vb := video(a.Video), video(b.Video)
	switch {
	case ka != kb || !slices.Equal(a.SegmentStartsMS, b.SegmentStartsMS):
		return false
	case (va == nil) != (vb == nil) || va != nil && *va != *vb:
		return false
	case (a.Audio == nil) != (b.Audio == nil) || a.Audio != nil && *a.Audio != *b.Audio:
		return false
	}
	return true
}

// HLSInit returns "init:<id>" for a known job.
func (f *FakeWorker) HLSInit(_ context.Context, id string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.initCalls++
	if f.Err != nil {
		return nil, f.Err
	}
	req, ok := f.jobs[id]
	if !ok {
		return nil, jobNotFound()
	}
	if f.BusyTranscode && transcoding(req) {
		return nil, busy()
	}
	if f.JobErr != nil {
		delete(f.jobs, id)
		return nil, f.JobErr
	}
	return []byte("init:" + id), nil
}

// HLSSegment returns "seg:<id>:<n>" for a known job and segment.
func (f *FakeWorker) HLSSegment(_ context.Context, id string, n int) (io.ReadCloser, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.segmentCalls++
	if f.Err != nil {
		return nil, 0, f.Err
	}
	req, ok := f.jobs[id]
	if !ok {
		return nil, 0, jobNotFound()
	}
	if f.BusyTranscode && transcoding(req) {
		return nil, 0, busy()
	}
	if f.JobErr != nil {
		delete(f.jobs, id)
		return nil, 0, f.JobErr
	}
	if n < 0 || n >= len(req.SegmentStartsMS) {
		return nil, 0, &worker.Error{Status: http.StatusNotFound, Code: worker.CodeNotFound, Message: "no such segment"}
	}
	f.lastSegmentReq[id] = n
	b := []byte(fmt.Sprintf("seg:%s:%d", id, n))
	if !req.Download {
		return io.NopCloser(bytes.NewReader(b)), int64(len(b)), nil
	}
	// A download job's segment carries a tag of its bytes, as the
	// worker's; another encode (SetSegmentEncode) has other bytes.
	if f.segEncode > 0 {
		b = fmt.Appendf(b, ":encode%d", f.segEncode)
	}
	sum := sha256.Sum256(b)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	return worker.TaggedBody(io.NopCloser(bytes.NewReader(b)), etag), int64(len(b)), nil
}

// SetSegmentEncode makes the download jobs' segments those of encode n
// from now on (0, the default, is the first): other bytes, other tags, as
// a segment encoded again after an eviction or a worker restart.
func (f *FakeWorker) SetSegmentEncode(n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.segEncode = n
}

// HLSDelete forgets a job.
func (f *FakeWorker) HLSDelete(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.Err != nil {
		return f.Err
	}
	delete(f.jobs, id)
	f.deleted = append(f.deleted, id)
	return nil
}

// Forget drops every job, as a restarted or idle worker would.
func (f *FakeWorker) Forget() {
	f.mu.Lock()
	defer f.mu.Unlock()
	clear(f.jobs)
}

// Job returns the request of a live job.
func (f *FakeWorker) Job(id string) (worker.HLSJobRequest, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.jobs[id]
	return r, ok
}

// LiveJobs returns the ids of the jobs that exist, sorted.
func (f *FakeWorker) LiveJobs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := slices.Collect(maps.Keys(f.jobs))
	slices.Sort(ids)
	return ids
}

// Counts reports how often each call was made.
type Counts struct {
	Keyframes, Subtitle, Init, Segment int
	Created, Deleted                   []string
	// CreatedReqs are the accepted create requests, in Created's order.
	CreatedReqs []worker.HLSJobRequest
	// Health counts Health calls.
	Health int
	// KeyframesReqs, SubtitlesReqs and ImageReqs are the requests of
	// those calls.
	KeyframesReqs []worker.KeyframesRequest
	SubtitlesReqs []worker.SubtitlesRequest
	ImageReqs     []worker.SubtitleImageRequest
	// RefusedCopies counts copy-mode audio creates refused under
	// RefuseCopyAudio.
	RefusedCopies int
	// BadRequests lists why each create that broke the contract was
	// refused.
	BadRequests []string
}

// Counts returns the calls so far.
func (f *FakeWorker) Counts() Counts {
	f.mu.Lock()
	defer f.mu.Unlock()
	return Counts{
		Keyframes: f.keyframeCalls, Subtitle: f.subtitleCalls, Init: f.initCalls, Segment: f.segmentCalls,
		Created: slices.Clone(f.created), Deleted: slices.Clone(f.deleted),
		KeyframesReqs: slices.Clone(f.keyframeReqs), SubtitlesReqs: slices.Clone(f.subtitlesReqs), RefusedCopies: f.refusedCopies,
		BadRequests: slices.Clone(f.badRequests), CreatedReqs: slices.Clone(f.createdReqs), Health: f.healthCalls,
		ImageReqs: slices.Clone(f.imageReqs),
	}
}
