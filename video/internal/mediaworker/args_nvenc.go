package mediaworker

import (
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Argument vectors for transcoding HLS video jobs that encode with NVIDIA's
// encoder (worker.HLSEncoderNVENC). Everything args_transcode.go says about
// the timeline, keyframes, starts, cuts, the end, init-only runs and frame
// times holds unchanged: the vector differs from the software one only in
// how frames are decoded and scaled and in the encoder options. The
// invariant of commonInputArgs holds as well: every element is a fixed
// string, a name from a fixed table (preset, level, decoder) or a formatted
// number.
//
// The vector is assembled by hwArgs (args_hw.go), shared with the other
// hardware encoders. Two decode paths, chosen per run (see
// hlsJob.startRunLocked):
//
//   - GPU path (o.HWDecode): the stream is decoded by NVDEC (-hwaccel cuda,
//     frames stay in GPU memory), moved onto the protocol timeline and
//     trimmed exactly as in software (setpts and trim only touch
//     timestamps, so they work on GPU frames), scaled by scale_cuda to the
//     requested size in 8-bit 4:2:0 (nv12), and declared square-pixelled.
//     scale_cuda cannot change the colour range, so only sources that are
//     already limited range take this path (nvdecSuits).
//   - Hybrid path: software decoding and the software filter graph
//     (transcodeGraph, deinterlacing and rotation included), then the GPU
//     encoder, which takes the 8-bit 4:2:0 frames from system memory.
//
// Both paths pass the encoder the same options (nvencEncoderArgs), the
// same picture size and SAR, colour flags and time base, so they write the
// same parameter sets: the init segment does not depend on the path, and a
// job may switch from one to the other between runs.

// nvencPresets is the allowlist for Config.NVENCPreset: the encoder's
// p1 (fastest) to p7 (best quality) presets.
var nvencPresets = map[string]bool{"p1": true, "p2": true, "p3": true, "p4": true, "p5": true, "p6": true, "p7": true}

// defaultNVENCPreset is the preset when none is configured: the
// encoder's own default, its middle setting.
const defaultNVENCPreset = "p4"

// nvencGOP is the encoder's GOP length: the largest value the option takes,
// so that within any run (at most hlsWindow segments of under 9 s) the
// encoder never places a keyframe of its own; the only keyframes are the
// forced ones.
const nvencGOP = "2147483647"

// Decoder names for the GPU path. ffmpeg prefers libdav1d for AV1 when it
// is built in, which decodes in software only, so the GPU path names
// ffmpeg's own AV1 decoder, the one that drives NVDEC. Every other codec's
// default decoder is the native one, which uses NVDEC under -hwaccel cuda.
const decoderNativeAV1 = "av1"

// nvdecFormats lists, for every codec the GPU path decodes, the source
// pixel formats (as ffprobe names them) NVDEC decodes: 4:2:0 only, 8-bit,
// and 10-bit where the hardware has it. Anything else goes the hybrid way.
var nvdecFormats = map[string][]string{
	"h264":       {"yuv420p"},
	"hevc":       {"yuv420p", "yuv420p10le"},
	"av1":        {"yuv420p", "yuv420p10le"},
	"vp9":        {"yuv420p", "yuv420p10le"},
	"mpeg2video": {"yuv420p"},
	"vp8":        {"yuv420p"},
}

// cudaGraph is the GPU path's filter graph, built from numbers and fixed
// names:
//
//	[0:N]setpts=PTS+O/TB,trim=start=S:end=E,scale_cuda=W:H:interp_algo=bicubic:format=nv12:passthrough=0,setsar=1[v]
//
// setpts and either bound of trim are present only when needed, exactly
// as in transcodeGraph, so frames are kept and dropped by the same rule on
// both paths. scale_cuda makes the picture exactly W x H (the requested
// size already holds the display aspect ratio) in nv12, 8-bit 4:2:0
// whatever the source's depth; bicubic as in software. passthrough=0
// makes it process every frame even when the source already has the
// requested size and format (by default it then hands the decoder's frames
// on untouched), so every source reaches the encoder through the same
// scaler, as every software-path frame goes through scale. setsar declares the
// pixels square (scale_cuda would otherwise adjust the SAR to keep the
// source's aspect).
func cudaGraph(o transcodeOptions) string {
	var g strings.Builder
	g.WriteString("[0:" + strconv.Itoa(o.Stream) + "]")
	if o.OffsetUS != 0 {
		g.WriteString("setpts=PTS+" + formatMicros(o.OffsetUS) + "/TB,")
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
	g.WriteString("scale_cuda=" + strconv.Itoa(o.Width) + ":" + strconv.Itoa(o.Height) + ":interp_algo=bicubic:format=nv12:passthrough=0,setsar=1[v]")
	return g.String()
}

// nvencEncoderArgs are the encoder options, shared by both decode paths
// and the start-up check so that what the check proves is what jobs use.
// Each option, and why:
//
//   - -preset p1..p7: speed against quality (Config.NVENCPreset).
//   - -tune hq: high quality rather than low latency; the encoder's
//     default, spelled out so the parameter sets do not change with it.
//   - -profile:v high, -level:v: as software; the level is
//     worker.PickH264Level's, which the playlist's CODECS names.
//   - -rc vbr with -b:v, -maxrate and -bufsize: the same target, peak and
//     VBV buffer as software.
//   - -g nvencGOP: no keyframe of the encoder's own (x264's
//     keyint=infinite).
//   - -bf 2: two B-frames between references, the encoder's usual
//     structure; -b_ref_mode disabled: B-frames are never references, so
//     no frame depends on a B-frame across a forced keyframe.
//   - no -strict_gop: it evens out the rate from one rate-control GOP to
//     the next, and that GOP is -g, the whole run, not a segment, so it
//     would bound nothing per segment. What bounds each segment is the
//     VBV (-maxrate, -bufsize), as in software, which BANDWIDTH counts on.
//   - -no-scenecut 1: no keyframe at a scene cut (only effective with
//     lookahead, which is off; set in case a preset turns it on).
//   - -rc-lookahead 0: no lookahead, so frame types are decided frame by
//     frame and the output of a run does not depend on frames beyond it.
//   - -aud 0: no access unit delimiters (none in software either).
//   - -a53cc 0: closed captions from the source are not written into the
//     stream: nothing from the file's side data reaches the output.
//   - -colorspace, -color_range tv: flagged as in software (limited range,
//     the source's matrix).
//   - -forced-idr 1 with -force_key_frames: the planned starts become IDR
//     frames, each closing its GOP, as in software.
//
// The parameter sets depend only on these options, the picture size and
// the frame rate's time base, all the same for every run of a job, so runs
// write identical init segments wherever they start.
func nvencEncoderArgs(o transcodeOptions) []string {
	matrix := o.Matrix
	if !colourMatrices[matrix] {
		matrix = "bt709"
	}
	args := []string{
		"-c:v", "h264_nvenc",
		"-preset", o.Preset,
		"-tune", "hq",
		"-profile:v", "high",
		"-level:v", o.Level,
		"-rc", "vbr",
		"-b:v", strconv.Itoa(o.BitRate),
		"-maxrate", strconv.Itoa(o.MaxRate),
		"-bufsize", strconv.Itoa(o.BufSize),
		"-g", nvencGOP,
		"-bf", "2",
		"-b_ref_mode", "disabled",
		"-no-scenecut", "1",
		"-rc-lookahead", "0",
		"-aud", "0",
		"-a53cc", "0",
		"-colorspace", matrix,
		"-color_range", "tv",
		"-forced-idr", "1",
	}
	if len(o.KeyframesUS) > 0 {
		kf := make([]string, len(o.KeyframesUS))
		for i, t := range o.KeyframesUS {
			kf[i] = formatMicros(t)
		}
		args = append(args, "-force_key_frames", strings.Join(kf, ","))
	}
	return args
}

// The start-up check's encode: a small picture, a forced keyframe and the
// rate control of a low ladder rung.
const (
	nvencCheckWidth   = 256
	nvencCheckHeight  = 144
	nvencCheckRate    = 200_000
	nvencCheckFrames  = "10"
	nvencCheckGraph   = "color=c=black:s=256x144:r=25:d=1,format=yuv420p[v]"
	nvencCheckForceUS = 200_000
)

// nvencCheckArgs is the functional check of the GPU encoder: ten frames of
// a colour source (a filter, so no input and no device), encoded with
// exactly the options jobs use (nvencEncoderArgs, the configured preset)
// to the null muxer. It succeeds only with a driver, a device and an
// encoder that accepts every option.
func nvencCheckArgs(preset string) []string {
	return hwCheckArgs(hwCheckOptions(worker.HLSEncoderNVENC, preset, "", false))
}
