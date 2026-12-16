package mediaworker

import (
	"strconv"
	"strings"
)

// Argument vectors for phase-2 jobs: keyframe index, subtitle conversion
// and HLS repackaging. The same invariant as commonInputArgs holds: no
// element is derived from a request path or from file content; numbers come
// from validated integers and every name from a fixed table.
//
// Timestamps. ffmpeg's default output timeline subtracts the start time of
// the streams it uses (not the container's start time), and -start_at_zero
// does the same, so a job mapping one stream would land on a timeline that
// differs per stream. Every vector here therefore keeps the file's own
// timestamps (-copyts), seeks by absolute timestamp (-seek_timestamp 1) and
// moves the output onto the protocol timeline with an explicit
// -output_ts_offset of minus the container's start time, which the worker
// reads from ffprobe first (with audio priming skipped, see fixStarts).

// keyframesOptions are the inputs to keyframesArgs.
type keyframesOptions struct {
	Input   string
	Formats []string
	Threads int
	// Stream is the absolute index of the video stream.
	Stream int
}

// keyframesArgs builds the ffprobe vector that lists one stream's packets,
// presentation and decoding times and flags only. Nothing is decoded beyond
// what stream detection needs; the output is one compact line per packet.
func keyframesArgs(o keyframesOptions) []string {
	args := commonInputArgs(o.Formats, o.Threads)
	args = append(args,
		"-select_streams", strconv.Itoa(o.Stream),
		"-show_entries", "packet=pts_time,dts_time,duration_time,size,flags",
		"-print_format", "compact",
		"-i", o.Input,
	)
	return args
}

// External subtitle demuxers, chosen from the file extension. Only one is
// allowed per job, and it is also forced with -f, so content cannot make
// ffmpeg pick another demuxer.
var subtitleFileFormats = map[string]string{
	".srt": "srt",
	".ass": "ass",
	".ssa": "ass",
	".vtt": "webvtt",
}

// subtitleCharsetFallback is assumed for an external subtitle file that is
// not valid UTF-8 (nor UTF-16 with a BOM, which ffmpeg detects itself):
// legacy SubRip files are overwhelmingly Windows-1252.
const subtitleCharsetFallback = "CP1252"

// subtitleOutput is the WebVTT file a subtitle job writes, relative to the
// child's working directory (the job's private scratch directory).
const subtitleOutput = "file:sub.vtt"

// subtitleOptions are the inputs to subtitleArgs.
type subtitleOptions struct {
	Input   string
	Threads int
	// Formats is the demuxer allowlist: mediaFormats for an embedded
	// stream, or exactly one subtitleFileFormats value for a file.
	Formats []string
	// ForceFormat, when set, is passed as -f before the input (external
	// files).
	ForceFormat string
	// Charset, when set, is passed as -sub_charenc (external files only).
	Charset string
	// Stream is the absolute stream index to convert (0 for a file).
	Stream int
	// OffsetUS is added to every cue time: minus the container's start
	// time for an embedded stream, 0 for a file (whose own times are
	// already the protocol timeline).
	OffsetUS int64
}

// subtitleArgs builds the ffmpeg vector converting one text subtitle stream
// to WebVTT on the protocol timeline.
func subtitleArgs(o subtitleOptions) []string {
	args := []string{"-nostdin"}
	args = append(args, commonInputArgs(o.Formats, o.Threads)...)
	args = append(args, "-copyts")
	if o.Charset != "" {
		args = append(args, "-sub_charenc", o.Charset)
	}
	if o.ForceFormat != "" {
		args = append(args, "-f", o.ForceFormat)
	}
	args = append(args, "-i", o.Input,
		"-map", "0:"+strconv.Itoa(o.Stream),
		"-map_metadata", "-1",
		"-map_chapters", "-1",
		"-c:s", "webvtt",
	)
	if o.OffsetUS != 0 {
		args = append(args, "-output_ts_offset", formatMicros(o.OffsetUS))
	}
	args = append(args,
		"-fflags", "+bitexact",
		"-f", "webvtt",
		"-y", subtitleOutput,
	)
	return args
}

