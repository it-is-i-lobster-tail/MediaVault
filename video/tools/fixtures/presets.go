package main

import "strings"

// vcodec describes how a video preset is encoded and what a probe should see.
type vcodec struct {
	codec     string // ffprobe codec_name
	bitDepth  int
	hdr       string
	space     string
	primaries string
	transfer  string
	encoders  []string // preference order; the first available wins
	args      map[string][]string
	mp4Tag    string // -tag:v value, only valid in MP4
	unmakable string // non-empty: cannot be authored, with the reason
}

const (
	masterDisplay = "G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1)"
	x265Base      = "log-level=error:keyint=48:min-keyint=48"
)

func x265Args(pix, params string) []string {
	p := x265Base
	if params != "" {
		p += ":" + params
	}
	return []string{"-c:v", "libx265", "-preset", "ultrafast", "-crf", "34", "-pix_fmt", pix, "-x265-params", p}
}

func x264Args(profile string) []string {
	return []string{"-c:v", "libx264", "-preset", "ultrafast", "-crf", "33", "-profile:v", profile, "-pix_fmt", "yuv420p", "-g", "48"}
}

var hdrColour = []string{"-colorspace", "bt2020nc", "-color_primaries", "bt2020", "-color_range", "tv"}

var videoPresets = map[string]*vcodec{
	"h264":      {codec: "h264", bitDepth: 8, encoders: []string{"libx264"}, args: map[string][]string{"libx264": x264Args("main")}},
	"h264-high": {codec: "h264", bitDepth: 8, encoders: []string{"libx264"}, args: map[string][]string{"libx264": x264Args("high")}},
	// Interlaced (top field first, coded as fields): copy refuses it, so
	// playback transcodes it with deinterlacing.
	"h264-interlaced": {codec: "h264", bitDepth: 8, encoders: []string{"libx264"}, args: map[string][]string{
		"libx264": append(x264Args("high"), "-flags", "+ildct+ilme", "-x264-params", "interlaced=1:tff=1", "-field_order", "tt")}},
	"hevc": {codec: "hevc", bitDepth: 8, encoders: []string{"libx265"}, mp4Tag: "hvc1",
		args: map[string][]string{"libx265": x265Args("yuv420p", "")}},
	"hevc10": {codec: "hevc", bitDepth: 10, encoders: []string{"libx265"}, mp4Tag: "hvc1",
		args: map[string][]string{"libx265": x265Args("yuv420p10le", "")}},
	// A fixed bit rate with a filled buffer: high whatever the source
	// pattern (x265 pads to the CBR rate).
	"hevc-hbr": {codec: "hevc", bitDepth: 8, encoders: []string{"libx265"}, mp4Tag: "hvc1",
		args: map[string][]string{"libx265": {"-c:v", "libx265", "-preset", "ultrafast", "-b:v", "20M", "-pix_fmt", "yuv420p",
			"-x265-params", x265Base + ":strict-cbr=1:vbv-maxrate=20000:vbv-bufsize=20000:filler=1"}}},
	"hdr10": {codec: "hevc", bitDepth: 10, hdr: "hdr10", space: "bt2020nc", primaries: "bt2020", transfer: "smpte2084",
		encoders: []string{"libx265"}, mp4Tag: "hvc1",
		args: map[string][]string{"libx265": append(append(x265Args("yuv420p10le",
			"hdr10=1:hdr10-opt=1:repeat-headers=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc:master-display="+masterDisplay+":max-cll=1000,400"),
			hdrColour...), "-color_trc", "smpte2084")}},
	"hlg": {codec: "hevc", bitDepth: 10, hdr: "hlg", space: "bt2020nc", primaries: "bt2020", transfer: "arib-std-b67",
		encoders: []string{"libx265"}, mp4Tag: "hvc1",
		args: map[string][]string{"libx265": append(append(x265Args("yuv420p10le",
			"repeat-headers=1:colorprim=bt2020:transfer=arib-std-b67:colormatrix=bt2020nc"),
			hdrColour...), "-color_trc", "arib-std-b67")}},
	"dv8": {codec: "hevc", bitDepth: 10, hdr: "dolby_vision",
		unmakable: "Dolby Vision profile 8 cannot be authored: stock ffmpeg/libx265 cannot write a Dolby Vision RPU without an external RPU file"},
	"av1": {codec: "av1", bitDepth: 8, encoders: []string{"libsvtav1", "libaom-av1", "librav1e"}, args: map[string][]string{
		// One thread: threaded, SVT-AV1 2.3 at this preset writes a
		// different stream each run, some with packets no decoder takes.
		"libsvtav1":  {"-c:v", "libsvtav1", "-preset", "12", "-svtav1-params", "lp=1", "-crf", "42", "-g", "48", "-pix_fmt", "yuv420p"},
		"libaom-av1": {"-c:v", "libaom-av1", "-cpu-used", "8", "-crf", "42", "-b:v", "0", "-g", "48", "-pix_fmt", "yuv420p"},
		"librav1e":   {"-c:v", "librav1e", "-speed", "10", "-qp", "140", "-g", "48", "-pix_fmt", "yuv420p"},
	}},
	"vp9": {codec: "vp9", bitDepth: 8, encoders: []string{"libvpx-vp9"}, args: map[string][]string{
		"libvpx-vp9": {"-c:v", "libvpx-vp9", "-b:v", "0", "-crf", "42", "-deadline", "realtime", "-cpu-used", "8", "-g", "48", "-pix_fmt", "yuv420p"}}},
	"mpeg4": {codec: "mpeg4", bitDepth: 8, encoders: []string{"mpeg4"}, args: map[string][]string{
		"mpeg4": {"-c:v", "mpeg4", "-q:v", "8", "-tag:v", "XVID", "-pix_fmt", "yuv420p"}}},
	"mpeg2": {codec: "mpeg2video", bitDepth: 8, encoders: []string{"mpeg2video"}, args: map[string][]string{
		"mpeg2video": {"-c:v", "mpeg2video", "-q:v", "8", "-g", "12", "-pix_fmt", "yuv420p"}}},
}

