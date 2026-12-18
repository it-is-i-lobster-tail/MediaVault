package worker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Keyframe index, HLS jobs, subtitle conversion. A job copies or transcodes
// the video stream, or copies or converts one audio stream.
//
// Timeline. Every time in this file is in milliseconds on the file's own
// presentation timeline shifted so that the file's start is 0 (ffprobe's
// format start_time is subtracted). Keyframe times, segment start times and
// the media timestamps inside the produced segments all use that timeline:
// the first sample of segment n carries the time SegmentStartsMS[n] (to
// within one frame for video, one audio frame for audio). MediaVault builds the
// playlists from the same numbers, so they must agree with the media.

// API paths added in phase 2.
const (
	PathKeyframes = "/v1/keyframes"
	PathSubtitle  = "/v1/subtitle"
	// PathSubtitles converts several text subtitle streams of one file in
	// one read of the file (SubtitlesRequest).
	PathSubtitles = "/v1/subtitles"
	// PathHLSJobs is the collection; a job lives at PathHLSJobs + "/" + id:
	//
	//	PUT    /v1/hls/jobs/{id}                create (idempotent for an equal request)
	//	GET    /v1/hls/jobs/{id}/init.mp4       the fMP4 initialisation segment
	//	GET    /v1/hls/jobs/{id}/segments/{n}   media segment n (0-based), blocks until ready
	//	DELETE /v1/hls/jobs/{id}                stop and remove (idempotent)
	PathHLSJobs = "/v1/hls/jobs"
)

// Error codes added in phase 2.
const (
	// CodeJobNotFound: no such HLS job (never created, idle-expired,
	// deleted, failed, or the worker restarted). MediaVault re-creates the job
	// with the same request and retries once.
	//
	// A job whose ffmpeg fails (a stall, a broken file, a segment that does
	// not start where it was planned) answers the requests waiting on it at
	// that moment with the failure, then is removed: its process is killed,
	// its scratch files are deleted and its slot under the job cap is freed.
	// Later requests for the id therefore get CodeJobNotFound, and a create
	// with the same id makes a fresh job, so a transient fault costs one
	// re-create rather than the rendition for the rest of the play session.
	CodeJobNotFound = "job_not_found"
	// CodeConflict: a job with this id exists with a different request.
	CodeConflict = "conflict"
)

// Limits shared by both sides.
const (
	// MaxKeyframes caps KeyframesResult.TimesMS; a file with more is
	// CodeUnsupported.
	MaxKeyframes = 400_000
	// MaxHLSSegments caps HLSJobRequest.SegmentStartsMS.
	MaxHLSSegments = 100_000
	// MaxSubtitleBytes caps the WebVTT a subtitle job returns; larger is
	// CodeUnsupported. It applies to each track of a SubtitlesResult too.
	MaxSubtitleBytes = 8 << 20
	// MaxSubtitleStreams caps SubtitlesRequest.Streams.
	MaxSubtitleStreams = 64
	// MaxSubtitlesBytes caps the WebVTT of all tracks of one
	// SubtitlesResult together; larger is CodeUnsupported.
	MaxSubtitlesBytes = 16 << 20
	// MaxHLSSegmentBytes caps one media segment the client will read.
	MaxHLSSegmentBytes = 512 << 20
	// MaxHLSInitBytes caps an initialisation segment.
	MaxHLSInitBytes = 4 << 20
)

// PriorityInteractive is the KeyframesRequest.Priority of a call a player
// is waiting on.
const PriorityInteractive = "interactive"

// KeyframesRequest asks for the keyframe index of one video stream.
type KeyframesRequest struct {
	Root string `json:"root"`
	Path string `json:"path"`
	// Stream is the video stream's index as reported by ProbeResult.
	Stream int `json:"stream"`
	// Priority is "" (the default: the call shares the worker's job slots
	// with scan-time probe and image jobs) or PriorityInteractive (the call
	// takes a slot of the worker's small separate pool for calls a player
	// waits on, so a library scan does not hold up playback).
	Priority string `json:"priority,omitempty"`
}

