package mediaworker

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Argument vectors for transcoding HLS video jobs that encode on a GPU:
// NVIDIA's NVENC (args_nvenc.go), VA-API on Linux (Intel integrated and Arc
// GPUs, AMD GPUs) and VideoToolbox on macOS (Apple silicon). Everything
// args_transcode.go says about the timeline, keyframes, starts, cuts, the
// end, init-only runs and frame times holds for all of them: a vector
// differs from the software one only in how frames are decoded and scaled
// and in the encoder options, and the invariant of commonInputArgs holds
// (every element is a fixed string, a name from a fixed table, a formatted
// number, or a device path validVAAPIDevice accepts).
//
// Each encoder has two decode paths, chosen per run: the GPU path
// (o.HWDecode), on which the hardware decodes, and the hybrid path, on
// which ffmpeg decodes in software and the software filter graph
// (transcodeGraph) prepares the frames. Both paths of an encoder pass it
// the same options, picture size, SAR, colour flags and time base, so they
// write the same parameter sets and a job may switch between them.
//
//   - NVENC: see args_nvenc.go (NVDEC and scale_cuda on the GPU path).
//   - VA-API: on the GPU path the hardware decodes into GPU surfaces,
//     which scale_vaapi turns into 8-bit 4:2:0 (nv12) at the requested
//     size, as scale_cuda does for NVENC (and with the same limits, see
//     hwDecodeSuits); on the hybrid path the software graph's frames are
//     converted to nv12 and uploaded (hwupload). The device is opened once
//     per run (-init_hw_device) and named for both the decoder and the
//     filters.
//   - VideoToolbox: on the GPU path the media engine decodes and ffmpeg
//     copies the frames to system memory (Apple silicon's memory is
//     shared), where the software graph does everything it does in
//     software, rotation and deinterlacing included; the encoder takes the
//     graph's frames on both paths.
//
// Only H.264 is encoded today. Every encoder name below is per codec
// (hwBackend.encoders) so that a later HEVC Main 10 path is a new table
// entry and encoder options, not a new vector shape.

// hwGOP is the GOP length every hardware encoder is given: the largest
// value the option takes, so that within any run the encoder never places
// a keyframe of its own; the only keyframes are the forced ones.
const hwGOP = nvencGOP

// vaapiDeviceName is the name the vector gives the VA-API device
// (-init_hw_device vaapi=NAME:path), by which the decoder and the filter
// graph refer to it.
const vaapiDeviceName = "va"

// vaapiDevicePattern is what a VA-API device may be: a DRM render node.
// Nothing else reaches the vector (validVAAPIDevice).
var vaapiDevicePattern = regexp.MustCompile(`^/dev/dri/renderD[0-9]{1,4}$`)

// validVAAPIDevice reports whether p is a DRM render node path.
func validVAAPIDevice(p string) bool { return vaapiDevicePattern.MatchString(p) }

// hwDecodeFormats lists, for every hardware encoder and every codec its GPU
// path decodes, the source pixel formats (as ffprobe names them) it takes:
// 4:2:0 only, 8-bit, and 10-bit where hardware commonly has it. A GPU that
// lacks one fails the GPU-path run before its first file, and the run is
// retried on the hybrid path (hls.go), so the tables may be generous.
var hwDecodeFormats = map[string]map[string][]string{
	worker.HLSEncoderNVENC: nvdecFormats,
	worker.HLSEncoderVAAPI: {
		"h264":       {"yuv420p"},
		"hevc":       {"yuv420p", "yuv420p10le"},
		"av1":        {"yuv420p", "yuv420p10le"},
		"vp9":        {"yuv420p", "yuv420p10le"},
		"mpeg2video": {"yuv420p"},
		"vp8":        {"yuv420p"},
	},
	worker.HLSEncoderVideoToolbox: {
		"h264": {"yuv420p"},
		"hevc": {"yuv420p", "yuv420p10le"},
		"av1":  {"yuv420p", "yuv420p10le"},
		"vp9":  {"yuv420p", "yuv420p10le"},
	},
}

// hwDecodeOnGPUFilters is set for the encoders whose GPU path keeps the
// frames on the GPU and scales them there: those paths cannot rotate,
// deinterlace or change the colour range, so jobs needing any of that take
// the hybrid path.
var hwDecodeOnGPUFilters = map[string]bool{worker.HLSEncoderNVENC: true, worker.HLSEncoderVAAPI: true}

