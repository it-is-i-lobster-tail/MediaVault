package mediaworker

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// transcodeVectors are the transcoding run's argument lists under golden
// test (and the invariants of TestArgsHLSInvariants): a run from the start,
// a run that seeks, deinterlacing, a downscale with a rotation, a 10-bit
// source (the same shape as any other: format=yuv420p in every graph does
// the conversion) and a forced AV1 decoder.
func transcodeVectors() []argVector {
	base := transcodeOptions{Input: inputURL, Formats: mediaFormats, Threads: 2, Stream: 0, OffsetUS: -1_500_000,
		Width: 1280, Height: 720, BitRate: 4_000_000, MaxRate: 5_000_000, BufSize: 8_000_000,
		Preset: "veryfast", Level: "3.1", StartNumber: 1}

	start := base
	start.TrimEndUS = 36_000_000
	start.KeyframesUS = []int64{6_000_000, 12_000_000, 18_000_000, 24_000_000, 30_000_000}

	seek := base
	seek.Seek, seek.SeekUS = true, 1_500_000+58_000_000
	seek.TrimStartUS, seek.TrimEndUS = 60_000_000, 96_000_000
	seek.KeyframesUS = []int64{66_000_000, 72_000_000, 78_000_000, 84_000_000, 90_000_000}
	seek.StartNumber = 11

	toEnd := base
	toEnd.OffsetUS = 0
	toEnd.Seek, toEnd.SeekUS = true, 10_000_000
	toEnd.TrimStartUS = 12_000_000
	toEnd.KeyframesUS = []int64{18_000_000}
	toEnd.StartNumber = 3

	deint := base
	deint.Deinterlace = true
	deint.Width, deint.Height, deint.BitRate, deint.MaxRate, deint.BufSize, deint.Level = 720, 406, 1_800_000, 2_250_000, 3_600_000, "3.0"
	deint.KeyframesUS = []int64{6_000_000}

	down := base
	down.Rotation = 90
	down.Width, down.Height, down.BitRate, down.MaxRate, down.BufSize, down.Level = 202, 360, 800_000, 1_000_000, 1_600_000, "3.0"
	down.Preset = "faster"
	down.KeyframesUS = []int64{4_000_000, 8_000_000}

	tenBit := base
	tenBit.OffsetUS = 0
	tenBit.Width, tenBit.Height, tenBit.BitRate, tenBit.MaxRate, tenBit.BufSize, tenBit.Level = 1920, 1080, 8_000_000, 10_000_000, 16_000_000, "4.0"
	tenBit.KeyframesUS = []int64{6_000_000, 12_000_000}

	av1 := tenBit
	av1.Decoder = decoderDav1d

	initOnly := base
	initOnly.Frames = 1

	r180 := base
	r180.Rotation = 180
	r180.KeyframesUS = []int64{6_000_000}

	r270 := down
	r270.Rotation = 270

	// An interlaced, rotated source without a matrix tag of its own:
	// deinterlaced before it is turned, its matrix assumed from its size.
	deintRot := deint
	deintRot.Rotation = 90
	deintRot.Width, deintRot.Height = 406, 720
	deintRot.Matrix = outputMatrix("", 720, 480)

	return []argVector{
		{"hls_transcode_start", transcodeArgs(start), "hls"},
		{"hls_transcode_seek", transcodeArgs(seek), "hls"},
		{"hls_transcode_seek_to_end", transcodeArgs(toEnd), "hls"},
		{"hls_transcode_deinterlace", transcodeArgs(deint), "hls"},
		{"hls_transcode_downscale_rotated", transcodeArgs(down), "hls"},
		{"hls_transcode_10bit_source", transcodeArgs(tenBit), "hls"},
		{"hls_transcode_av1_dav1d", transcodeArgs(av1), "hls"},
		{"hls_transcode_init_only", transcodeArgs(initOnly), "hls"},
		{"hls_transcode_rotated_180", transcodeArgs(r180), "hls"},
		{"hls_transcode_rotated_270", transcodeArgs(r270), "hls"},
		{"hls_transcode_deinterlace_rotated", transcodeArgs(deintRot), "hls"},
	}
}