// KeyframesResult lists every keyframe of the stream. It is read from packet
// flags without decoding.
type KeyframesResult struct {
	// TimesMS are keyframe presentation times, strictly increasing.
	TimesMS []int64 `json:"times_ms"`
	// DurationMS is the stream's (else the container's) duration.
	DurationMS int64 `json:"duration_ms"`
	// GOPBytes, when present, has one entry per TimesMS: the bytes of the
	// stream's packets from that keyframe up to the next (decode order).
	// MediaVault measures segment peaks from it for the variant's BANDWIDTH.
	GOPBytes []int64 `json:"gop_bytes,omitempty"`
}

// SubtitleRequest asks for one subtitle as WebVTT. Text formats only.
type SubtitleRequest struct {
	Root string `json:"root"`
	Path string `json:"path"`
	// Stream is the subtitle stream index inside a media file. Nil means
	// Path is itself a subtitle file (srt, ass, ssa, vtt).
	Stream *int `json:"stream,omitempty"`
}

// SubtitleResult carries the converted subtitle.
type SubtitleResult struct {
	// VTT is a complete WebVTT document, UTF-8, at most MaxSubtitleBytes.
	// Cue times are on the timeline described at the top of this file.
	VTT string `json:"vtt"`
}

// SubtitlesRequest asks for several text subtitle streams of one media file
// as WebVTT, converted in a single read of the file. Every stream must be a
// text subtitle stream the worker converts; if one is not, or one track is
// larger than MaxSubtitleBytes, or all together are larger than
// MaxSubtitlesBytes, the whole call fails with the code a SubtitleRequest
// for the offending stream would get (CodeNotFound, CodeBadRequest,
// CodeUnsupported).
type SubtitlesRequest struct {
	Root string `json:"root"`
	Path string `json:"path"`
	// Streams are subtitle stream indexes, 1 to MaxSubtitleStreams of them,
	// each at most once.
	Streams []int `json:"streams"`
}

// SubtitlesResult carries one track per requested stream, in request
// order.
type SubtitlesResult struct {
	Subtitles []SubtitleTrack `json:"subtitles"`
}

// SubtitleTrack is one converted stream of a SubtitlesResult.
type SubtitleTrack struct {
	Stream int `json:"stream"`
	// VTT is as SubtitleResult.VTT.
	VTT string `json:"vtt"`
}

// HLS job kinds.
const (
	HLSKindVideo = "video"
	HLSKindAudio = "audio"
)

// Audio modes for HLSAudio.Mode.
const (
	// HLSAudioCopy copies the stream (aac, ac3, eac3, alac, flac, mp3...).
	HLSAudioCopy = "copy"
	// HLSAudioFLAC decodes and re-encodes losslessly as FLAC (for TrueHD,
	// MLP, DTS, DTS-HD MA and PCM), keeping the source sample rate up to
	// 96 kHz, up to 8 channels and the source bit depth up to 24 bits.
	// Object metadata (Atmos, DTS:X) is not kept.
	HLSAudioFLAC = "flac"
	// HLSAudioEAC3 converts to E-AC-3 (for DTS, TrueHD and friends on
	// devices that take surround).
	HLSAudioEAC3 = "eac3"
	// HLSAudioAAC converts to AAC-LC (stereo or the given channel count).
	HLSAudioAAC = "aac"
)

// HLSAudio says what to do with the audio stream of an audio job.
type HLSAudio struct {
	Mode string `json:"mode"`
	// Channels is the output channel count for a converting mode (2, 6,
	// 8); 0 keeps the source layout where the encoder allows it. It must
	// be 0 for copy.
	Channels int `json:"channels,omitempty"`
	// BitRate is the output bit rate in bits per second for a lossy
	// converting mode; 0 picks the worker's default for the channel count.
	// It must be 0 for copy and flac.
	BitRate int `json:"bit_rate,omitempty"`
}