// hwDecodeSuits reports whether a job's source can take encoder hw's GPU
// path, and the decoder that path forces ("" for ffmpeg's default): the
// codec and pixel format are in hwDecodeFormats, and for an encoder whose
// GPU path filters on the GPU, the source is not full range and the job
// needs neither rotation nor deinterlacing. AV1 needs ffmpeg's native AV1
// decoder (av1), the one that drives the hardware, which is then forced
// (ffmpeg prefers libdav1d, which decodes in software only). The answer
// depends on the probe and the request only, so every run of a job
// decides alike.
func hwDecodeSuits(hw, codec, pixFmt, colorRange string, rotation int, deinterlace, av1 bool) (decoder string, ok bool) {
	if hwDecodeOnGPUFilters[hw] && (rotation != 0 || deinterlace || colorRange == "pc") {
		return "", false
	}
	found := false
	for _, f := range hwDecodeFormats[hw][codec] {
		if f == pixFmt {
			found = true
		}
	}
	switch {
	case !found:
		return "", false
	case codec == "av1":
		return decoderNativeAV1, av1
	}
	return "", true
}

// nvdecSuits is hwDecodeSuits for NVENC.
func nvdecSuits(codec, pixFmt, colorRange string, rotation int, deinterlace, av1 bool) (string, bool) {
	return hwDecodeSuits(worker.HLSEncoderNVENC, codec, pixFmt, colorRange, rotation, deinterlace, av1)
}

// h264LevelIDC is level_idc of an h264Levels name ("4.1" is 41). VA-API and
// VideoToolbox take the level as that number: VA-API names levels "3" and
// "4", not "3.0" and "4.0", and a name it lacks would be read as an
// expression ("3.0" as level_idc 3).
func h264LevelIDC(name string) string {
	major, minor, _ := strings.Cut(name, ".")
	a, err1 := strconv.Atoi(major)
	b, err2 := strconv.Atoi(minor)
	if err1 != nil || err2 != nil || a < 1 || a > 6 || b < 0 || b > 9 {
		return "0"
	}
	return strconv.Itoa(a*10 + b)
}

// vaapiGraph is the VA-API GPU path's filter graph, built from numbers and
// fixed names, the counterpart of cudaGraph:
//
//	[0:N]setpts=PTS+O/TB,trim=start=S:end=E,scale_vaapi=w=W:h=H:format=nv12:mode=hq,setsar=1[v]
//
// setpts and trim only touch timestamps, so they work on GPU surfaces;
// scale_vaapi makes the picture exactly W x H in nv12 whatever the source's
// depth, keeping the (limited) range; setsar declares the pixels square.
func vaapiGraph(o transcodeOptions) string {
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
	g.WriteString("scale_vaapi=w=" + strconv.Itoa(o.Width) + ":h=" + strconv.Itoa(o.Height) + ":format=nv12:mode=hq,setsar=1[v]")
	return g.String()
}

// vaapiUpload turns a software graph (ending in "[v]") into one whose
// output is uploaded to the VA-API device: nv12 is the format every VA-API
// H.264 encoder takes.
func vaapiUpload(graph string) string {
	return strings.TrimSuffix(graph, "[v]") + ",format=nv12,hwupload[v]"
}