// acodec describes an audio preset.
type acodec struct {
	codec    string // ffprobe codec_name
	channels int
	encoders []string
	args     map[string][]string
}

var audioPresets = map[string]*acodec{
	"aac":    {codec: "aac", channels: 2, encoders: []string{"aac"}, args: map[string][]string{"aac": {"-c:a", "aac", "-b:a", "96k"}}},
	"aac51":  {codec: "aac", channels: 6, encoders: []string{"aac"}, args: map[string][]string{"aac": {"-c:a", "aac", "-b:a", "192k"}}},
	"ac3":    {codec: "ac3", channels: 6, encoders: []string{"ac3"}, args: map[string][]string{"ac3": {"-c:a", "ac3", "-b:a", "384k"}}},
	"eac3":   {codec: "eac3", channels: 6, encoders: []string{"eac3"}, args: map[string][]string{"eac3": {"-c:a", "eac3", "-b:a", "256k"}}},
	"dts":    {codec: "dts", channels: 6, encoders: []string{"dca"}, args: map[string][]string{"dca": {"-c:a", "dca", "-strict", "-2", "-b:a", "768k"}}},
	"truehd": {codec: "truehd", channels: 6, encoders: []string{"truehd"}, args: map[string][]string{"truehd": {"-c:a", "truehd", "-strict", "-2"}}},
	"flac":   {codec: "flac", channels: 2, encoders: []string{"flac"}, args: map[string][]string{"flac": {"-c:a", "flac", "-compression_level", "0"}}},
	"opus": {codec: "opus", channels: 2, encoders: []string{"libopus", "opus"}, args: map[string][]string{
		"libopus": {"-c:a", "libopus", "-b:a", "64k"},
		"opus":    {"-c:a", "opus", "-strict", "-2", "-b:a", "64k"}}},
	"mp3": {codec: "mp3", channels: 2, encoders: []string{"libmp3lame"}, args: map[string][]string{"libmp3lame": {"-c:a", "libmp3lame", "-b:a", "96k"}}},
}

// subPreset maps an embedded subtitle codec (ffprobe name) to the encoder,
// the source text format we feed it, and whether it can be authored at all.
type subPreset struct {
	encoder   string
	srcFormat string // srt, ass, vtt
	unmakable string
}

var subPresets = map[string]subPreset{
	"subrip":   {encoder: "srt", srcFormat: "srt"},
	"ass":      {encoder: "ass", srcFormat: "ass"},
	"mov_text": {encoder: "mov_text", srcFormat: "srt"},
	"webvtt":   {encoder: "webvtt", srcFormat: "vtt"},
	"dvd_subtitle": {encoder: "dvdsub", srcFormat: "srt",
		unmakable: "ffmpeg's dvdsub encoder only converts bitmap to bitmap and ffmpeg has no bitmap subtitle source; PGS/VobSub cannot be authored"},
}

// sourcePatterns are the lavfi video sources cycled over by file name.
var sourcePatterns = []string{"testsrc2", "smptebars", "mandelbrot", "testsrc", "rgbtestsrc", "gradients", "smptehdbars", "pal75bars"}

// perStream rewrites flag/value pairs so each flag targets one output stream,
// e.g. -c:a -> -c:a:2 and -crf -> -crf:v:0.
func perStream(args []string, kind string, idx int) []string {
	out := make([]string, 0, len(args))
	for i := 0; i+1 < len(args); i += 2 {
		f := args[i]
		switch {
		case strings.HasSuffix(f, ":"+kind):
			f = f + ":" + itoa(idx)
		case !strings.Contains(f, ":"):
			f = f + ":" + kind + ":" + itoa(idx)
		}
		out = append(out, f, args[i+1])
	}
	return out
}