// Video modes for HLSVideo.Mode.
const (
	// HLSVideoCopy copies the stream; the same as no HLSVideo at all.
	HLSVideoCopy = "copy"
	// HLSVideoH264 decodes and re-encodes as H.264 High, 8-bit 4:2:0,
	// progressive, square pixels, at the source frame rate.
	HLSVideoH264 = "h264"
	// HLSVideoHEVC decodes and re-encodes as HEVC for a download job only
	// (libx265, constant rate factor under a VBV ceiling): Main, 8-bit,
	// for Range HLSRangeSDR; Main 10 keeping the source's BT.2020
	// primaries, transfer and matrix for HLSRangePQ and HLSRangeHLG, with
	// a PQ source's HDR10 static metadata (mastering display, content
	// light level) carried over and dynamic metadata (HDR10+, Dolby
	// Vision) dropped. 4:2:0, progressive, square pixels, at the source
	// frame rate, in the hvc1 sample entry.
	HLSVideoHEVC = "hevc"
)

// Ranges of an HLSVideoHEVC job (HLSVideo.Range): the source's range,
// kept. There is no tone mapping.
const (
	HLSRangeSDR = "sdr"
	HLSRangePQ  = "pq"
	HLSRangeHLG = "hlg"
)

// Bounds of an HLSVideoHEVC job's rate factor and its presets.
const (
	MinHLSVideoCRF = 0
	MaxHLSVideoCRF = 51
)

// X265Presets are the presets an HLSVideoHEVC job may name.
var X265Presets = []string{"ultrafast", "superfast", "veryfast", "faster", "fast", "medium", "slow", "slower", "veryslow"}

// Bounds of a transcoded picture, of its rates (bits per second) and of
// the uniform segment step of a transcoding job. The step bounds the
// planned starts only: the last segment runs to the end of the stream,
// whatever its length.
const (
	MaxHLSVideoWidth   = 4096
	MaxHLSVideoHeight  = 2304
	MinHLSVideoBitRate = 64_000
	MaxHLSVideoBitRate = 240_000_000
	MinHLSVideoStepMS  = 2000
	MaxHLSVideoStepMS  = 10000
)

// HLSVideo says what to do with the video stream of a video job. For
// HLSVideoCopy every other field must be zero.
type HLSVideo struct {
	Mode string `json:"mode"`
	// Width and Height are the output picture: both even, from 2 up to
	// MaxHLSVideoWidth and MaxHLSVideoHeight. The worker scales the
	// display picture to exactly this size.
	Width  int `json:"width,omitempty"`
	Height int `json:"height,omitempty"`
	// BitRate is the target and MaxRate the peak, in bits per second;
	// MaxRate is at least BitRate, both from MinHLSVideoBitRate to
	// MaxHLSVideoBitRate.
	BitRate int `json:"bit_rate,omitempty"`
	MaxRate int `json:"max_rate,omitempty"`
	// Deinterlace is set for an interlaced source.
	Deinterlace bool `json:"deinterlace,omitempty"`
	// Encoder is HLSEncoderSoftware (also when empty) or a hardware
	// encoder (HardwareEncoders). Encoders write different parameter
	// sets, so their init segments differ: MediaVault fixes the encoder for
	// a play session and sends the same one on every create, and the
	// worker obeys or refuses, never substituting another. With a hardware
	// encoder every guarantee of a transcode holds as with software,
	// whichever way the worker decodes; a create is CodeUnsupported while
	// the worker does not offer that encoder (it offers at most one), and
	// a request is CodeBusy while no GPU transcode slot is free.
	//
	// An HLSVideoHEVC job is always software (empty or HLSEncoderSoftware)
	// and takes BitRate 0: MaxRate is its ceiling.
	Encoder string `json:"encoder,omitempty"`
	// CRF, Range and Preset belong to HLSVideoHEVC (zero otherwise): the
	// constant rate factor (MinHLSVideoCRF..MaxHLSVideoCRF), the range
	// (HLSRangeSDR, HLSRangePQ, HLSRangeHLG; the source's, which the
	// worker checks), and an X265Presets name. The VBV buffer is
	// EncodeBufSize(MaxRate) and the level PickHEVCLevel's.
	CRF    int    `json:"crf,omitempty"`
	Range  string `json:"range,omitempty"`
	Preset string `json:"preset,omitempty"`
}

