package mediaworker

import (
	"regexp"
	"slices"
	"strings"
	"testing"
)

// hlsVectors are the phase-2 argument lists under golden test: keyframe
// index, subtitle conversion, and the HLS first-packet probe and run in
// each mode.
func hlsVectors() []argVector {
	video := hlsOptions{Input: inputURL, Formats: mediaFormats, Stream: 0, OffsetUS: -2_779_000, Video: true, DeltaUS: 1000}
	audioCopy := hlsOptions{Input: inputURL, Formats: mediaFormats, Stream: 1, OffsetUS: -2_779_000, DeltaUS: 1}
	aac := hlsOptions{Input: inputURL, Formats: mediaFormats, Stream: 2, AudioEncoder: "aac", AudioChannels: 2, AudioBitRate: 128_000, TrimUS: 21_333, DeltaUS: 1}
	eac3 := hlsOptions{Input: inputURL, Formats: mediaFormats, Stream: 2, OffsetUS: -1_400_000, AudioEncoder: "eac3", AudioChannels: 6, AudioBitRate: 640_000, DeltaUS: 1}

	videoSeek := video
	videoSeek.Seek, videoSeek.SeekUS = true, 2_779_000+12_021_999
	videoSeek.VideoTag = "hvc1"
	videoSeek.CutsUS, videoSeek.StartNumber = []int64{6_000_000, 12_000_000}, 3

	dv := video
	dv.VideoTag, dv.Unofficial = "dvh1", true
	dv.CutsUS, dv.StartNumber = []int64{6_021_000}, 1
	xvid := video
	xvid.UnpackBFrames = true

	videoStart := video
	videoStart.CutsUS, videoStart.StartNumber = []int64{6_000_000, 12_000_000, 18_000_000}, 1

	copySeek := audioCopy
	copySeek.Seek, copySeek.SeekUS = true, 2_779_000+11_021_000
	copySeek.CutsUS, copySeek.StartNumber = []int64{1_205_334, 7_205_334}, 2

	aacStart := aac
	aacStart.CutsUS, aacStart.StartNumber = []int64{6_000_000}, 1

	eac3Seek := eac3
	eac3Seek.Seek, eac3Seek.SeekUS = true, 1_400_000+23_000_000
	eac3Seek.TrimUS = eac3Seek.SeekUS
	eac3Seek.CutsUS, eac3Seek.StartNumber = []int64{1_005_333}, 4
	eac3Seek.EmptySegments = true

	// Converting with the silence bed to the end of the file, and copying
	// with empty files for spans without audio.
	aacFill := aac
	aacFill.FillEndUS = 1_800_000_000
	aacFill.CutsUS, aacFill.StartNumber, aacFill.EmptySegments = []int64{6_000_000, 12_000_000}, 1, true
	eac3FillSeek := eac3Seek
	eac3FillSeek.FillEndUS = 1_400_000 + 600_000_000
	copyEmpty := copySeek
	copyEmpty.EmptySegments = true

	// FLAC: 7.1 at 96 kHz and 24 bits from the start, a 16-bit 48 kHz
	// seek, and the silence bed at the source rate.
	flac := hlsOptions{Input: inputURL, Formats: mediaFormats, Stream: 1, OffsetUS: -1_400_000, AudioEncoder: "flac", AudioChannels: 8,
		AudioRate: 96000, AudioSampleFmt: "s32", TrimUS: 1_400_000, DeltaUS: 1, EmptySegments: true}
	flac.CutsUS, flac.StartNumber = []int64{6_000_000}, 1
	flacSeek := flac
	flacSeek.AudioChannels, flacSeek.AudioRate, flacSeek.AudioSampleFmt = 2, 48000, "s16"
	flacSeek.Seek, flacSeek.SeekUS = true, 1_400_000+23_000_000
	flacSeek.TrimUS = flacSeek.SeekUS
	flacSeek.CutsUS, flacSeek.StartNumber = []int64{1_000_000, 7_000_000}, 4
	flacFill := flac
	flacFill.FillEndUS = 1_400_000 + 600_000_000

	// AAC 5.1 (a download's surround mode): the standard 5.1 layout, a
	// seek with the silence bed.
	aac51 := aacFill
	aac51.AudioChannels, aac51.AudioBitRate = 6, 384_000
	aac51Seek := aac51
	aac51Seek.Seek, aac51Seek.SeekUS = true, 23_000_000
	aac51Seek.TrimUS = aac51Seek.SeekUS
	aac51Seek.CutsUS, aac51Seek.StartNumber = []int64{1_000_000, 7_000_000}, 4

	return append([]argVector{
		{"keyframes_stream0", keyframesArgs(keyframesOptions{Input: inputURL, Formats: mediaFormats, Stream: 0}), "probe"},
		{"keyframes_stream5_threads2", keyframesArgs(keyframesOptions{Input: inputURL, Formats: mediaFormats, Stream: 5, Threads: 2}), "probe"},
		{"subtitle_embedded_offset", subtitleArgs(subtitleOptions{Input: inputURL, Formats: mediaFormats, Stream: 3, OffsetUS: -2_779_000}), "subtitle"},
		{"subimage_pgs_offset", pgsArgs(pgsOptions{Input: inputURL, Formats: mediaFormats, Stream: 4, OffsetUS: -2_779_000}), "subtitle"},
		{"subimage_pgs", pgsArgs(pgsOptions{Input: inputURL, Formats: mediaFormats, Stream: 3, Threads: 2}), "subtitle"},
		{"subimage_vobsub_packets", vobsubPacketsArgs(vobsubPacketsOptions{Input: inputURL, Formats: mediaFormats, Stream: 5}), "probe"},
		{"subtitle_embedded", subtitleArgs(subtitleOptions{Input: inputURL, Formats: mediaFormats, Stream: 2}), "subtitle"},
		{"subtitle_file_srt", subtitleArgs(subtitleOptions{Input: inputURL, Formats: []string{"srt"}, ForceFormat: "srt"}), "subtitle"},
		{"subtitle_file_srt_cp1252", subtitleArgs(subtitleOptions{Input: inputURL, Formats: []string{"srt"}, ForceFormat: "srt", Charset: subtitleCharsetFallback}), "subtitle"},
		{"subtitle_file_ass", subtitleArgs(subtitleOptions{Input: inputURL, Formats: []string{"ass"}, ForceFormat: "ass"}), "subtitle"},
		{"subtitle_file_vtt", subtitleArgs(subtitleOptions{Input: inputURL, Formats: []string{"webvtt"}, ForceFormat: "webvtt"}), "subtitle"},
		{"subtitles_one", subtitlesArgs(subtitlesOptions{Input: inputURL, Formats: mediaFormats, Streams: []int{2}}), "subtitle"},
		{"subtitles_three_offset", subtitlesArgs(subtitlesOptions{Input: inputURL, Formats: mediaFormats, Threads: 2, Streams: []int{4, 2, 7}, OffsetUS: -2_779_000}), "subtitle"},
		{"hls_first_packet_video", hlsFirstPacketArgs(video), "hls"},
		{"hls_first_packet_eac3_seek", hlsFirstPacketArgs(eac3Seek), "hls"},
		{"hls_video_start", hlsArgs(videoStart), "hls"},
		{"hls_video_seek_hvc1", hlsArgs(videoSeek), "hls"},
		{"hls_video_dvh1", hlsArgs(dv), "hls"},
		{"hls_video_mpeg4", hlsArgs(xvid), "hls"},
		{"hls_video_to_end", hlsArgs(video), "hls"},
		{"hls_audio_copy_seek", hlsArgs(copySeek), "hls"},
		{"hls_audio_aac_start", hlsArgs(aacStart), "hls"},
		{"hls_audio_eac3_seek", hlsArgs(eac3Seek), "hls"},
		{"hls_first_packet_aac_fill", hlsFirstPacketArgs(aacFill), "hls"},
		{"hls_first_packet_copy_start", hlsFirstPacketArgs(audioCopy), "hls"},
		{"hls_audio_aac_fill_start", hlsArgs(aacFill), "hls"},
		{"hls_audio_eac3_fill_seek", hlsArgs(eac3FillSeek), "hls"},
		{"hls_audio_copy_empty_segments", hlsArgs(copyEmpty), "hls"},
		{"hls_first_packet_flac_seek", hlsFirstPacketArgs(flacSeek), "hls"},
		{"hls_audio_flac_start", hlsArgs(flac), "hls"},
		{"hls_audio_flac_seek", hlsArgs(flacSeek), "hls"},
		{"hls_audio_flac_fill_start", hlsArgs(flacFill), "hls"},
		{"hls_audio_aac51_fill_start", hlsArgs(aac51), "hls"},
		{"hls_audio_aac51_fill_seek", hlsArgs(aac51Seek), "hls"},
		{"hls_first_packet_aac51_seek", hlsFirstPacketArgs(aac51Seek), "hls"},
	}, append(append(append(transcodeVectors(), nvencVectors()...), hwVectors()...), encodeVectors()...)...)
}