// subtitlesOutput is the WebVTT file the i-th requested stream of a
// several-stream subtitle job is written to, relative to the child's
// working directory. i is a position in the request, never a stream index
// or other request text.
func subtitlesOutput(i int) string { return "file:sub-" + strconv.Itoa(i) + ".vtt" }

// subtitlesOptions are the inputs to subtitlesArgs.
type subtitlesOptions struct {
	Input   string
	Formats []string
	Threads int
	// Streams are the absolute indexes of the text subtitle streams to
	// convert; output i holds Streams[i].
	Streams []int
	// OffsetUS is minus the container's start time (see subtitleOptions).
	OffsetUS int64
}

// subtitlesArgs builds the ffmpeg vector converting several text subtitle
// streams of one media file to WebVTT in a single read of the file: one
// input, one output per stream, each exactly as subtitleArgs writes it.
func subtitlesArgs(o subtitlesOptions) []string {
	args := []string{"-nostdin"}
	args = append(args, commonInputArgs(o.Formats, o.Threads)...)
	args = append(args, "-copyts", "-i", o.Input)
	for i, st := range o.Streams {
		args = append(args,
			"-map", "0:"+strconv.Itoa(st),
			"-map_metadata", "-1",
			"-map_chapters", "-1",
			"-c:s", "webvtt",
		)
		if o.OffsetUS != 0 {
			args = append(args, "-output_ts_offset", formatMicros(o.OffsetUS))
		}
		args = append(args,
			"-fflags", "+bitexact",
			"-f", "webvtt",
			"-y", subtitlesOutput(i),
		)
	}
	return args
}

// HLS audio encoders by protocol mode, with their priming (samples the
// encoder emits before the first input sample) and frame size in samples.
type audioEncoder struct {
	codec   string
	priming int64
	frame   int64
	// lossless encoders take no bit rate but a fixed frame size (FLAC's
	// own choice depends on the sample rate; fixing it keeps the cut
	// tolerance and the bytes predictable) and an explicit sample format
	// (the bit depth).
	lossless bool
}

var audioEncoders = map[string]audioEncoder{
	"aac":  {codec: "aac", priming: 1024, frame: 1024},
	"eac3": {codec: "eac3", priming: 256, frame: 1536},
	"flac": {codec: "flac", priming: 0, frame: 4608, lossless: true},
}

// hlsAudioRate is the output sample rate of lossy converted audio: E-AC-3
// only takes 32/44.1/48 kHz, and 48 kHz is what every player handles.
const hlsAudioRate = 48000

// flacRate is the output sample rate of a FLAC job: the source's when it
// is a common rate up to 96 kHz (so nothing is resampled), 96 kHz above
// that, and hlsAudioRate for anything unusual or unknown.
func flacRate(source int) int {
	switch {
	case source == 44100 || source == 48000 || source == 88200 || source == 96000:
		return source
	case source > 96000:
		return 96000
	}
	return hlsAudioRate
}

// flacSampleFormat is the encoder input format of a FLAC job, which sets
// the bit depth: 16 bits for a source decoded at 16 bits or less, else 24
// (the encoder writes s32 input as 24 bits; FLAC's 32-bit mode is not
// something players take). bitsPerRawSample and sampleFmt are ffprobe's.
func flacSampleFormat(bitsPerRawSample int, sampleFmt string) string {
	if bitsPerRawSample > 0 && bitsPerRawSample <= 16 {
		return "s16"
	}
	if bitsPerRawSample <= 0 && (strings.HasPrefix(sampleFmt, "s16") || strings.HasPrefix(sampleFmt, "u8")) {
		return "s16"
	}
	return "s32"
}