// vaapiEncoderArgs are h264_vaapi's options, shared by both decode paths
// and the start-up check:
//
//   - -low_power: the fixed-function encoder (VDEnc), the only H.264
//     encoder of Intel Arc and recent integrated GPUs; AMD has only the
//     other. The start-up check finds which this GPU has (gpu.go), and
//     every job then uses it.
//   - -profile:v high, -level:v: as software (level_idc, see h264LevelIDC).
//   - -rc_mode VBR with -b:v, -maxrate and -bufsize: the same target, peak
//     and VBV buffer as software.
//   - -g hwGOP, -idr_interval 0: no keyframe of the encoder's own, and
//     every I-frame an IDR frame; forced keyframes (-force_key_frames)
//     become IDR frames, each closing its GOP.
//   - -bf 2 with -b_depth 1: two B-frames that are never references
//     (drivers without B-frames drop them, and do so on every run alike).
//   - -sei 0: no encoder identifier, timing or caption SEI: nothing from
//     the file's side data reaches the output, and nothing names the
//     driver version.
//   - -aud 0: no access unit delimiters.
//   - -colorspace, -color_range tv: flagged as in software.
func vaapiEncoderArgs(o transcodeOptions) []string {
	lp := "0"
	if o.LowPower {
		lp = "1"
	}
	args := []string{
		"-c:v", "h264_vaapi",
		"-low_power", lp,
		"-profile:v", "high",
		"-level:v", h264LevelIDC(o.Level),
		"-rc_mode", "VBR",
		"-b:v", strconv.Itoa(o.BitRate),
		"-maxrate", strconv.Itoa(o.MaxRate),
		"-bufsize", strconv.Itoa(o.BufSize),
		"-g", hwGOP,
		"-idr_interval", "0",
		"-bf", "2",
		"-b_depth", "1",
		"-sei", "0",
		"-aud", "0",
		"-colorspace", outputMatrixFlag(o.Matrix),
		"-color_range", "tv",
	}
	return append(args, forcedKeyframes(o)...)
}

// videotoolboxEncoderArgs are h264_videotoolbox's options, shared by both
// decode paths and the start-up check:
//
//   - -allow_sw 0: the hardware encoder or nothing; never Apple's software
//     encoder, which would write other parameter sets.
//   - -profile:v high, -level:v: as software (level_idc).
//   - -b:v and -maxrate: the target, and a peak the encoder holds over
//     every second (its data rate limit), which is within the VBV bound
//     BANDWIDTH counts on; VideoToolbox has no VBV buffer to set.
//   - -g hwGOP: no keyframe of the encoder's own; forced keyframes become
//     sync frames, which are IDR frames in H.264.
//   - -bf 2: frame reordering allowed (B-frames), as the other encoders.
//   - -a53cc 0: no closed captions from the source.
//   - -colorspace, -color_range tv: flagged as in software.
func videotoolboxEncoderArgs(o transcodeOptions) []string {
	args := []string{
		"-c:v", "h264_videotoolbox",
		"-allow_sw", "0",
		"-profile:v", "high",
		"-level:v", h264LevelIDC(o.Level),
		"-b:v", strconv.Itoa(o.BitRate),
		"-maxrate", strconv.Itoa(o.MaxRate),
		"-g", hwGOP,
		"-bf", "2",
		"-a53cc", "0",
		"-colorspace", outputMatrixFlag(o.Matrix),
		"-color_range", "tv",
	}
	return append(args, forcedKeyframes(o)...)
}

// outputMatrixFlag is o.Matrix when it is in colourMatrices, else bt709.
func outputMatrixFlag(m string) string {
	if !colourMatrices[m] {
		return "bt709"
	}
	return m
}

// forcedKeyframes is -force_key_frames with the planned starts, or nothing.
func forcedKeyframes(o transcodeOptions) []string {
	if len(o.KeyframesUS) == 0 {
		return nil
	}
	kf := make([]string, len(o.KeyframesUS))
	for i, t := range o.KeyframesUS {
		kf[i] = formatMicros(t)
	}
	return []string{"-force_key_frames", strings.Join(kf, ",")}
}

// hwEncoderArgs are the encoder options of o.HW.
func hwEncoderArgs(o transcodeOptions) []string {
	switch o.HW {
	case worker.HLSEncoderVAAPI:
		return vaapiEncoderArgs(o)
	case worker.HLSEncoderVideoToolbox:
		return videotoolboxEncoderArgs(o)
	}
	return nvencEncoderArgs(o)
}

// hwDeviceArgs open the run's device where the encoder needs one opened by
// name (VA-API); the others find theirs themselves.
func hwDeviceArgs(o transcodeOptions) []string {
	if o.HW == worker.HLSEncoderVAAPI {
		return []string{"-init_hw_device", "vaapi=" + vaapiDeviceName + ":" + o.VAAPIDevice}
	}
	return nil
}