// The encoders of a transcoding job (HLSVideo.Encoder).
const (
	HLSEncoderSoftware = "software"
	// HLSEncoderNVENC is NVIDIA's encoder (h264_nvenc).
	HLSEncoderNVENC = "nvenc"
	// HLSEncoderVAAPI is VA-API on Linux (h264_vaapi): Intel integrated
	// and Arc GPUs, and AMD GPUs.
	HLSEncoderVAAPI = "vaapi"
	// HLSEncoderVideoToolbox is Apple's encoder on macOS
	// (h264_videotoolbox): Apple silicon's media engine.
	HLSEncoderVideoToolbox = "videotoolbox"
)

// HardwareEncoders are the hardware encoders of HLSVideo.Encoder.
var HardwareEncoders = []string{HLSEncoderNVENC, HLSEncoderVAAPI, HLSEncoderVideoToolbox}

// IsHardwareEncoder reports whether e is one of HardwareEncoders.
func IsHardwareEncoder(e string) bool { return slices.Contains(HardwareEncoders, e) }

// HLSJobRequest creates a repackaging job producing one demuxed fMP4
// rendition (one video stream, or one audio stream) cut at the given times.
type HLSJobRequest struct {
	Root string `json:"root"`
	Path string `json:"path"`
	// Kind is HLSKindVideo or HLSKindAudio.
	Kind string `json:"kind"`
	// Stream is the stream index as reported by ProbeResult.
	Stream int `json:"stream"`
	// Audio is required for an audio job and absent for a video job.
	Audio *HLSAudio `json:"audio,omitempty"`
	// TagHVC1 makes a copied HEVC stream carry the hvc1 sample entry
	// (parameter sets in the init segment), which Apple players require.
	TagHVC1 bool `json:"tag_hvc1,omitempty"`
	// Video is optional for a video job (absent means copy) and absent for
	// an audio job.
	//
	// A transcoding job (HLSVideoH264) does not follow the source's
	// keyframes: SegmentStartsMS must be uniform (start n is n times a
	// step between MinHLSVideoStepMS and MaxHLSVideoStepMS) and TagHVC1
	// false. Segment n begins with an IDR frame presented within one frame
	// of its planned start, whichever segment the run producing it began
	// at; every run of a job writes the same init segment, and segments
	// of different runs join without overlap or gap. Creating a job for a
	// source codec the worker's ffmpeg cannot decode is CodeUnsupported.
	// The worker runs a bounded number of transcodes at once: a segment
	// request that cannot start one is answered CodeBusy, which is
	// retryable and no verdict on the file.
	Video *HLSVideo `json:"video,omitempty"`
	// SegmentStartsMS are the segment start times, strictly increasing,
	// first 0. For a video job every entry is a keyframe time from
	// KeyframesResult. Segment n covers [starts[n], starts[n+1]) and the
	// last runs to the end of the stream.
	//
	// An audio job uses the video's plan, and its audio need not cover it
	// (audio that ends early, starts late or has a gap). Every planned
	// segment is still served, as a fragment whose decode time is its
	// planned start: a converting mode fills the time without audio with
	// silence, so its segments are continuous; copy serves a fragment
	// without samples for a segment that holds no audio, and a segment in
	// which the audio starts or resumes begins where the audio does. The
	// end of the audio stream is not a failure. AVFoundation will not play
	// a rendition with a fragment without samples, so creating a copy job
	// whose first or last planned segment would hold no audio fails with
	// CodeUnsupported: request a converting mode for that rendition. A gap
	// inside the audio is not detected at create.
	SegmentStartsMS []int64 `json:"segment_starts_ms"`
	// Group, optional, names the play session the job belongs to (a UUID,
	// canonicalised like a job id), or the download grant for a download
	// job. A job whose group already holds a job is admitted even when the
	// worker is at its job cap, up to a hard ceiling a few jobs above it,
	// so that a session that got its video job is not refused its audio
	// job.
	Group string `json:"group,omitempty"`
	// Download marks a job of a download grant, read by a downloader that
	// fetches every segment in order as fast as it can rather than a
	// player. Such jobs have a job cap of their own, separate from play
	// sessions' (so downloads never take a player's jobs), start with a
	// probe on the worker's ordinary pool rather than the interactive one,
	// are kept through a longer pause between requests (a downloader
	// moving from one rendition to the next, or suspended for a while),
	// and keep a few more produced segments behind the newest request for
	// a downloader that asks for a segment again. The segments themselves
	// are the same as a play session's job of the same request produces.
	// Download jobs copy or convert audio and copy video or encode it as
	// HLSVideoHEVC (which only a download job may); an HLSVideoH264
	// download job is a CodeBadRequest.
	//
	// An HLSVideoHEVC job encodes on a pool of its own
	// (MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES): a segment request that needs
	// an encode and finds no free slot waits in line for one, first come
	// first served, up to the worker's segment wait, instead of being
	// answered busy; an encode that has held its slot for a while gives
	// it up to the next in line once no request waits on it. With a
	// download cache (MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES) the job goes on
	// encoding ahead of the requests, without any request, while its fair
	// share of the cache allows, and keeps what it encoded until it is
	// requested; without one it encodes a few segments ahead.
	Download bool `json:"download,omitempty"`
}