// hlsSegmentFormatOptions configure the MP4 muxer that writes each segment
// file. Every file is a complete fragmented MP4 (ftyp, moov, then moof and
// mdat); the worker serves the ftyp+moov part once as the init segment and
// the rest as the media segment.
//
//   - empty_moov+delay_moov: an init segment without samples, written once
//     the first packets are known (E-AC-3 needs a parsed packet for dec3).
//   - frag_discont: each file's first tfdt is the absolute decoding time of
//     its first sample instead of restarting at zero.
//   - negative_cts_offsets: the first sample's decoding time equals its
//     presentation time, so tfdt is the segment's start on the protocol
//     timeline and the moov carries no edit list that depends on where a
//     run started; init segments of different runs are then identical.
//   - frag_keyframe: a fragment per GOP for video; frag_size bounds the
//     memory the muxer holds for one fragment of a hostile stream.
//   - skip_trailer: no mfra index, which a segment does not need.
//   - avoid_negative_ts=disabled and bitexact: no timestamp shifting and no
//     version strings, so the bytes depend only on the input.
//   - movie_timescale is the default, but the segment muxer's later files
//     otherwise get the track's timescale in mvhd, which would make their
//     init part differ from the first file's.
const hlsSegmentFormatOptions = "movflags=+frag_keyframe+empty_moov+delay_moov+default_base_moof+frag_discont+negative_cts_offsets+skip_trailer" +
	":frag_size=67108864:movie_timescale=1000:avoid_negative_ts=disabled:fflags=+bitexact"

// Fixed names inside an HLS run's working directory.
const (
	hlsSegmentPattern = "file:seg-%d.m4s"
	hlsSegmentList    = "file:segments.csv"
)

// hlsOptions are the inputs to hlsFirstPacketArgs and hlsArgs.
type hlsOptions struct {
	Input   string
	Formats []string
	Threads int
	// Stream is the absolute stream index.
	Stream int
	// SeekUS, when Seek is set, is the absolute input timestamp (the
	// file's own timeline, microseconds) to seek to before reading.
	Seek   bool
	SeekUS int64
	// OffsetUS is added to every output timestamp: minus the container's
	// start time, which puts the output on the protocol timeline.
	OffsetUS int64
	// Video selects a video job; otherwise an audio job.
	Video bool
	// VideoTag is "", "hvc1" or "dvh1".
	VideoTag string
	// Unofficial passes strict=unofficial to the MP4 muxer so that it
	// writes Dolby Vision configuration boxes.
	Unofficial bool
	// UnpackBFrames applies mpeg4_unpack_bframes (MPEG-4 Part 2 video);
	// it leaves a stream without packed B-frames unchanged.
	UnpackBFrames bool
	// AudioEncoder is "" (copy) or an audioEncoders key.
	AudioEncoder string
	// AudioChannels is the output channel count of a converting mode.
	AudioChannels int
	// AudioBitRate in bits per second (lossy converting modes only).
	AudioBitRate int
	// AudioRate is the output sample rate of a converting mode; 0 means
	// hlsAudioRate.
	AudioRate int
	// AudioSampleFmt is the encoder input format of a lossless mode, "s16"
	// or "s32".
	AudioSampleFmt string
	// TrimUS is the absolute input timestamp of the first sample fed to
	// the audio encoder (converting modes only).
	TrimUS int64
	// FillEndUS, when after TrimUS, is the absolute input timestamp up to
	// which a converting job's output runs at least: silence is mixed
	// under the input from TrimUS to there, so a run whose input audio
	// ends early, or has none left at all, still covers the plan
	// (converting modes only).
	FillEndUS int64
	// EmptySegments makes the segment muxer write a file without samples
	// for a planned span that has no packets instead of putting the next
	// packet there, so that file numbers stay segment numbers across a
	// gap in the audio (audio jobs).
	EmptySegments bool
	// CutsUS are the segment boundaries in microseconds relative to the
	// run's first output packet (the segment muxer measures from it),
	// increasing. Empty writes one file to the end.
	CutsUS []int64
	// DeltaUS is the segment muxer's tolerance for a boundary.
	DeltaUS int64
	// StartNumber is the index of the first file written.
	StartNumber int
}

