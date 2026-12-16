package mediaworker

import (
	"strconv"
	"strings"
)

// Demuxer allowlists. A file that ffmpeg would open with any other demuxer
// is rejected as unsupported. This matters even with -protocol_whitelist
// file: playlist-style demuxers (hls, concat, image2 sequences, ...) could
// otherwise follow file: references to other paths on the worker.
// Entries missing from a custom ffmpeg build are harmless; New logs them.
var (
	// mediaFormats are containers accepted for probe, embedded-cover and
	// frame jobs.
	mediaFormats = []string{
		"mov", "matroska", "avi", "mpegts", "mpeg", "flv", "asf",
		"ogg", "dv", "wtv", "mpegvideo", "h264", "hevc",
	}
	// imageFormats are demuxers accepted for image-file jobs. Inputs reach
	// ffmpeg as /proc/self/fd/N, which has no extension, so content-probing
	// *_pipe demuxers are the ones that match.
	imageFormats = []string{
		"png_pipe", "jpeg_pipe", "webp_pipe", "gif", "gif_pipe",
		"bmp_pipe", "tiff_pipe",
	}
)

// Probing effort caps: large enough for MKVs with many tracks, small
// enough that a hostile file cannot make ffprobe read gigabytes.
const (
	probeSizeBytes   = 20_000_000
	analyzeDurationU = 15_000_000 // microseconds
)

// maxThreads caps the threads a child may use for decoding, filtering and
// encoding. ffmpeg's default ("auto") is one thread per CPU, and a hostile
// file is cheaper to contain on a few. 0 in an options struct means this.
const maxThreads = 4

// threadCount returns n clamped to 1..maxThreads, maxThreads when unset.
func threadCount(n int) string {
	if n <= 0 || n > maxThreads {
		n = maxThreads
	}
	return strconv.Itoa(n)
}

// commonInputArgs are given to every ffmpeg/ffprobe invocation that opens
// the input, before the input.
//
// Invariant: no element is derived from a request path or from file
// content. The input is always inputURL (the inherited descriptor), so a
// file name never reaches argv, even one that starts with '-'.
// -protocol_whitelist and -format_whitelist also bind every nested open a
// demuxer might attempt (playlists, references), so content cannot steer
// the child to another file or to the network.
func commonInputArgs(formats []string, threads int) []string {
	return []string{
		"-hide_banner",
		"-v", "error",
		"-protocol_whitelist", "file",
		"-format_whitelist", strings.Join(formats, ","),
		"-probesize", strconv.Itoa(probeSizeBytes),
		"-analyzeduration", strconv.Itoa(analyzeDurationU),
		"-threads", threadCount(threads),
		// AVI stores no presentation times for B-frames (DivX, Xvid):
		// without generated ones a keyframe index, a cut and a segment's
		// times would each fall back to decode times differently.
		// Streams that carry presentation times are left as they are.
		"-fflags", "+genpts",
	}
}

// probeOptions are the inputs to probeArgs.
type probeOptions struct {
	// Input is the ffmpeg URL of the input, e.g. "file:/proc/self/fd/3".
	Input string
	// Formats is the demuxer allowlist.
	Formats []string
	// Threads caps decoder threads; 0 means maxThreads.
	Threads int
}

// probeLeadPackets is how many of the file's first packets (all streams
// together) a probe lists, for the first packet time of each stream (see
// fixStarts).
const probeLeadPackets = "%+#64"

// probeArgs builds the ffprobe argument vector (without argv[0]).
// ffprobe has no -nostdin; the child's stdin is /dev/null instead.
func probeArgs(o probeOptions) []string {
	args := commonInputArgs(o.Formats, o.Threads)
	args = append(args,
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		"-show_chapters",
		"-read_intervals", probeLeadPackets,
		"-show_entries", "packet=stream_index,pts,flags",
		"-i", o.Input,
	)
	return args
}

// scaleOutput is one JPEG rendition: exact output dimensions and the
// ffmpeg URL to write it to.
type scaleOutput struct {
	Width, Height int
	Output        string
}

// imageOptions are the inputs to imageArgs.
type imageOptions struct {
	Input   string
	Formats []string
	// SeekMS seeks the input before decoding when > 0.
	SeekMS int64
	// StreamIndex is the absolute stream index to decode.
	StreamIndex int
	// Rotation is the clockwise display rotation to apply: 90, 180 or
	// 270; anything else applies none. ffmpeg's own autorotation is
	// disabled so that the worker's reading of the display matrix (exact
	// quarter turns only) is the one that counts and matches the reported
	// dimensions.
	Rotation int
	// Threads caps decoder, filter and encoder threads; 0 means maxThreads.
	Threads int
	Outputs []scaleOutput
}

// jpegQuality is the mjpeg -q:v value (2 best .. 31 worst).
const jpegQuality = 3

// imageArgs builds the ffmpeg argument vector (without argv[0]) that
// decodes one frame and writes every rendition in a single run.
func imageArgs(o imageOptions) []string {
	threads := threadCount(o.Threads)
	args := []string{"-nostdin"}
	args = append(args, commonInputArgs(o.Formats, o.Threads)...)
	// Only the picked video stream is decoded: audio, subtitle and data
	// streams are discarded at the demuxer, so no subtitle decoder (or
	// anything that might look for fonts) runs on file content.
	args = append(args, "-noautorotate", "-an", "-sn", "-dn")
	if o.SeekMS > 0 {
		args = append(args, "-ss", formatSeconds(o.SeekMS))
	}
	args = append(args, "-i", o.Input)

	// [0:N]split=K[s0]...;[s0]scale=W:H:flags=lanczos,setsar=1,format=yuvj420p[o0];...
	// with a rotation filter before split when the picture is turned.
	var g strings.Builder
	g.WriteString("[0:")
	g.WriteString(strconv.Itoa(o.StreamIndex))
	g.WriteString("]")
	switch o.Rotation {
	case 90:
		g.WriteString("transpose=clock,")
	case 180:
		g.WriteString("hflip,vflip,")
	case 270:
		g.WriteString("transpose=cclock,")
	}
	g.WriteString("split=")
	g.WriteString(strconv.Itoa(len(o.Outputs)))
	for i := range o.Outputs {
		g.WriteString("[s" + strconv.Itoa(i) + "]")
	}
	for i, out := range o.Outputs {
		g.WriteString(";[s" + strconv.Itoa(i) + "]scale=")
		g.WriteString(strconv.Itoa(out.Width) + ":" + strconv.Itoa(out.Height))
		g.WriteString(":flags=lanczos,setsar=1,format=yuvj420p[o" + strconv.Itoa(i) + "]")
	}
	args = append(args, "-filter_complex_threads", threads, "-filter_complex", g.String())

	for i, out := range o.Outputs {
		args = append(args,
			"-map", "[o"+strconv.Itoa(i)+"]",
			"-frames:v", "1",
			"-c:v", "mjpeg",
			"-q:v", strconv.Itoa(jpegQuality),
			"-map_metadata", "-1",
			"-threads", threads,
			"-f", "mjpeg",
			"-y", out.Output,
		)
	}
	return args
}

// formatSeconds renders milliseconds as seconds with millisecond precision.
func formatSeconds(ms int64) string {
	return strconv.FormatInt(ms/1000, 10) + "." + leftPad3(ms%1000)
}

func leftPad3(n int64) string {
	s := strconv.FormatInt(n, 10)
	for len(s) < 3 {
		s = "0" + s
	}
	return s
}

// versionArgs asks a binary for its version.
func versionArgs() []string { return []string{"-hide_banner", "-version"} }
