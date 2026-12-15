package playback

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Video transcoding (phase 3). When the video cannot be copied for the client
// but can be decoded, it is re-encoded by the worker as H.264 High, 8-bit
// 4:2:0, SDR, square pixels, progressive, at the source frame rate, on a
// small ladder of variants the player switches between.

// Video deliveries (VideoPlan.Delivery). DeliveryCopy is shared with audio.
// A plan stored before transcoding existed has no delivery and is a copy.
const DeliveryTranscode = "transcode"

// VideoVariant is one rung of a transcoded session's ladder.
type VideoVariant struct {
	// Name is the rendition name: v0 (the highest rung), v1, ...
	Name   string `json:"name"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
	// BitRate is the target and MaxBitRate the peak, in bits per second.
	BitRate    int64   `json:"bit_rate"`
	MaxBitRate int64   `json:"max_bit_rate"`
	FrameRate  float64 `json:"frame_rate"`
	// Codecs is the RFC 6381 string of the variant's stream.
	Codecs string `json:"codecs"`
	// BufSize is the VBV buffer in bits: set for an encoded download's
	// variant (worker.EncodeBufSize of MaxBitRate); 0 for a play session's
	// rung, whose buffer is worker.TranscodeBufSize of BitRate.
	BufSize int64 `json:"buf_size,omitempty"`
}

// Transcoded reports whether the plan re-encodes the video.
func (p Plan) Transcoded() bool { return p.Video.Delivery == DeliveryTranscode }

// VariantRendition is the rendition name of ladder rung n.
func VariantRendition(n int) string { return "v" + strconv.Itoa(n) }

// variant returns the ladder rung of a transcoded plan named rendition.
// Only a canonical "v<n>" naming a rung of the plan matches.
func (p Plan) variant(rendition string) (VideoVariant, bool) {
	if !p.Transcoded() {
		return VideoVariant{}, false
	}
	digits, ok := strings.CutPrefix(rendition, "v")
	if !ok {
		return VideoVariant{}, false
	}
	n, err := strconv.Atoi(digits)
	if err != nil || strconv.Itoa(n) != digits || n < 0 || n >= len(p.Variants) {
		return VideoVariant{}, false
	}
	v := p.Variants[n]
	if v.Name != rendition {
		return VideoVariant{}, false
	}
	return v, true
}

// decodableVideo are the source codecs the worker's ffmpeg is expected to
// decode. A codec outside the table is never transcoded; one inside it that
// the worker turns out not to decode fails at job create.
var decodableVideo = []string{
	"h264", "hevc", "av1", "vp9", "vp8", "mpeg2video", "mpeg1video", "mpeg4",
	"msmpeg4v3", "vc1", "wmv3", "theora", "prores",
}

// transcodeReasons are the copy refusals transcoding cures. An HDR refusal
// is not among them: there is no tone mapping, so the output would show
// wrong colours.
var transcodeReasons = []string{ReasonVideoCodec, ReasonResolution, ReasonInterlaced, ReasonBitDepth, ReasonVideoBitRate}

// The ladder: rung height (the shorter side of the picture, so a portrait
// rung is turned) and target bit rate.
type ladderRow struct {
	lines int
	rate  int64
}

var videoLadder = []ladderRow{{1080, 8_000_000}, {720, 4_000_000}, {480, 1_800_000}, {360, 800_000}}

const (
	// minRungRate floors the interpolated rate of a rung of the source's own
	// height.
	minRungRate = 400_000
	// minFallbackRate is the lowest max_video_bit_rate a single fallback
	// rung is made for; below it the session is refused.
	minFallbackRate = 200_000
)

// planTranscode decides the transcoded video for a stream whose copy was
// refused with copyErr, or returns the error the session gets: copyErr when
// transcoding cannot help (no H.264 on the client, a codec outside the
// decodable table, no valid size, no known duration), the HDR reason for an
// HDR source, the bit rate reason when the cap leaves too little.
func planTranscode(v worker.VideoStream, probe *worker.ProbeResult, caps Capabilities, copyErr error) (VideoPlan, []VideoVariant, error) {
	var ue *UnsupportedError
	if !errors.As(copyErr, &ue) || !slices.Contains(transcodeReasons, ue.Reason) {
		return VideoPlan{}, nil, copyErr
	}
	// HDR first: HDR video that cannot be copied is refused for that reason
	// whatever else is wrong with it (there is no tone mapping, so a
	// transcode would not cure it).
	if !sdrSource(v) {
		return VideoPlan{}, nil, unsupported(ReasonHDR, "%s video is not converted to SDR, and the client cannot play it as it is", v.HDR)
	}
	codec := strings.ToLower(v.Codec)
	switch {
	case v.Width <= 0 || v.Height <= 0,
		!slices.Contains(caps.VideoCodecs, "h264"),
		!slices.Contains(decodableVideo, codec),
		probe.DurationMS <= 0:
		return VideoPlan{}, nil, copyErr
	}
	variants, err := ladder(v, caps)
	if err != nil {
		return VideoPlan{}, nil, err
	}
	top := variants[0]
	vp := VideoPlan{
		Stream: v.Index, Codec: "h264", Profile: "High", Width: top.Width, Height: top.Height,
		FrameRate: top.FrameRate, BitDepth: 8, HDR: worker.HDRNone, VideoRange: "SDR", BitRate: top.BitRate,
		Codecs: top.Codecs, Delivery: DeliveryTranscode, SourceCodec: codec, SourceWidth: v.Width,
		SourceHeight: v.Height, Deinterlace: v.Interlaced, EndMs: videoEndMs(v, probe),
	}
	return vp, variants, nil
}

// transcodeEndMs is the end of a transcoded plan's segments.
func (p Plan) transcodeEndMs() int64 {
	if p.Video.EndMs > 0 {
		return p.Video.EndMs
	}
	return p.DurationMs
}

// playlistEndMs is where every media playlist of the plan ends: the
// transcode's fixed plan ends with the video, a copy plan at the file's
// duration.
func (p Plan) playlistEndMs() int64 {
	if p.Transcoded() {
		return p.transcodeEndMs()
	}
	return p.DurationMs
}

// videoEndMs is where a transcode's fixed plan ends: the video stream's end
// on the file's timeline where the probe knows it, else the file's duration.
// A container's duration can run past the video (a Matroska duration that
// includes a start offset, audio longer than the video), and a planned
// segment that holds no frame fails the job.
func videoEndMs(v worker.VideoStream, probe *worker.ProbeResult) int64 {
	if v.StartMS == nil || v.DurationMS <= 0 {
		return probe.DurationMS
	}
	end := *v.StartMS + v.DurationMS
	if end <= 0 || end > probe.DurationMS {
		return probe.DurationMS
	}
	return end
}

// sdrSource reports whether the decoded picture is SDR: an SDR stream, or
// Dolby Vision whose base layer is SDR (the decoder outputs the base layer).
func sdrSource(v worker.VideoStream) bool {
	switch v.HDR {
	case "", worker.HDRNone:
		return true
	case worker.HDRDolbyVision:
		return v.DVProfile != 5 && v.DVBLCompatID == 2
	}
	return false
}

// displaySize is the picture as shown: the stored size with the display
// aspect ratio applied to the width (the height is kept, as ffmpeg's scaling
// by the sample aspect ratio does) and turned by the display rotation
// (ffmpeg rotates while decoding).
func displaySize(v worker.VideoStream) (w, h int) {
	w, h = v.Width, v.Height
	if num, den, ok := parseRatio(v.DisplayAspect); ok {
		dw := int(math.Round(float64(h) * float64(num) / float64(den)))
		// A display aspect ratio far from the stored one is a broken tag,
		// not anamorphic video.
		if dw >= w/4 && dw <= w*4 && dw > 0 {
			w = dw
		}
	}
	if v.Rotation == 90 || v.Rotation == 270 {
		w, h = h, w
	}
	return w, h
}

// parseRatio reads "num:den" with both positive.
func parseRatio(s string) (num, den int, ok bool) {
	a, b, found := strings.Cut(s, ":")
	if !found {
		return 0, 0, false
	}
	n, err1 := strconv.Atoi(a)
	d, err2 := strconv.Atoi(b)
	if err1 != nil || err2 != nil || n <= 0 || d <= 0 || n > 100_000 || d > 100_000 {
		return 0, 0, false
	}
	return n, d, true
}

// evenDown rounds down to an even number, at least 2.
func evenDown(x int) int { return max(x&^1, 2) }

// evenRound rounds to the nearest even number, at least 2.
func evenRound(x float64) int { return max(int(math.Round(x/2))*2, 2) }

// ladderRate is the target bit rate of a rung of the given height: the
// table's for a table height, else interpolated by pixel count (height
// squared, at the same aspect ratio) between the neighbouring rows, below
// the last row scaled from it, never under minRungRate.
func ladderRate(lines int) int64 {
	if lines >= videoLadder[0].lines {
		return videoLadder[0].rate
	}
	sq := func(n int) float64 { return float64(n) * float64(n) }
	for i := 1; i < len(videoLadder); i++ {
		hi, lo := videoLadder[i-1], videoLadder[i]
		if lines == lo.lines {
			return lo.rate
		}
		if lines > lo.lines {
			f := (sq(lines) - sq(lo.lines)) / (sq(hi.lines) - sq(lo.lines))
			return max(int64(math.Round(float64(lo.rate)+f*float64(hi.rate-lo.rate))), minRungRate)
		}
	}
	last := videoLadder[len(videoLadder)-1]
	return max(int64(math.Round(float64(last.rate)*sq(lines)/sq(last.lines))), minRungRate)
}

// rungSize scales a display picture so its shorter side is lines; the other
// side keeps the aspect ratio. Both are even.
func rungSize(dw, dh, lines int) (w, h int) {
	if dw <= dh {
		return evenDown(lines), evenRound(float64(dh) * float64(lines) / float64(dw))
	}
	return evenRound(float64(dw) * float64(lines) / float64(dh)), evenDown(lines)
}

// workerFits reports whether the worker takes a picture of this size.
func workerFits(w, h int) bool {
	return w >= 2 && h >= 2 && w <= worker.MaxHLSVideoWidth && h <= worker.MaxHLSVideoHeight
}

// ladder builds the variants, highest first: the display picture at every
// table height up to the source's (never upscaled; the source's own height
// on top when it is below 1080 and not a table height), less the rungs the
// client's size limits or max_video_bit_rate exclude. When nothing is left
// it is one rung at the smallest table height not above the source (shrunk
// further to the size limits if needed) at max_video_bit_rate, provided that
// is at least minFallbackRate.
func ladder(v worker.VideoStream, caps Capabilities) ([]VideoVariant, error) {
	dw, dh := displaySize(v)
	short := min(dw, dh)
	top := min(evenDown(short), videoLadder[0].lines)
	lines := []int{top}
	for _, r := range videoLadder {
		if r.lines < top {
			lines = append(lines, r.lines)
		}
	}
	var out []VideoVariant
	for _, l := range lines {
		w, h := rungSize(dw, dh, l)
		rate := ladderRate(l)
		if !workerFits(w, h) || !fits(w, h, caps.MaxWidth, caps.MaxHeight) {
			continue
		}
		if caps.MaxVideoBitRate > 0 && rate > caps.MaxVideoBitRate {
			continue
		}
		out = append(out, newVariant(len(out), w, h, rate, v.FrameRate))
	}
	if len(out) > 0 {
		return out, nil
	}

	l := videoLadder[len(videoLadder)-1].lines
	if short < l {
		l = evenDown(short)
	}
	w, h := rungSize(dw, dh, l)
	if !workerFits(w, h) || !fits(w, h, caps.MaxWidth, caps.MaxHeight) {
		var ok bool
		if w, h, ok = shrinkToFit(w, h, caps); !ok || !workerFits(w, h) || !fits(w, h, caps.MaxWidth, caps.MaxHeight) {
			// No picture the worker can make fits the client.
			return nil, unsupported(ReasonResolution, "no picture of at least 2x2 fits the client's maximum of %dx%d", caps.MaxWidth, caps.MaxHeight)
		}
	}
	rate := ladderRate(min(w, h))
	if caps.MaxVideoBitRate > 0 {
		if caps.MaxVideoBitRate < minFallbackRate {
			return nil, unsupported(ReasonVideoBitRate, "a video bit rate of %d is too low to transcode for", caps.MaxVideoBitRate)
		}
		rate = min(rate, caps.MaxVideoBitRate)
	}
	return []VideoVariant{newVariant(0, w, h, rate, v.FrameRate)}, nil
}

// shrinkToFit scales a picture down, keeping its aspect ratio, until it fits
// the client's limits (in the orientation that leaves it largest) and the
// worker's; ok is false when a side would shrink under a pixel (rounding up
// to the worker's 2-pixel minimum would then distort it beyond rounding).
func shrinkToFit(w, h int, caps Capabilities) (int, int, bool) {
	limit := func(n, max int) float64 {
		if max == 0 {
			return math.Inf(1)
		}
		return float64(max) / float64(n)
	}
	f := max(min(limit(w, caps.MaxWidth), limit(h, caps.MaxHeight)), min(limit(h, caps.MaxWidth), limit(w, caps.MaxHeight)))
	f = min(f, float64(worker.MaxHLSVideoWidth)/float64(w), float64(worker.MaxHLSVideoHeight)/float64(h), 1)
	sw, sh := float64(w)*f, float64(h)*f
	return evenDown(int(sw)), evenDown(int(sh)), sw >= 1 && sh >= 1
}

// newVariant is a rung: peak rate 1.25 times the target, and CODECS naming
// the level the worker will write for this size, frame rate and rate
// control (worker.PickH264Level, the one table both use).
func newVariant(n, w, h int, rate int64, fps float64) VideoVariant {
	peak := rate + rate/4
	return VideoVariant{
		Name: VariantRendition(n), Width: w, Height: h, BitRate: rate, MaxBitRate: peak,
		FrameRate: fps, Codecs: fmt.Sprintf("avc1.6400%02X", avcLevel(w, h, fps, peak, rate)),
	}
}

// avcLevel is the level_idc of a rung of w x h at fps frames per second
// (unknown counts as 60) with peak rate peak and target rate (bits per
// second), whose VBV buffer is worker.TranscodeBufSize.
func avcLevel(w, h int, fps float64, peak, rate int64) int {
	return worker.PickH264Level(w, h, fps, int(peak), worker.TranscodeBufSize(int(rate)))
}

// segmentPeakRate bounds the bits per second of one planned segment of a
// variant: the VBV model lets a segment of d seconds hold at most
// MaxBitRate*d plus the buffer, so the bound is MaxBitRate + buffer/d, worst
// for the shortest segment. This is the variant's video share of BANDWIDTH,
// which HLS defines as the peak segment bit rate. shortestMs is the
// shortest planned segment (shortestSegmentMs).
func (v VideoVariant) segmentPeakRate(shortestMs int64) int64 {
	buf := v.BufSize
	if buf <= 0 {
		buf = int64(worker.TranscodeBufSize(int(v.BitRate)))
	}
	return v.MaxBitRate + buf*1000/shortestMs
}

// shortestSegmentMs is the length of the shortest segment of a transcoded
// plan's fixed segments, from 1 s up to TargetSegmentMs: a plan of several
// segments has a full one and a tail of at least minTailMs, a plan of one
// segment is the video's length.
func (p Plan) shortestSegmentMs() int64 {
	s, err := FixedSegments(p.transcodeEndMs())
	if err != nil {
		return TargetSegmentMs
	}
	shortest := int64(TargetSegmentMs)
	for n := range s.StartsMS {
		shortest = min(shortest, s.SegmentDurationMs(n))
	}
	return max(shortest, 1000)
}