func TestArgsHLSGolden(t *testing.T) {
	for _, v := range hlsVectors() {
		t.Run(v.name, func(t *testing.T) { checkGolden(t, v.name, v.args) })
	}
}

var (
	reMicros = regexp.MustCompile(`^-?[0-9]+\.[0-9]{6}$`)
	reInt    = regexp.MustCompile(`^[0-9]+$`)
	reCuts   = regexp.MustCompile(`^[0-9]+\.[0-9]{6}(,[0-9]+\.[0-9]{6})*$`)
	reMap    = regexp.MustCompile(`^0:[0-9]+$`)
	// reFillGraph is audioFillGraph's output: numbers in fixed text.
	reFillGraph = regexp.MustCompile(`^\[0:[0-9]+\]atrim=start=-?[0-9]+\.[0-9]{6},aresample=(44100|48000|88200|96000):async=1:first_pts=-?[0-9]+,` +
		`aformat=sample_fmts=fltp:channel_layouts=([1-8]c|5\.1)` +
		`(\[a\];anullsrc=r=(44100|48000|88200|96000):cl=([1-8]c|5\.1):d=[0-9]+\.[0-9]{6},asetpts=PTS\+-?[0-9]+\[s\];\[s\]\[a\]amix=inputs=2:duration=longest:normalize=0)?\[o\]$`)
	reSubsOutput = regexp.MustCompile(`^file:sub-[0-9]{1,2}\.vtt$`)
	// reTranscodeGraph is transcodeGraph's output: numbers in fixed text.
	reTranscodeGraph = regexp.MustCompile(`^\[0:[0-9]+\](setpts=PTS\+-?[0-9]+\.[0-9]{6}/TB,)?(bwdif=mode=send_frame:parity=auto:deint=all,)?` +
		`(transpose=clock,|hflip,vflip,|transpose=cclock,)?(trim=(start=[0-9]+\.[0-9]{6}(:end=[0-9]+\.[0-9]{6})?|end=[0-9]+\.[0-9]{6}),)?` +
		`scale=[0-9]+:[0-9]+:flags=bicubic:out_range=tv,setsar=1,format=yuv420p\[v\]$`)
	// reCUDAGraph is cudaGraph's output.
	reCUDAGraph = regexp.MustCompile(`^\[0:[0-9]+\](setpts=PTS\+-?[0-9]+\.[0-9]{6}/TB,)?` +
		`(trim=(start=[0-9]+\.[0-9]{6}(:end=[0-9]+\.[0-9]{6})?|end=[0-9]+\.[0-9]{6}),)?` +
		`scale_cuda=[0-9]+:[0-9]+:interp_algo=bicubic:format=nv12:passthrough=0,setsar=1\[v\]$`)
	nvencFixed = []string{"-hwaccel", "cuda", "-hwaccel_output_format", decoderNativeAV1, "h264_nvenc", "-tune", "hq", "-rc", "vbr",
		"-g", nvencGOP, "-bf", "-b_ref_mode", "disabled", "-no-scenecut", "-rc-lookahead", "-aud", "-a53cc"}
	reLevel        = regexp.MustCompile(`^[3-6]\.[0-2]$`)
	transcodeFixed = []string{"-noautorotate", "-display_rotation", "0", "-an", "-sn", "-dn", "[v]", "libx264", "-preset", "-profile:v", "high", "-level:v",
		"-forced-idr", "-force_key_frames", "-frames:v", "-colorspace", "bt709", "smpte170m", "-color_range", "tv", "-x264-params", x264Params, "-fps_mode", "passthrough", "-enc_time_base", transcodeTimeBase,
		decoderDav1d, decoderAOM, "libvpx", "libvpx-vp9"}
	hlsFixed   = []string{"error", "file", "compact", "packet=pts_time,dts_time,duration_time,size,flags", "copy", "webvtt", "segment", "mp4", "csv", "disabled", "+bitexact", "+genpts", "mpeg4_unpack_bframes", "framecrc", "aac", "eac3", "flac", "s16", "s32", "hvc1", "dvh1", "srt", "ass", subtitleCharsetFallback, "[o]", "sup", "json", vobsubPacketsEntries}
	hlsOutputs = []string{hlsSegmentPattern, hlsSegmentList, subtitleOutput, pgsOutput, "pipe:1"}
)

