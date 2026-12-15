package mediaworker

import (
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// nvencBase is an NVENC run from the start of a 1080p source to 720p, on
// the hybrid path; the vectors below change what each case is about.
func nvencBase() transcodeOptions {
	return transcodeOptions{Input: inputURL, Formats: mediaFormats, Threads: 2, Stream: 0, OffsetUS: -1_500_000,
		Width: 1280, Height: 720, BitRate: 4_000_000, MaxRate: 5_000_000, BufSize: 8_000_000,
		Preset: "p4", Level: "3.1", StartNumber: 1, HW: worker.HLSEncoderNVENC,
		TrimEndUS: 36_000_000, KeyframesUS: []int64{6_000_000, 12_000_000, 18_000_000, 24_000_000, 30_000_000}}
}

// gpuPath turns o into a GPU-path run as hlsJob.transcodeOptions does.
func gpuPath(o transcodeOptions, decoder string) transcodeOptions {
	o.HWDecode, o.Decoder, o.Threads = true, decoder, 1
	return o
}

// nvencVectors are the NVENC runs under golden test (and the invariants of
// TestArgsHLSInvariants): the GPU path from the start, after a seek, for a
// 10-bit HEVC source (the same shape: scale_cuda's format=nv12 converts)
// and for AV1 (ffmpeg's own decoder forced); the hybrid path rotated,
// interlaced, and for a codec outside the NVDEC table (VC-1: the software
// graph unchanged); init-only runs on both paths; and the preset bounds.
func nvencVectors() []argVector {
	hybrid := nvencBase()
	gpuStart := gpuPath(nvencBase(), "")

	gpuSeek := gpuPath(nvencBase(), "")
	gpuSeek.Seek, gpuSeek.SeekUS = true, 1_500_000+58_000_000
	gpuSeek.TrimStartUS, gpuSeek.TrimEndUS = 60_000_000, 96_000_000
	gpuSeek.KeyframesUS = []int64{66_000_000, 72_000_000, 78_000_000, 84_000_000, 90_000_000}
	gpuSeek.StartNumber = 11

	gpuHEVC10 := gpuPath(nvencBase(), "")
	gpuHEVC10.OffsetUS = 0
	gpuHEVC10.Width, gpuHEVC10.Height, gpuHEVC10.BitRate, gpuHEVC10.MaxRate, gpuHEVC10.BufSize, gpuHEVC10.Level = 1920, 1080, 8_000_000, 10_000_000, 16_000_000, "4.0"
	gpuHEVC10.TrimEndUS = 0
	gpuHEVC10.KeyframesUS = []int64{6_000_000, 12_000_000}

	gpuAV1 := gpuPath(gpuHEVC10, decoderNativeAV1)

	rotated := nvencBase()
	rotated.Rotation = 90
	rotated.Width, rotated.Height, rotated.BitRate, rotated.MaxRate, rotated.BufSize, rotated.Level = 202, 360, 800_000, 1_000_000, 1_600_000, "3.0"
	rotated.KeyframesUS = []int64{4_000_000, 8_000_000}

	interlaced := nvencBase()
	interlaced.Deinterlace = true
	interlaced.Width, interlaced.Height, interlaced.BitRate, interlaced.MaxRate, interlaced.BufSize, interlaced.Level = 720, 406, 1_800_000, 2_250_000, 3_600_000, "3.0"
	interlaced.Matrix = "smpte170m"
	interlaced.KeyframesUS = []int64{6_000_000}

	// VC-1 is decodable in software only: the hybrid path, seeking.
	vc1 := nvencBase()
	vc1.Seek, vc1.SeekUS = true, 10_000_000
	vc1.OffsetUS = 0
	vc1.TrimStartUS, vc1.TrimEndUS = 12_000_000, 48_000_000
	vc1.KeyframesUS = []int64{18_000_000}
	vc1.StartNumber = 3

	initHybrid := nvencBase()
	initHybrid.TrimEndUS, initHybrid.KeyframesUS, initHybrid.Frames = 0, nil, 1
	initGPU := gpuPath(initHybrid, "")

	p1, p7 := nvencBase(), nvencBase()
	p1.Preset, p7.Preset = "p1", "p7"

	return []argVector{
		{"hls_nvenc_gpu_start", transcodeArgs(gpuStart), "hls"},
		{"hls_nvenc_gpu_seek", transcodeArgs(gpuSeek), "hls"},
		{"hls_nvenc_gpu_hevc10", transcodeArgs(gpuHEVC10), "hls"},
		{"hls_nvenc_gpu_av1", transcodeArgs(gpuAV1), "hls"},
		{"hls_nvenc_hybrid_start", transcodeArgs(hybrid), "hls"},
		{"hls_nvenc_hybrid_rotated", transcodeArgs(rotated), "hls"},
		{"hls_nvenc_hybrid_interlaced", transcodeArgs(interlaced), "hls"},
		{"hls_nvenc_hybrid_vc1_seek", transcodeArgs(vc1), "hls"},
		{"hls_nvenc_hybrid_init_only", transcodeArgs(initHybrid), "hls"},
		{"hls_nvenc_gpu_init_only", transcodeArgs(initGPU), "hls"},
		{"hls_nvenc_preset_p1", transcodeArgs(p1), "hls"},
		{"hls_nvenc_preset_p7", transcodeArgs(p7), "hls"},
	}
}

// TestArgsNVENCCheckGolden: the start-up check's encode and listing are
// fixed vectors.
func TestArgsNVENCCheckGolden(t *testing.T) {
	checkGolden(t, "tools_nvenc_check", nvencCheckArgs(defaultNVENCPreset))
	checkGolden(t, "tools_list_hwaccels", componentListArgs("hwaccels"))
	// The check encodes with the options of a job, the preset included.
	a := nvencCheckArgs("p7")
	enc := nvencEncoderArgs(transcodeOptions{Width: nvencCheckWidth, Height: nvencCheckHeight, BitRate: nvencCheckRate,
		MaxRate: nvencCheckRate + nvencCheckRate/4, BufSize: 2 * nvencCheckRate, Preset: "p7", Matrix: "smpte170m",
		Level:       pickH264Level(nvencCheckWidth, nvencCheckHeight, 25, nvencCheckRate+nvencCheckRate/4, 2*nvencCheckRate),
		KeyframesUS: []int64{nvencCheckForceUS}})
	if !containsRun(a, enc) {
		t.Errorf("the check does not use the job encoder options\ncheck %q\nencoder %q", a, enc)
	}
}

// containsRun reports whether sub occurs in a as consecutive elements.
func containsRun(a, sub []string) bool {
	for i := 0; i+len(sub) <= len(a); i++ {
		if slices.Equal(a[i:i+len(sub)], sub) {
			return true
		}
	}
	return false
}

// tailFrom is a from the first occurrence of x on.
func tailFrom(a []string, x string) []string {
	i := slices.Index(a, x)
	if i < 0 {
		return nil
	}
	return a[i:]
}

// TestNVENCPathsShareTheEncoder: for the same run, the GPU and the hybrid
// path give the encoder, the muxer and the outputs byte-for-byte the same
// arguments (so their init segments agree), differ before it only in the
// decoder and the graph, and an NVENC vector never names libx264 or x264
// options. Software vectors are untouched by the NVENC fields' absence.
func TestNVENCPathsShareTheEncoder(t *testing.T) {
	for _, mod := range []func(*transcodeOptions){
		func(*transcodeOptions) {},
		func(o *transcodeOptions) {
			o.Seek, o.SeekUS, o.TrimStartUS, o.StartNumber = true, 4_000_000, 6_000_000, 2
		},
		func(o *transcodeOptions) { o.Frames, o.KeyframesUS, o.TrimEndUS = 1, nil, 0 },
	} {
		h := nvencBase()
		mod(&h)
		g := gpuPath(h, "")
		ha, ga := transcodeArgs(h), transcodeArgs(g)
		if !slices.Equal(tailFrom(ha, "-map_metadata"), tailFrom(ga, "-map_metadata")) {
			t.Errorf("encoder arguments differ between the paths\nhybrid %q\ngpu    %q", tailFrom(ha, "-map_metadata"), tailFrom(ga, "-map_metadata"))
		}
		if !containsRun(ha, nvencEncoderArgs(h)) || !containsRun(ga, nvencEncoderArgs(g)) {
			t.Error("a path does not use nvencEncoderArgs")
		}
		for _, a := range [][]string{ha, ga} {
			j := strings.Join(a, " ")
			for _, bad := range []string{"libx264", "-x264-params"} {
				if strings.Contains(j, bad) {
					t.Errorf("NVENC vector holds %q: %q", bad, a)
				}
			}
		}
		if !slices.Contains(ga, "-hwaccel") || slices.Contains(ha, "-hwaccel") {
			t.Error("-hwaccel cuda must be on the GPU path only")
		}
		if strings.Contains(strings.Join(ha, " "), "scale_cuda") || !strings.Contains(strings.Join(ga, " "), "scale_cuda") {
			t.Error("scale_cuda must be on the GPU path only")
		}
		// The hybrid graph is the software one.
		sw := h
		sw.HW = ""
		if i, k := slices.Index(ha, "-filter_complex"), slices.Index(transcodeArgs(sw), "-filter_complex"); i < 0 || k < 0 || ha[i+1] != transcodeArgs(sw)[k+1] {
			t.Error("the hybrid path's graph is not the software graph")
		}
	}
	// The phase 3 rules hold on NVENC runs: one frame for the init alone,
	// limited range flagged with the matrix.
	o := nvencBase()
	o.Frames = 1
	o.Matrix = "bt470bg"
	for _, a := range [][]string{transcodeArgs(o), transcodeArgs(gpuPath(o, ""))} {
		for _, pair := range [][]string{{"-frames:v", "1"}, {"-colorspace", "bt470bg"}, {"-color_range", "tv"}, {"-forced-idr", "1"}} {
			if !containsRun(a, pair) {
				t.Errorf("missing %v in %q", pair, a)
			}
		}
	}
	// Only matrices from the table reach the vector.
	o.Matrix = "bt709,evil"
	if a := transcodeArgs(o); strings.Contains(strings.Join(a, " "), "evil") || !containsRun(a, []string{"-colorspace", "bt709"}) {
		t.Errorf("vector %q", a)
	}
}

// TestNVDECSuits: the GPU path takes exactly the table's codecs and pixel
// formats, never a rotated, deinterlaced or full-range job, and AV1 only
// with ffmpeg's native AV1 decoder, which it then forces.
func TestNVDECSuits(t *testing.T) {
	for _, c := range []struct {
		codec, pixFmt, rng string
		rot                int
		deint, av1         bool
		dec                string
		ok                 bool
	}{
		{"h264", "yuv420p", "tv", 0, false, true, "", true},
		{"h264", "yuv420p", "", 0, false, true, "", true},
		{"h264", "yuv420p", "unknown", 0, false, true, "", true},
		{"h264", "yuv420p10le", "tv", 0, false, true, "", false},
		{"h264", "yuv422p", "tv", 0, false, true, "", false},
		{"h264", "yuvj420p", "pc", 0, false, true, "", false},
		{"h264", "yuv420p", "pc", 0, false, true, "", false},
		{"h264", "yuv420p", "tv", 90, false, true, "", false},
		{"h264", "yuv420p", "tv", 180, false, true, "", false},
		{"h264", "yuv420p", "tv", 0, true, true, "", false},
		{"hevc", "yuv420p", "tv", 0, false, true, "", true},
		{"hevc", "yuv420p10le", "tv", 0, false, true, "", true},
		{"hevc", "yuv444p", "tv", 0, false, true, "", false},
		{"hevc", "yuv420p12le", "tv", 0, false, true, "", false},
		{"av1", "yuv420p", "tv", 0, false, true, decoderNativeAV1, true},
		{"av1", "yuv420p10le", "tv", 0, false, true, decoderNativeAV1, true},
		{"av1", "yuv420p", "tv", 0, false, false, decoderNativeAV1, false},
		{"vp9", "yuv420p10le", "tv", 0, false, true, "", true},
		{"vp9", "yuv444p", "tv", 0, false, true, "", false},
		{"mpeg2video", "yuv420p", "tv", 0, false, true, "", true},
		{"mpeg2video", "yuv422p", "tv", 0, false, true, "", false},
		{"mpeg2video", "yuv420p", "tv", 0, true, true, "", false},
		{"vp8", "yuv420p", "", 0, false, true, "", true},
		{"vc1", "yuv420p", "tv", 0, false, true, "", false},
		{"mpeg4", "yuv420p", "tv", 0, false, true, "", false},
		{"prores", "yuv422p10le", "tv", 0, false, true, "", false},
	} {
		dec, ok := nvdecSuits(c.codec, c.pixFmt, c.rng, c.rot, c.deint, c.av1)
		if ok != c.ok || ok && dec != c.dec {
			t.Errorf("%s %s %q rot %d deint %v av1 %v: %q %v, want %q %v", c.codec, c.pixFmt, c.rng, c.rot, c.deint, c.av1, dec, ok, c.dec, c.ok)
		}
	}
	// Every table codec is one the software side decodes too (the hybrid
	// retry needs it).
	for codec := range nvdecFormats {
		if _, ok := transcodeDecoders[codec]; !ok {
			t.Errorf("%s is in the NVDEC table but not decodable in software", codec)
		}
	}
}

// TestNVENCSettingsMatchConfig: the worker allows exactly the presets and
// modes its configuration accepts, and the same GPU pool bound.
func TestNVENCSettingsMatchConfig(t *testing.T) {
	var keys []string
	for k := range nvencPresets {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	if !slices.Equal(keys, config.NVENCPresets) {
		t.Errorf("worker presets %v, config presets %v", keys, config.NVENCPresets)
	}
	if !nvencPresets[defaultNVENCPreset] {
		t.Error("default preset not allowed")
	}
	modes := slices.Clone(config.HWAccelModes)
	sort.Strings(modes)
	if want := []string{HWAccelAuto, HWAccelNone, HWAccelNVIDIA, HWAccelVAAPI, HWAccelVideoToolbox}; !slices.Equal(modes, want) {
		t.Errorf("config modes %v, worker modes %v", modes, want)
	}
	if config.MaxGPUTranscodesLimit != maxGPUTranscodesLimit {
		t.Errorf("config allows %d GPU transcodes, the worker %d", config.MaxGPUTranscodesLimit, maxGPUTranscodesLimit)
	}
}