// TestPickH264Level: the level is the lowest that holds the picture, the
// frame rate and the rate control of each ladder rung.
func TestPickH264Level(t *testing.T) {
	for _, c := range []struct {
		w, h         int
		fps          float64
		maxRate, buf int
		want         string
	}{
		{1920, 1080, 23.976, 10_000_000, 16_000_000, "4.0"},
		{1920, 1080, 30, 10_000_000, 16_000_000, "4.0"},
		{1920, 1080, 50, 10_000_000, 16_000_000, "4.2"},
		{1920, 1080, 60, 10_000_000, 16_000_000, "4.2"},
		{1280, 720, 30, 5_000_000, 8_000_000, "3.1"},
		{1280, 720, 60, 5_000_000, 8_000_000, "3.2"},
		{854, 480, 30, 2_250_000, 3_600_000, "3.1"},
		{640, 360, 30, 1_000_000, 1_600_000, "3.0"},
		{640, 360, 25, 1_000_000, 1_600_000, "3.0"},
		{1920, 1080, 0, 10_000_000, 16_000_000, "4.2"}, // unknown rate: 60
		{1280, 720, 0, 5_000_000, 8_000_000, "3.2"},
		{1920, 1080, 24, 30_000_000, 40_000_000, "4.1"},
		{3840, 2160, 24, 20_000_000, 40_000_000, "5.1"},
		{4096, 2304, 60, 20_000_000, 40_000_000, "6.0"},
		{4096, 2304, 50, 20_000_000, 40_000_000, "5.2"},
		{160, 90, 24, 500_000, 800_000, "3.0"},
		{1280, 720, 30, 20_000_000, 30_000_000, "4.0"}, // the rate decides,
	} {
		if got := pickH264Level(c.w, c.h, c.fps, c.maxRate, c.buf); got != c.want {
			t.Errorf("%dx%d@%v %d/%d: level %s, want %s", c.w, c.h, c.fps, c.maxRate, c.buf, got, c.want)
		}
	}
	for _, l := range worker.H264Levels {
		if n := worker.H264LevelName(l.IDC); !reLevel.MatchString(n) {
			t.Errorf("level name %q", n)
		}
	}
}

// TestX264PresetsMatchConfig: the worker allows exactly the presets its
// configuration accepts.
func TestX264PresetsMatchConfig(t *testing.T) {
	var keys []string
	for k := range x264Presets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	cfg := slices.Clone(config.X264Presets)
	sort.Strings(cfg)
	if !slices.Equal(keys, cfg) {
		t.Errorf("worker presets %v, config presets %v", keys, cfg)
	}
	if !x264Presets[defaultX264Preset] {
		t.Error("default preset not allowed")
	}
}

// TestDecoderTable: library decoders are forced, native ones left to
// ffmpeg, and AV1 without a library decoder is not decodable at all.
func TestDecoderTable(t *testing.T) {
	all := map[string]bool{"h264": true, "hevc": true, "av1": true, decoderDav1d: true, decoderAOM: true, "vp9": true, "mpeg2video": true}
	tb := buildDecoderTable(all)
	for codec, want := range map[string]string{"h264": "", "hevc": "", "av1": decoderDav1d, "vp9": "", "mpeg2video": ""} {
		if got, ok := tb[codec]; !ok || got != want {
			t.Errorf("%s: %q %v, want %q", codec, got, ok, want)
		}
	}
	if _, ok := tb["vc1"]; ok {
		t.Error("vc1 without a decoder is in the table")
	}
	tb = buildDecoderTable(map[string]bool{"av1": true, "libvpx-vp9": true})
	if _, ok := tb["av1"]; ok {
		t.Error("the native (hardware-only) AV1 decoder counted as a software decoder")
	}
	if tb["vp9"] != "libvpx-vp9" {
		t.Errorf("vp9 without the native decoder: %q", tb["vp9"])
	}
	tb = buildDecoderTable(map[string]bool{decoderAOM: true})
	if tb["av1"] != decoderAOM {
		t.Errorf("av1 with libaom only: %q", tb["av1"])
	}
}

// TestOutputMatrix: a source naming its matrix is flagged with it; one
// that does not with what players assume for its size.
func TestOutputMatrix(t *testing.T) {
	for _, c := range []struct {
		space string
		w, h  int
		want  string
	}{
		{"bt709", 720, 480, "bt709"}, {"smpte170m", 1920, 1080, "smpte170m"}, {"bt470bg", 720, 576, "bt470bg"},
		{"", 1920, 1080, "bt709"}, {"unknown", 1280, 536, "bt709"}, {"reserved", 1920, 1080, "bt709"},
		{"", 720, 576, "smpte170m"}, {"unknown", 640, 360, "smpte170m"}, {"", 960, 720, "bt709"},
	} {
		if got := outputMatrix(c.space, c.w, c.h); got != c.want {
			t.Errorf("outputMatrix(%q, %d, %d) = %q, want %q", c.space, c.w, c.h, got, c.want)
		}
	}
	// Only names from the table reach the vector.
	a := transcodeArgs(transcodeOptions{Width: 64, Height: 36, Matrix: "bt709,evil", Preset: "veryfast", Level: "3.0"})
	if strings.Contains(strings.Join(a, " "), "evil") || !slices.Contains(a, "bt709") {
		t.Errorf("vector %q", a)
	}
}