// TestArgsHLSInvariants holds the phase-2 vectors to the same rules as the
// phase-1 ones: file protocol only, one input that is the inherited
// descriptor, allowlisted demuxers, every element from a fixed table or a
// formatted number, and outputs only at fixed names in the job directory.
func TestArgsHLSInvariants(t *testing.T) {
	subFormats := map[string]bool{"srt": true, "ass": true, "webvtt": true}
	for _, v := range hlsVectors() {
		t.Run(v.name, func(t *testing.T) {
			a := normaliseInput(v.args)
			has := func(pair ...string) bool {
				for i := 0; i+len(pair) <= len(a); i++ {
					if slices.Equal(a[i:i+len(pair)], pair) {
						return true
					}
				}
				return false
			}
			for _, pair := range [][]string{{"-protocol_whitelist", "file"}, {"-v", "error"}, {"-i", goldenInput}} {
				if !has(pair...) {
					t.Errorf("missing %v in %q", pair, a)
				}
			}
			if v.kind != "probe" && a[0] != "-nostdin" {
				t.Errorf("ffmpeg args must start with -nostdin: %q", a)
			}
			var fw string
			inputs := 0
			for i, x := range a {
				switch x {
				case "-format_whitelist":
					fw = a[i+1]
				case "-i":
					inputs++
				case "-y":
					if i+1 >= len(a) || !slices.Contains(hlsOutputs, a[i+1]) && !reSubsOutput.MatchString(a[i+1]) {
						t.Errorf("-y not followed by a fixed output: %q", a)
					}
				}
			}
			if inputs != 1 {
				t.Errorf("%d inputs", inputs)
			}
			formats := strings.Split(fw, ",")
			for _, f := range formats {
				switch {
				case slices.Contains(mediaFormats, f):
				case subFormats[f] && v.kind == "subtitle" && len(formats) == 1:
				default:
					t.Errorf("demuxer %q not allowed here (whitelist %q)", f, fw)
				}
			}
			if v.kind == "subtitle" && len(formats) == 1 && !has("-f", formats[0], "-i", goldenInput) {
				t.Errorf("a subtitle file's demuxer must also be forced: %q", a)
			}
			for i, x := range a {
				switch {
				case reFlag.MatchString(x):
				case reMicros.MatchString(x), reInt.MatchString(x), reNum.MatchString(x), reCuts.MatchString(x):
				case reMap.MatchString(x), reFillGraph.MatchString(x), reSubsOutput.MatchString(x):
				case x == goldenInput, x == fw:
				case x == hlsSegmentFormatOptions, x == hlsSegmentFormatOptions+":strict=unofficial":
				case slices.Contains(hlsFixed, x), slices.Contains(hlsOutputs, x):
				case slices.Contains(transcodeFixed, x), x264Presets[x], reLevel.MatchString(x), reTranscodeGraph.MatchString(x):
				case slices.Contains(nvencFixed, x), nvencPresets[x], reCUDAGraph.MatchString(x):
				case hwElementOK(x), encodeElementOK(x):
				default:
					t.Errorf("unvetted element %q at %d", x, i)
				}
				if strings.ContainsAny(x, "\x00\n\r") {
					t.Errorf("control character in %q", x)
				}
				if m := regexp.MustCompile(`^[a-z0-9]+:`).FindString(x); m != "" && m != "file:" && x != "pipe:1" && !reMap.MatchString(x) && !strings.HasPrefix(x, "movflags=") && !reFillGraph.MatchString(x) && !reTranscodeGraph.MatchString(x) && !reCUDAGraph.MatchString(x) && !hwElementOK(x) && !encodeElementOK(x) && x != transcodeTimeBase {
					t.Errorf("non-file URL-looking element %q", x)
				}
			}
		})
	}
}

// TestFormatMicros checks the only numeric text derived from request
// values in phase-2 vectors (segment times, seeks, offsets).
func TestFormatMicros(t *testing.T) {
	for us, want := range map[int64]string{0: "0.000000", 1: "0.000001", 999_999: "0.999999", 1_000_000: "1.000000",
		-21_333: "-0.021333", -2_779_000: "-2.779000", 604_800_000_000: "604800.000000"} {
		if got := formatMicros(us); got != want {
			t.Errorf("formatMicros(%d) = %q, want %q", us, got, want)
		}
	}
}