// HLSJobInfo is the reply to creating a job.
type HLSJobInfo struct {
	ID string `json:"id"`
	// Segments is len(SegmentStartsMS).
	Segments int `json:"segments"`
}

// MaxHLSStatusSegments caps HLSJobStatus.Stored.
const MaxHLSStatusSegments = 4096

// HLSJobStatus is the reply to GET PathHLSJobs/{id}: what the job holds
// now.
type HLSJobStatus struct {
	ID       string `json:"id"`
	Segments int    `json:"segments"`
	// Stored are the segments produced and held now, ascending, at most
	// MaxHLSStatusSegments of them (the lowest).
	Stored []int `json:"stored"`
}

// Response caps for phase-2 calls.
const (
	// maxKeyframesResponse: MaxKeyframes times of up to 12 digits plus a
	// comma each, and the envelope.
	maxKeyframesResponse = MaxKeyframes*13 + 4096
	// maxSubtitleResponse: the VTT as a JSON string, where a byte can take
	// up to six (\u00XX), and the envelope.
	maxSubtitleResponse = MaxSubtitleBytes*6 + 4096
	// maxSubtitlesResponse: the same for every track together, plus each
	// track's envelope.
	maxSubtitlesResponse = MaxSubtitlesBytes*6 + MaxSubtitleStreams*64 + 4096
	maxHLSInfoResponse   = 64 << 10
)

// ValidJobID reports whether id is a UUID in textual form, the only HLS job
// id the worker accepts. The client checks it too, which also keeps an id
// from changing the request path. Hex digits may be either case; UUIDs
// compare case-insensitively, so both sides canonicalise an id with
// CanonicalJobID and upper- and lower-case spellings name one job.
func ValidJobID(id string) bool {
	if len(id) != 36 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f' || 'A' <= c && c <= 'F') {
				return false
			}
		}
	}
	return true
}

// CanonicalJobID returns id in the canonical (lower-case) form both sides
// use as the job's key. The result is only meaningful if ValidJobID(id).
func CanonicalJobID(id string) string { return strings.ToLower(id) }

func jobPath(id string) (string, error) {
	if !ValidJobID(id) {
		return "", fmt.Errorf("media worker: HLS job id %q is not a UUID", id)
	}
	return PathHLSJobs + "/" + CanonicalJobID(id), nil
}

