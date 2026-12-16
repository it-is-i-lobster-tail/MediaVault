package mediaworker

import (
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Argument vectors for transcoding HLS video jobs (worker.HLSVideoH264).
// The invariant of commonInputArgs holds: every element is a fixed string,
// a name from a fixed table (preset, level, decoder) or a formatted number.
//
// How a run meets the job's guarantees (see worker.HLSJobRequest.Video):
//
//   - Timeline. The filter graph moves frames onto the protocol timeline
//     first (setpts by minus the container's start time; -copyts keeps the
//     file's own times up to there), so every later time in the vector is a
//     planned time as cuemarkd sent it, and the encoder, the keyframe list
//     and the muxer all see protocol times. -output_ts_offset is not used.
//   - Keyframes. x264 makes no keyframe of its own (keyint=infinite,
//     scenecut=0); the only ones are the run's first frame and those forced
//     at the planned starts, each an IDR (-forced-idr 1) closing its GOP.
//     ffmpeg forces a listed time on the first frame presented at or after
//     it.
//   - Start. A run starting at segment k > 0 seeks a little before the
//     planned start (-noaccurate_seek: to a source keyframe at or before the
//     target) and trims to frames at or after the start, which is the same
//     rule as the forced keyframe, so a run starting at k and a run passing
//     through k both begin segment k with the same frame: runs splice.
//   - Cuts. Every keyframe is a planned start, so the segment muxer simply
//     cuts at every keyframe (a segment_time of one microsecond); no cut
//     times relative to a first packet, and no first-packet probe.
//   - End. The trim also ends a run at the start of the segment after its
//     window, so ffmpeg finishes there by itself.
//   - Init only. A run for the init segment alone (a player asking for it
//     before any segment, as when it switches variant) starts at the file's
//     start and stops after one frame (-frames:v 1); every option that
//     reaches the init is the same as in any other run.
//   - Init. Every option that reaches the init segment (size, SAR, profile,
//     level, VBV, colour flags, time base 1/90000) is the same for every run
//     of a job, so runs write identical init segments.
//   - Variable frame rate. -fps_mode passthrough keeps the source's frame
//     times (no frames duplicated or dropped), at the source frame rate.

// x264Presets is the allowlist for Config.X264Preset.
var x264Presets = map[string]bool{
	"ultrafast": true, "superfast": true, "veryfast": true, "faster": true, "fast": true,
	"medium": true, "slow": true, "slower": true, "veryslow": true,
}

// defaultX264Preset is the preset when none is configured.
const defaultX264Preset = "veryfast"

// x264Params are fixed: no keyframe that is not forced, and the 8x8
// transform on (which also keeps the ultrafast preset, which turns it off,
// in the High profile).
const x264Params = "keyint=infinite:scenecut=0:8x8dct=1"

// transcodeTimeBase is the encoder time base: 1/90000 holds the usual
// frame rates (23.976, 25, 29.97, 50, 59.94) well, and being fixed it keeps
// the track timescale in the init segment independent of the source.
const transcodeTimeBase = "1:90000"

// transcodeTimescale is the MP4 track timescale that follows from it.
const transcodeTimescale = 90000

// transcodeSegmentTime makes the segment muxer cut at every keyframe.
const transcodeSegmentTime = "0.000001"

// transcodePreroll is how far before a run's first planned start it
// seeks, so that a demuxer that seeks by approximation (MPEG-TS, MPEG-PS)
// still lands on a keyframe before the start.
const transcodePreroll = 2_000_000 // microseconds

// Decoders a transcoding job may force before the input: AV1 has no
// usable native software decoder (ffmpeg's own needs a hardware
// accelerator), so the worker picks one of the library decoders.
const (
	decoderDav1d = "libdav1d"
	decoderAOM   = "libaom-av1"
)

// transcodeOptions are the inputs to transcodeArgs.
type transcodeOptions struct {
	Input   string
	Formats []string
	Threads int
	// Stream is the absolute index of the video stream.
	Stream int
	// Seek and SeekUS: as hlsOptions (the file's own timeline).
	Seek   bool
	SeekUS int64
	// OffsetUS is minus the container's start time: added to every frame
	// time to put it on the protocol timeline.
	OffsetUS int64
	// Decoder, when set, is forced for the input stream (decoderDav1d or
	// decoderAOM).
	Decoder string
	// Rotation is the clockwise display rotation to apply: 90, 180 or 270
	// (anything else applies none). ffmpeg's own autorotation is off, as
	// for image jobs.
	Rotation int
	// Deinterlace adds bwdif, one frame out per frame in.
	Deinterlace bool
	// Matrix is the YUV matrix the output is flagged with (a
	// colourMatrices key, see outputMatrix); anything else is bt709.
	Matrix string
	// TrimStartUS and TrimEndUS (protocol timeline) keep frames presented
	// at or after the start and before the end; zero means no bound.
	TrimStartUS int64
	TrimEndUS   int64
	// Width and Height are the output picture.
	Width, Height int
	// BitRate, MaxRate and BufSize are the rate control in bits per second
	// (and bits).
	BitRate, MaxRate, BufSize int
	// Preset is an x264Presets key.
	Preset string
	// Level is an h264Levels name.
	Level string
	// KeyframesUS are the planned starts (protocol timeline) after the
	// run's first, forced to IDR frames.
	KeyframesUS []int64
	// StartNumber is the number of the first file written.
	StartNumber int
	// Frames, when positive, stops the run after that many frames: a run
	// that exists only for the init segment.
	Frames int
	// HW, when set, is the hardware encoder (a worker.HardwareEncoders
	// name) that encodes instead of libx264 (hwArgs); with HLSEncoderNVENC
	// Preset is an nvencPresets key.
	HW string
	// HWDecode (with HW) decodes on the GPU (args_hw.go says how for each
	// encoder); Decoder is then "" or decoderNativeAV1.
	HWDecode bool
	// VAAPIDevice (HLSEncoderVAAPI) is the DRM render node, a
	// validVAAPIDevice path; LowPower selects the encoder's low-power
	// (fixed-function) mode, as the start-up check found it.
	VAAPIDevice string
	LowPower    bool
	// Encode, when set, makes the run an encoded download's
	// (args_encode.go): libx265 with these settings, Preset an
	// x265Presets key, BitRate unused.
	Encode *encodeOptions
}

// colourMatrices are the matrices (ffmpeg's -colorspace names) an output
// may be flagged with.
var colourMatrices = map[string]bool{"bt709": true, "smpte170m": true, "bt470bg": true, "bt2020nc": true, "smpte240m": true, "fcc": true}

// outputMatrix is the matrix a transcode's output is flagged with. The
// pixels keep the source's matrix (converting it goes through RGB in
// ffmpeg 6.1's scaler, which then puts a frame of a segment's span into
// the one before), so the flag names the source's: its own tag where the
// probe has one in the table, else the one players assume for an untagged
// picture, BT.709 from 720 lines (or 1280 columns) up, BT.601 below.
func outputMatrix(colorSpace string, width, height int) string {
	switch {
	case colourMatrices[colorSpace]:
		return colorSpace
	case height >= 720 || width >= 1280:
		return "bt709"
	}
	return "smpte170m"
}

// transcodeGraph is the filter graph, built from numbers and fixed names:
//
//	[0:N]setpts=PTS+O/TB,bwdif=mode=send_frame:parity=auto:deint=all,transpose=clock,
//	trim=start=S:end=E,scale=W:H:flags=bicubic:out_range=tv,setsar=1,format=yuv420p[v]
//
// setpts, bwdif, the rotation and either bound of trim are
// present only when needed. bwdif comes first, on the fields as they were
// stored (a rotated picture's lines are no longer the fields), and before
// trim so that the first kept frame is deinterlaced with its neighbour
// fields, as in a run passing through it. scale makes the display picture
// exactly W x H (the requested size already holds the display aspect ratio)
// and limited range whatever the source's (a full-range yuvj source is
// converted), which the encoder flags with the matrix (outputMatrix);
// setsar declares the pixels square; format gives the encoder 8-bit 4:2:0
// whatever the source's depth or chroma.
func transcodeGraph(o transcodeOptions) string { return transcodeGraphFormat(o, "yuv420p") }

// transcodeGraphFormat is transcodeGraph giving the encoder pixFmt (a
// fixed name: yuv420p, or yuv420p10le for an encoded HDR download).
func transcodeGraphFormat(o transcodeOptions, pixFmt string) string {
	var g strings.Builder
	g.WriteString("[0:" + strconv.Itoa(o.Stream) + "]")
	if o.OffsetUS != 0 {
		g.WriteString("setpts=PTS+" + formatMicros(o.OffsetUS) + "/TB,")
	}
	if o.Deinterlace {
		g.WriteString("bwdif=mode=send_frame:parity=auto:deint=all,")
	}
	switch o.Rotation {
	case 90:
		g.WriteString("transpose=clock,")
	case 180:
		g.WriteString("hflip,vflip,")
	case 270:
		g.WriteString("transpose=cclock,")
	}
	var trim []string
	if o.TrimStartUS > 0 {
		trim = append(trim, "start="+formatMicros(o.TrimStartUS))
	}
	if o.TrimEndUS > 0 {
		trim = append(trim, "end="+formatMicros(o.TrimEndUS))
	}
	if len(trim) > 0 {
		g.WriteString("trim=" + strings.Join(trim, ":") + ",")
	}
	g.WriteString("scale=" + strconv.Itoa(o.Width) + ":" + strconv.Itoa(o.Height) + ":flags=bicubic:out_range=tv,setsar=1,format=" + pixFmt + "[v]")
	return g.String()
}

// transcodeArgs builds the ffmpeg vector of one transcoding HLS run.
func transcodeArgs(o transcodeOptions) []string {
	if o.Encode != nil {
		return encodeArgs(o)
	}
	if o.HW != "" {
		return hwArgs(o)
	}
	threads := threadCount(o.Threads)
	matrix := o.Matrix
	if !colourMatrices[matrix] {
		matrix = "bt709"
	}
	args := []string{"-nostdin"}
	args = append(args, commonInputArgs(o.Formats, o.Threads)...)
	// Only the video stream is decoded (no audio or subtitle decoder runs
	// on file content); no autorotation (the graph rotates). The input's
	// display matrix is replaced by none: frames carry it on to the
	// encoder, and a stream turned upright by the graph that still says
	// "rotate by 90" is turned again by every player.
	args = append(args, "-copyts", "-noautorotate", "-display_rotation", "0", "-an", "-sn", "-dn")
	if o.Seek {
		args = append(args, "-seek_timestamp", "1", "-noaccurate_seek", "-ss", formatMicros(o.SeekUS))
	}
	if o.Decoder != "" {
		args = append(args, "-c:v", o.Decoder)
	}
	args = append(args, "-i", o.Input,
		"-filter_complex_threads", threads,
		"-filter_complex", transcodeGraph(o),
		"-map", "[v]",
	)
	if o.Frames > 0 {
		args = append(args, "-frames:v", strconv.Itoa(o.Frames))
	}
	args = append(args,
		"-map_metadata", "-1",
		"-map_chapters", "-1",
		"-c:v", "libx264",
		"-preset", o.Preset,
		"-profile:v", "high",
		"-level:v", o.Level,
		"-b:v", strconv.Itoa(o.BitRate),
		"-maxrate", strconv.Itoa(o.MaxRate),
		"-bufsize", strconv.Itoa(o.BufSize),
		// Flagged in the stream: limited range, which the graph made, and
		// the matrix (a flag x264 writes only with a matrix beside it).
		"-colorspace", matrix,
		"-color_range", "tv",
		"-forced-idr", "1",
	)
	if len(o.KeyframesUS) > 0 {
		kf := make([]string, len(o.KeyframesUS))
		for i, t := range o.KeyframesUS {
			kf[i] = formatMicros(t)
		}
		args = append(args, "-force_key_frames", strings.Join(kf, ","))
	}
	args = append(args,
		"-x264-params", x264Params,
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

// pickH264Level is the level x264 is told to write, as a level number:
// worker.PickH264Level, the table cuemarkd's CODECS strings are computed
// from, so the playlist names the level the stream carries.
func pickH264Level(w, h int, fps float64, maxRate, bufSize int) string {
	return worker.H264LevelName(worker.PickH264Level(w, h, fps, maxRate, bufSize))
}