// hlsInputArgs are the part shared by the first-packet probe and the run:
// input, seek, stream selection, codec and output timeline.
func hlsInputArgs(o hlsOptions) []string {
	args := []string{"-nostdin"}
	args = append(args, commonInputArgs(o.Formats, o.Threads)...)
	args = append(args, "-copyts")
	if o.Seek {
		// -noaccurate_seek: ffmpeg's own trimming after a timestamp seek
		// adds the start time a second time; converting jobs trim
		// explicitly with atrim instead, and copying jobs start at the
		// packet the seek lands on.
		args = append(args, "-seek_timestamp", "1", "-noaccurate_seek", "-ss", formatMicros(o.SeekUS))
	}
	args = append(args, "-i", o.Input)
	enc, convert := audioEncoders[o.AudioEncoder]
	convert = convert && !o.Video
	if convert {
		args = append(args,
			"-filter_complex_threads", threadCount(o.Threads),
			"-filter_complex", audioFillGraph(o),
			"-map", "[o]",
		)
	} else {
		args = append(args, "-map", "0:"+strconv.Itoa(o.Stream))
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1")
	switch {
	case o.Video:
		args = append(args, "-c:v", "copy")
		if o.VideoTag != "" {
			args = append(args, "-tag:v", o.VideoTag)
		}
		if o.UnpackBFrames {
			args = append(args, "-bsf:v", "mpeg4_unpack_bframes")
		}
	case !convert:
		args = append(args, "-c:a", "copy")
	default:
		args = append(args, "-c:a", enc.codec)
		if enc.lossless {
			args = append(args,
				"-frame_size", strconv.FormatInt(enc.frame, 10),
				"-sample_fmt", o.AudioSampleFmt,
			)
		} else {
			args = append(args, "-b:a", strconv.Itoa(o.AudioBitRate))
		}
		args = append(args,
			"-ac", strconv.Itoa(o.AudioChannels),
			"-ar", strconv.Itoa(o.audioRate()),
			"-threads", threadCount(o.Threads),
		)
	}
	if o.OffsetUS != 0 {
		args = append(args, "-output_ts_offset", formatMicros(o.OffsetUS))
	}
	args = append(args, "-avoid_negative_ts", "disabled", "-fflags", "+bitexact")
	return args
}

// audioRate is the output sample rate of a converting run.
func (o hlsOptions) audioRate() int {
	if o.AudioRate > 0 {
		return o.AudioRate
	}
	return hlsAudioRate
}

// audioFillGraph is the filter graph of a converting audio job, built from
// numbers only (R is the output sample rate, 48000 for the lossy modes):
//
//	[0:N]atrim=start=T,aresample=R:async=1:first_pts=P,aformat=sample_fmts=fltp:channel_layouts=Cc[a];
//	anullsrc=r=R:cl=Cc:d=D,asetpts=PTS+P[s];[s][a]amix=inputs=2:duration=longest:normalize=0[o]
//
// The trim keeps the encoder's first packet, which starts its priming
// before the first input sample, at or after zero (MP4 fragment times
// cannot be negative) and makes a run that seeks start at an exact sample.
// aresample's async mode with first_pts makes the audio continuous from
// the trim point on: it inserts silence where the input starts later or has
// a gap (it never stretches, and drops samples only where input times
// overlap by more than 0.1 s). The silence bed, present when FillEndUS is
// after TrimUS, starts at the trim point and runs to FillEndUS; amix (unit
// weights, no normalisation, so the input passes unchanged) carries the
// output on to there when the input ends early or has nothing left. The
// sample format and layout are fixed before the mix so that the bed cannot
// pull the input to another layout. Planar float holds 24-bit samples
// exactly, and the bed adds zeros, so FLAC output stays lossless.
func audioFillGraph(o hlsOptions) string {
	r := int64(o.audioRate())
	rate := strconv.FormatInt(r, 10)
	layout := audioLayout(o.AudioEncoder, o.AudioChannels)
	first := strconv.FormatInt(floorDiv(o.TrimUS*r+500_000, 1_000_000), 10)
	g := "[0:" + strconv.Itoa(o.Stream) + "]atrim=start=" + formatMicros(o.TrimUS) +
		",aresample=" + rate + ":async=1:first_pts=" + first +
		",aformat=sample_fmts=fltp:channel_layouts=" + layout
	if o.FillEndUS > o.TrimUS {
		g += "[a];anullsrc=r=" + rate + ":cl=" + layout + ":d=" + formatMicros(o.FillEndUS-o.TrimUS) +
			",asetpts=PTS+" + first + "[s];[s][a]amix=inputs=2:duration=longest:normalize=0"
	}
	return g + "[o]"
}

// audioLayout is the channel layout a converting job's graph fixes. Six
// channels of AAC are the standard 5.1 layout: a source in 5.1 with back
// or side surrounds, or 7.1, is mapped onto it by the resampler, and the
// encoder writes the 5.1 channel configuration players expect. Everything
// else is a bare channel count, as before (FLAC and E-AC-3 keep the
// source's order; AAC in play sessions is at most stereo).
func audioLayout(encoder string, channels int) string {
	if encoder == "aac" && channels == 6 {
		return "5.1"
	}
	return strconv.Itoa(channels) + "c"
}

// hlsFirstPacketArgs builds the short ffmpeg run that prints the first
// output packet of exactly the run hlsArgs would start (same input, seek
// and codec options) as framecrc on stdout. The segment muxer measures its
// boundaries from that packet, so the worker needs its timestamp.
func hlsFirstPacketArgs(o hlsOptions) []string {
	args := hlsInputArgs(o)
	return append(args, "-frames", "1", "-f", "framecrc", "pipe:1")
}

// hlsArgs builds the ffmpeg vector of one HLS run: one stream, copied or
// converted, cut by the segment muxer into fragmented MP4 files at CutsUS,
// with a CSV list of the finished files.
func hlsArgs(o hlsOptions) []string {
	args := hlsInputArgs(o)
	fmtOpts := hlsSegmentFormatOptions
	if o.Unofficial {
		fmtOpts += ":strict=unofficial"
	}
	args = append(args,
		"-f", "segment",
		"-segment_format", "mp4",
		"-segment_format_options", fmtOpts,
		"-segment_list", hlsSegmentList,
		"-segment_list_type", "csv",
		"-segment_time_delta", formatMicros(o.DeltaUS),
		"-segment_start_number", strconv.Itoa(o.StartNumber),
	)
	if o.EmptySegments {
		args = append(args, "-write_empty_segments", "1")
	}
	if len(o.CutsUS) > 0 {
		cuts := make([]string, len(o.CutsUS))
		for i, c := range o.CutsUS {
			cuts[i] = formatMicros(c)
		}
		args = append(args, "-segment_times", strings.Join(cuts, ","))
	} else {
		// One file to the end. The segment muxer's default would cut every
		// two seconds.
		args = append(args, "-segment_time", "1000000000")
	}
	return append(args, "-y", hlsSegmentPattern)
}

// formatMicros renders microseconds as seconds with six decimals.
func formatMicros(us int64) string {
	neg := us < 0
	if neg {
		us = -us
	}
	frac := strconv.FormatInt(us%1_000_000, 10)
	for len(frac) < 6 {
		frac = "0" + frac
	}
	s := strconv.FormatInt(us/1_000_000, 10) + "." + frac
	if neg {
		s = "-" + s
	}
	return s
}