// keyframeEndToleranceMS is how far past DurationMS the last keyframe may
// lie: one frame at the lowest frame rate the worker assumes (10 fps).
const keyframeEndToleranceMS = 100

// checkKeyframes verifies a keyframe answer against the contract.
func checkKeyframes(res *KeyframesResult) error {
	if res.DurationMS < 0 {
		return errors.New("negative duration")
	}
	for i, t := range res.TimesMS {
		switch {
		case t < 0:
			return errors.New("negative keyframe time")
		case i > 0 && t <= res.TimesMS[i-1]:
			return errors.New("keyframe times not strictly increasing")
		case t > res.DurationMS+keyframeEndToleranceMS:
			return errors.New("keyframe after the end of the stream")
		}
	}
	if res.GOPBytes != nil && len(res.GOPBytes) != len(res.TimesMS) {
		return errors.New("gop_bytes does not match times_ms")
	}
	for _, b := range res.GOPBytes {
		if b < 0 {
			return errors.New("negative gop_bytes")
		}
	}
	return nil
}

// checkVTT verifies that a subtitle answer is a WebVTT document.
func checkVTT(vtt string) error {
	if !utf8.ValidString(vtt) {
		return errors.New("subtitle is not valid UTF-8")
	}
	rest, ok := strings.CutPrefix(vtt, "WEBVTT")
	if !ok || (rest != "" && !strings.ContainsAny(rest[:1], " \t\r\n")) {
		return errors.New("subtitle is not a WebVTT document")
	}
	return nil
}

// Keyframes returns the keyframe index of a video stream.
func (c *Client) Keyframes(ctx context.Context, req KeyframesRequest) (*KeyframesResult, error) {
	var res KeyframesResult
	if err := c.do(ctx, http.MethodPost, PathKeyframes, req, &res, maxKeyframesResponse); err != nil {
		return nil, err
	}
	if len(res.TimesMS) > MaxKeyframes {
		return nil, &Error{Status: http.StatusOK, Code: CodeTooLarge,
			Message: fmt.Sprintf("%s: more than %d keyframes", PathKeyframes, MaxKeyframes)}
	}
	if err := checkKeyframes(&res); err != nil {
		return nil, protocolError(http.StatusOK, PathKeyframes, err.Error())
	}
	return &res, nil
}

// Subtitle converts a text subtitle to WebVTT.
func (c *Client) Subtitle(ctx context.Context, req SubtitleRequest) (*SubtitleResult, error) {
	var res SubtitleResult
	if err := c.do(ctx, http.MethodPost, PathSubtitle, req, &res, maxSubtitleResponse); err != nil {
		return nil, err
	}
	if len(res.VTT) > MaxSubtitleBytes {
		return nil, &Error{Status: http.StatusOK, Code: CodeTooLarge,
			Message: fmt.Sprintf("%s: subtitle larger than %d bytes", PathSubtitle, MaxSubtitleBytes)}
	}
	if err := checkVTT(res.VTT); err != nil {
		return nil, protocolError(http.StatusOK, PathSubtitle, err.Error())
	}
	return &res, nil
}