// hwDecodeArgs are the input options of the GPU path.
func hwDecodeArgs(o transcodeOptions) []string {
	switch o.HW {
	case worker.HLSEncoderVAAPI:
		// Frames stay on the device for scale_vaapi and the encoder.
		return []string{"-hwaccel", "vaapi", "-hwaccel_device", vaapiDeviceName, "-hwaccel_output_format", "vaapi"}
	case worker.HLSEncoderVideoToolbox:
		// Frames come back to system memory for the software graph.
		return []string{"-hwaccel", "videotoolbox"}
	}
	// Frames stay on the GPU for scale_cuda and the encoder.
	return []string{"-hwaccel", "cuda", "-hwaccel_output_format", "cuda"}
}

// hwGraph is the run's filter graph.
func hwGraph(o transcodeOptions) string {
	switch {
	case o.HW == worker.HLSEncoderVAAPI && o.HWDecode:
		return vaapiGraph(o)
	case o.HW == worker.HLSEncoderVAAPI:
		return vaapiUpload(transcodeGraph(o))
	case o.HW == worker.HLSEncoderNVENC && o.HWDecode:
		return cudaGraph(o)
	}
	return transcodeGraph(o)
}

// hwArgs builds the ffmpeg vector of one hardware-encoded transcoding run,
// on the GPU path when o.HWDecode is set, else on the hybrid path.
func hwArgs(o transcodeOptions) []string {
	threads := threadCount(o.Threads)
	args := []string{"-nostdin"}
	args = append(args, commonInputArgs(o.Formats, o.Threads)...)
	// As in software: only the video stream is decoded, no autorotation
	// and no display matrix carried to the output.
	args = append(args, "-copyts", "-noautorotate", "-display_rotation", "0", "-an", "-sn", "-dn")
	args = append(args, hwDeviceArgs(o)...)
	if o.HWDecode {
		args = append(args, hwDecodeArgs(o)...)
	}
	if o.Seek {
		args = append(args, "-seek_timestamp", "1", "-noaccurate_seek", "-ss", formatMicros(o.SeekUS))
	}
	if o.Decoder != "" {
		args = append(args, "-c:v", o.Decoder)
	}
	args = append(args, "-i", o.Input)
	if o.HW == worker.HLSEncoderVAAPI {
		args = append(args, "-filter_hw_device", vaapiDeviceName)
	}
	args = append(args,
		"-filter_complex_threads", threads,
		"-filter_complex", hwGraph(o),
		"-map", "[v]",
	)
	if o.Frames > 0 {
		args = append(args, "-frames:v", strconv.Itoa(o.Frames))
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
	args = append(args, hwEncoderArgs(o)...)
	args = append(args,
		"-fps_mode", "passthrough",
		"-enc_time_base", transcodeTimeBase,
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

// hwCheckOptions are the options of the start-up check's encode for
// encoder hw: a small picture, a forced keyframe and the rate control of a
// low ladder rung (see nvencCheckArgs).
func hwCheckOptions(hw, preset, device string, lowPower bool) transcodeOptions {
	o := transcodeOptions{
		HW:    hw,
		Width: nvencCheckWidth, Height: nvencCheckHeight,
		BitRate: nvencCheckRate, MaxRate: nvencCheckRate + nvencCheckRate/4, BufSize: worker.TranscodeBufSize(nvencCheckRate),
		Preset: preset, Matrix: "smpte170m", KeyframesUS: []int64{nvencCheckForceUS},
		VAAPIDevice: device, LowPower: lowPower,
	}
	o.Level = pickH264Level(o.Width, o.Height, 25, o.MaxRate, o.BufSize)
	return o
}

// hwCheckArgs is the functional check of a hardware encoder: ten frames of
// a colour source (a filter, so no input), encoded with exactly the
// options jobs use (hwEncoderArgs) to the null muxer. It succeeds only
// with a driver, a device and an encoder that accepts every option.
func hwCheckArgs(o transcodeOptions) []string {
	graph := nvencCheckGraph
	args := []string{"-nostdin", "-hide_banner", "-v", "error"}
	if o.HW == worker.HLSEncoderVAAPI {
		args = append(args, hwDeviceArgs(o)...)
		args = append(args, "-filter_hw_device", vaapiDeviceName)
		graph = vaapiUpload(graph)
	}
	args = append(args, "-filter_complex", graph, "-map", "[v]", "-frames:v", nvencCheckFrames)
	args = append(args, hwEncoderArgs(o)...)
	return append(args, "-fps_mode", "passthrough", "-enc_time_base", transcodeTimeBase, "-f", "null", "-")
}
