package mediaworker

import (
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Argument vectors for encoded download jobs (worker.HLSVideoHEVC). They
// share everything with a software H.264 transcode (args_transcode.go: the
// timeline, the seek and trim of a run, the forced IDR frames at the
// planned starts, the cut at every keyframe, the one-frame init run) except
// the encoder and its pixel format, so the guarantees of a transcode hold
// unchanged: every segment begins with an IDR frame at its planned start,
// runs started anywhere splice, and every run writes the same init segment.
//
// x265 is told the same as x264: no keyframe of its own (keyint=-1,
// scenecut=0), closed GOPs (open-gop=0), so a segment's leading pictures
// never reference the one before; the level the playlist names
// (level-idc, from worker.PickHEVCLevel); Main tier. It writes no version
// SEI (info=0), which would carry the encoder's options and differ with
// nothing that matters. Rate control is the constant rate factor under the
// VBV ceiling (-crf, -maxrate, -bufsize): the segment-size bound of
// worker.EncodeBufSize holds whatever the content.
//
// Colour. SDR is Main, 8-bit, flagged with the source's matrix like a
// transcode. PQ and HLG are Main 10 with BT.2020 primaries and matrix and
// their transfer, all in the VUI; PQ also gets the source's HDR10 static
// metadata as SEI in the init segment's parameter sets (hdr10=1,
// master-display, max-cll), when the source has it. The scaler only
// resizes: no conversion between colour spaces.

// x265Presets is the allowlist of HLSVideo.Preset.
var x265Presets = func() map[string]bool {
	m := map[string]bool{}
	for _, p := range worker.X265Presets {
		m[p] = true
	}
	return m
}()

// defaultX265Preset is the download preset when none is configured.
const defaultX265Preset = "fast"

// hdrMetadata is a PQ source's HDR10 static metadata in x265's units:
// chromaticities in 0.00002, luminances in 0.0001 cd/m². Zero when the
// source has none.
type hdrMetadata struct {
	// Display holds G, B and R (x, y), the white point (x, y), and the
	// maximum and minimum luminance; HasDisplay says it is set.
	Display    [10]int64
	HasDisplay bool
	// MaxCLL and MaxFALL in cd/m²; HasLight says they are set.
	MaxCLL, MaxFALL int64
	HasLight        bool
}

// encodeOptions are what an encoded download run adds to transcodeOptions.
type encodeOptions struct {
	CRF int
	// Range is a worker.HLSRange* value.
	Range string
	// HDR is the PQ source's static metadata.
	HDR hdrMetadata
}

// encodePixFmt is the encoder's input format of a range.
func encodePixFmt(rng string) string {
	if rng == worker.HLSRangeSDR {
		return "yuv420p"
	}
	return "yuv420p10le"
}

// x265ParamString builds -x265-params from numbers and fixed names.
func x265ParamString(level string, e encodeOptions) string {
	p := []string{"keyint=-1", "min-keyint=1", "scenecut=0", "open-gop=0", "info=0", "high-tier=0", "level-idc=" + level}
	if e.Range == worker.HLSRangePQ && (e.HDR.HasDisplay || e.HDR.HasLight) {
		p = append(p, "hdr10=1")
		if d := e.HDR.Display; e.HDR.HasDisplay {
			n := func(i int) string { return strconv.FormatInt(d[i], 10) }
			p = append(p, "master-display=G("+n(0)+","+n(1)+")B("+n(2)+","+n(3)+")R("+n(4)+","+n(5)+")WP("+n(6)+","+n(7)+")L("+n(8)+","+n(9)+")")
		}
		if e.HDR.HasLight {
			p = append(p, "max-cll="+strconv.FormatInt(e.HDR.MaxCLL, 10)+","+strconv.FormatInt(e.HDR.MaxFALL, 10))
		}
	}
	return strings.Join(p, ":")
}

// encodeArgs builds the ffmpeg vector of one encoded download run.
func encodeArgs(o transcodeOptions) []string {
	e := *o.Encode
	threads := threadCount(o.Threads)
	args := []string{"-nostdin"}
	args = append(args, commonInputArgs(o.Formats, o.Threads)...)
	args = append(args, "-copyts", "-noautorotate", "-display_rotation", "0", "-an", "-sn", "-dn")
	if o.Seek {
		args = append(args, "-seek_timestamp", "1", "-noaccurate_seek", "-ss", formatMicros(o.SeekUS))
	}
	if o.Decoder != "" {
		args = append(args, "-c:v", o.Decoder)
	}
	args = append(args, "-i", o.Input,
		"-filter_complex_threads", threads,
		"-filter_complex", transcodeGraphFormat(o, encodePixFmt(e.Range)),
		"-map", "[v]",
	)
	if o.Frames > 0 {
		args = append(args, "-frames:v", strconv.Itoa(o.Frames))
	}
	profile := worker.HEVCMain
	if e.Range != worker.HLSRangeSDR {
		profile = worker.HEVCMain10
	}
	args = append(args,
		"-map_metadata", "-1",
		"-map_chapters", "-1",
		"-c:v", "libx265",
		"-preset", o.Preset,
		"-profile:v", profile,
		"-crf", strconv.Itoa(e.CRF),
		"-maxrate", strconv.Itoa(o.MaxRate),
		"-bufsize", strconv.Itoa(o.BufSize),
	)
	switch e.Range {
	case worker.HLSRangePQ, worker.HLSRangeHLG:
		trc := "smpte2084"
		if e.Range == worker.HLSRangeHLG {
			trc = "arib-std-b67"
		}
		args = append(args, "-color_primaries", "bt2020", "-color_trc", trc, "-colorspace", "bt2020nc")
	default:
		matrix := o.Matrix
		if !colourMatrices[matrix] {
			matrix = "bt709"
		}
		args = append(args, "-colorspace", matrix)
	}
	args = append(args, "-color_range", "tv", "-forced-idr", "1")
	if len(o.KeyframesUS) > 0 {
		kf := make([]string, len(o.KeyframesUS))
		for i, t := range o.KeyframesUS {
			kf[i] = formatMicros(t)
		}
		args = append(args, "-force_key_frames", strings.Join(kf, ","))
	}
	args = append(args,
		"-x265-params", x265ParamString(o.Level, e),
		// The sample entry Apple players require for HEVC in fMP4: the
		// parameter sets (and the HDR SEI) in the init segment.
		"-tag:v", "hvc1",
		"-fps_mode", "passthrough",
		"-enc_time_base", transcodeTimeBase,
		"-threads", threads,
		"-avoid_negative_ts", "disabled",
		"-fflags", "+bitexact",
		"-f", "segment",
		"-segment_format", "mp4",
		"-segment_format_options", hlsSegmentFormatOptions,
		"-segment_list", hlsSegmentList,
		"-segment_list_type", "csv",
		"-segment_time", transcodeSegmentTime,
		"-segment_start_number", strconv.Itoa(o.StartNumber),
		"-y", hlsSegmentPattern,
	)
	return args
}

// pickHEVCLevel is the level x265 is told to write: worker.PickHEVCLevel,
// the table cuemarkd's CODECS strings are computed from.
func pickHEVCLevel(w, h int, fps float64, maxRate, bufSize int) string {
	return worker.HEVCLevelName(worker.PickHEVCLevel(w, h, fps, maxRate, bufSize))
}

// encodeProbeArgs reads the first decoded frame's side data of the video
// stream: HDR10 static metadata that the container does not carry is in
// the bitstream's SEI, which ffprobe shows on frames.
func encodeProbeArgs(input string, formats []string, threads, stream int) []string {
	args := commonInputArgs(formats, threads)
	return append(args,
		"-print_format", "json",
		"-select_streams", strconv.Itoa(stream),
		"-read_intervals", "%+#1",
		"-show_entries", "frame=stream_index:side_data",
		"-i", input,
	)
}