// Subtitles converts several text subtitle streams of one file to WebVTT in
// one call. The reply must hold one track per requested stream, in request
// order; any other answer is a CodeProtocol error.
func (c *Client) Subtitles(ctx context.Context, req SubtitlesRequest) (*SubtitlesResult, error) {
	if len(req.Streams) == 0 || len(req.Streams) > MaxSubtitleStreams {
		return nil, fmt.Errorf("media worker %s: want 1 to %d streams, got %d", PathSubtitles, MaxSubtitleStreams, len(req.Streams))
	}
	var res SubtitlesResult
	if err := c.do(ctx, http.MethodPost, PathSubtitles, req, &res, maxSubtitlesResponse); err != nil {
		return nil, err
	}
	if len(res.Subtitles) != len(req.Streams) {
		return nil, protocolError(http.StatusOK, PathSubtitles, "answer does not match the requested streams")
	}
	total := 0
	for i, tr := range res.Subtitles {
		if tr.Stream != req.Streams[i] {
			return nil, protocolError(http.StatusOK, PathSubtitles, "answer does not match the requested streams")
		}
		if len(tr.VTT) > MaxSubtitleBytes {
			return nil, &Error{Status: http.StatusOK, Code: CodeTooLarge,
				Message: fmt.Sprintf("%s: subtitle larger than %d bytes", PathSubtitles, MaxSubtitleBytes)}
		}
		total += len(tr.VTT)
		if err := checkVTT(tr.VTT); err != nil {
			return nil, protocolError(http.StatusOK, PathSubtitles, err.Error())
		}
	}
	if total > MaxSubtitlesBytes {
		return nil, &Error{Status: http.StatusOK, Code: CodeTooLarge,
			Message: fmt.Sprintf("%s: subtitles larger than %d bytes together", PathSubtitles, MaxSubtitlesBytes)}
	}
	return &res, nil
}

// HLSCreate creates job id (a UUID chosen by MediaVault). Creating an existing
// job with an equal request succeeds; with a different one it is CodeConflict.
// The reply must name the job (in canonical form) and the planned number of
// segments; any other answer is a CodeProtocol error.
func (c *Client) HLSCreate(ctx context.Context, id string, req HLSJobRequest) (*HLSJobInfo, error) {
	path, err := jobPath(id)
	if err != nil {
		return nil, err
	}
	if len(req.SegmentStartsMS) > MaxHLSSegments {
		return nil, fmt.Errorf("media worker %s: more than %d segments", PathHLSJobs, MaxHLSSegments)
	}
	var res HLSJobInfo
	if err := c.do(ctx, http.MethodPut, path, req, &res, maxHLSInfoResponse); err != nil {
		return nil, err
	}
	if res.ID != CanonicalJobID(id) || res.Segments != len(req.SegmentStartsMS) {
		return nil, protocolError(http.StatusOK, PathHLSJobs, "create answer does not match the request")
	}
	return &res, nil
}

// HLSStatus returns what job id holds now. An answer naming another job,
// or with stored segments that are not ascending indexes of the plan, is a
// CodeProtocol error.
func (c *Client) HLSStatus(ctx context.Context, id string) (*HLSJobStatus, error) {
	path, err := jobPath(id)
	if err != nil {
		return nil, err
	}
	var res HLSJobStatus
	if err := c.do(ctx, http.MethodGet, path, nil, &res, maxHLSInfoResponse); err != nil {
		return nil, err
	}
	bad := res.ID != CanonicalJobID(id) || res.Segments < 0 || len(res.Stored) > MaxHLSStatusSegments
	for i, n := range res.Stored {
		bad = bad || n < 0 || n >= res.Segments || i > 0 && n <= res.Stored[i-1]
	}
	if bad {
		return nil, protocolError(http.StatusOK, PathHLSJobs, "status answer does not match the job")
	}
	return &res, nil
}

// HLSInit returns the job's initialisation segment.
func (c *Client) HLSInit(ctx context.Context, id string) ([]byte, error) {
	path, err := jobPath(id)
	if err != nil {
		return nil, err
	}
	path += "/init.mp4"
	resp, err := c.send(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.ContentLength > MaxHLSInitBytes {
		return nil, &Error{Status: resp.StatusCode, Code: CodeTooLarge,
			Message: fmt.Sprintf("%s: init segment larger than %d bytes", path, MaxHLSInitBytes)}
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, MaxHLSInitBytes+1))
	if err != nil {
		return nil, fmt.Errorf("media worker %s: read response: %w", path, err)
	}
	if len(b) > MaxHLSInitBytes {
		return nil, &Error{Status: resp.StatusCode, Code: CodeTooLarge,
			Message: fmt.Sprintf("%s: init segment larger than %d bytes", path, MaxHLSInitBytes)}
	}
	if len(b) == 0 {
		return nil, protocolError(resp.StatusCode, path, "empty init segment")
	}
	return b, nil
}

// HLSSegment streams media segment n. The caller closes the reader. size is
// the segment's length in bytes (the worker always sends Content-Length).
// The call blocks until the segment exists; cancel ctx to give up.
func (c *Client) HLSSegment(ctx context.Context, id string, n int) (body io.ReadCloser, size int64, err error) {
	path, err := jobPath(id)
	if err != nil {
		return nil, 0, err
	}
	if n < 0 || n >= MaxHLSSegments {
		return nil, 0, fmt.Errorf("media worker %s: segment %d out of range", path, n)
	}
	path += "/segments/" + strconv.Itoa(n)
	resp, err := c.send(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, 0, err
	}
	switch {
	case resp.ContentLength < 0:
		resp.Body.Close()
		return nil, 0, &Error{Status: resp.StatusCode, Code: CodeUnavailable,
			Message: fmt.Sprintf("%s: response without Content-Length", path)}
	case resp.ContentLength > MaxHLSSegmentBytes:
		resp.Body.Close()
		return nil, 0, &Error{Status: resp.StatusCode, Code: CodeTooLarge,
			Message: fmt.Sprintf("%s: segment larger than %d bytes", path, MaxHLSSegmentBytes)}
	case resp.ContentLength == 0:
		resp.Body.Close()
		return nil, 0, protocolError(resp.StatusCode, path, "empty media segment")
	}
	// net/http already refuses to read past Content-Length and reports a
	// short body as io.ErrUnexpectedEOF; the limit makes the bound explicit.
	body = limitedBody{Reader: io.LimitReader(resp.Body, resp.ContentLength), Closer: resp.Body}
	if et := resp.Header.Get("ETag"); et != "" {
		if !ValidSegmentETag(et) {
			resp.Body.Close()
			return nil, 0, protocolError(resp.StatusCode, path, "malformed segment ETag")
		}
		body = TaggedBody(body, et)
	}
	return body, resp.ContentLength, nil
}

type limitedBody struct {
	io.Reader
	io.Closer
}

// taggedBody is a segment body with the worker's entity tag.
type taggedBody struct {
	io.ReadCloser
	etag string
}

// ETag is the segment's strong entity tag.
func (b taggedBody) ETag() string { return b.etag }

// TaggedBody is body carrying the entity tag etag, which ETagOf returns.
func TaggedBody(body io.ReadCloser, etag string) io.ReadCloser {
	return taggedBody{ReadCloser: body, etag: etag}
}

// ETagOf returns the strong entity tag the worker sent with a segment body
// from HLSSegment, or "" when it sent none. The worker tags the segments
// of download jobs (HLSJobRequest.Download) with a hash of their bytes, so
// two encodes of a segment that differ in any byte have different tags.
func ETagOf(body io.Reader) string {
	if t, ok := body.(interface{ ETag() string }); ok {
		return t.ETag()
	}
	return ""
}

// ValidSegmentETag reports whether et has the form of the worker's segment
// tags: 32 lower-case hex digits in double quotes.
func ValidSegmentETag(et string) bool {
	if len(et) != 34 || et[0] != '"' || et[33] != '"' {
		return false
	}
	for _, c := range et[1:33] {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// HLSDelete stops and removes a job. Deleting an unknown job succeeds.
func (c *Client) HLSDelete(ctx context.Context, id string) error {
	path, err := jobPath(id)
	if err != nil {
		return err
	}
	resp, err := c.send(ctx, http.MethodDelete, path, nil)
	if IsJobNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// IsJobNotFound reports whether err says the HLS job does not exist on the
// worker, in which case MediaVault re-creates it.
func IsJobNotFound(err error) bool {
	var we *Error
	return errors.As(err, &we) && we.Code == CodeJobNotFound
}
