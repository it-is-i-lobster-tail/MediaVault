package mediaworker

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// hwBase is a run of encoder hw from the start of a 1080p source to 720p,
// on the hybrid path, as nvencBase is for NVENC.
func hwBase(hw string) transcodeOptions {
	o := nvencBase()
	o.HW, o.Preset = hw, ""
	if hw == worker.HLSEncoderVAAPI {
		o.VAAPIDevice, o.LowPower = "/dev/dri/renderD128", true
	}
	return o
}

// hwGPUPath turns o into a GPU-path run as hlsJob.transcodeOptions does.
func hwGPUPath(o transcodeOptions, decoder string) transcodeOptions {
	o.HWDecode, o.Decoder = true, decoder
	if hwDecodeOnGPUFilters[o.HW] {
		o.Threads = 1
	}
	return o
}

// hwVectors are the VA-API and VideoToolbox runs under golden test (and
// the invariants of TestArgsHLSInvariants), the shapes of nvencVectors:
// the GPU path from the start, after a seek, for 10-bit HEVC and for AV1;
// the hybrid path rotated, interlaced and for VC-1; init-only runs; and
// VA-API in its other (not low-power) mode on another render node.
func hwVectors() []argVector {
	var out []argVector
	for _, hw := range []string{worker.HLSEncoderVAAPI, worker.HLSEncoderVideoToolbox} {
		hybrid := hwBase(hw)
		gpuStart := hwGPUPath(hwBase(hw), "")

		gpuSeek := hwGPUPath(hwBase(hw), "")
		gpuSeek.Seek, gpuSeek.SeekUS = true, 1_500_000+58_000_000
		gpuSeek.TrimStartUS, gpuSeek.TrimEndUS = 60_000_000, 96_000_000
		gpuSeek.KeyframesUS = []int64{66_000_000, 72_000_000, 78_000_000, 84_000_000, 90_000_000}
		gpuSeek.StartNumber = 11

		gpuHEVC10 := hwGPUPath(hwBase(hw), "")
		gpuHEVC10.OffsetUS = 0
		gpuHEVC10.Width, gpuHEVC10.Height, gpuHEVC10.BitRate, gpuHEVC10.MaxRate, gpuHEVC10.BufSize, gpuHEVC10.Level = 1920, 1080, 8_000_000, 10_000_000, 16_000_000, "4.0"
		gpuHEVC10.TrimEndUS = 0
		gpuHEVC10.KeyframesUS = []int64{6_000_000, 12_000_000}

		gpuAV1 := hwGPUPath(gpuHEVC10, decoderNativeAV1)

		rotated := hwBase(hw)
		rotated.Rotation = 90
		rotated.Width, rotated.Height, rotated.BitRate, rotated.MaxRate, rotated.BufSize, rotated.Level = 202, 360, 800_000, 1_000_000, 1_600_000, "3.0"
		rotated.KeyframesUS = []int64{4_000_000, 8_000_000}

		interlaced := hwBase(hw)
		interlaced.Deinterlace = true
		interlaced.Width, interlaced.Height, interlaced.BitRate, interlaced.MaxRate, interlaced.BufSize, interlaced.Level = 720, 406, 1_800_000, 2_250_000, 3_600_000, "3.0"
		interlaced.Matrix = "smpte170m"
		interlaced.KeyframesUS = []int64{6_000_000}

		vc1 := hwBase(hw)
		vc1.Seek, vc1.SeekUS = true, 10_000_000
		vc1.OffsetUS = 0
		vc1.TrimStartUS, vc1.TrimEndUS = 12_000_000, 48_000_000
		vc1.KeyframesUS = []int64{18_000_000}
		vc1.StartNumber = 3

		initHybrid := hwBase(hw)
		initHybrid.TrimEndUS, initHybrid.KeyframesUS, initHybrid.Frames = 0, nil, 1
		initGPU := hwGPUPath(initHybrid, "")

		out = append(out,
			argVector{"hls_" + hw + "_gpu_start", transcodeArgs(gpuStart), "hls"},
			argVector{"hls_" + hw + "_gpu_seek", transcodeArgs(gpuSeek), "hls"},
			argVector{"hls_" + hw + "_gpu_hevc10", transcodeArgs(gpuHEVC10), "hls"},
			argVector{"hls_" + hw + "_gpu_av1", transcodeArgs(gpuAV1), "hls"},
			argVector{"hls_" + hw + "_hybrid_start", transcodeArgs(hybrid), "hls"},
			argVector{"hls_" + hw + "_hybrid_rotated", transcodeArgs(rotated), "hls"},
			argVector{"hls_" + hw + "_hybrid_interlaced", transcodeArgs(interlaced), "hls"},
			argVector{"hls_" + hw + "_hybrid_vc1_seek", transcodeArgs(vc1), "hls"},
			argVector{"hls_" + hw + "_hybrid_init_only", transcodeArgs(initHybrid), "hls"},
			argVector{"hls_" + hw + "_gpu_init_only", transcodeArgs(initGPU), "hls"},
		)
	}
	full := hwBase(worker.HLSEncoderVAAPI)
	full.LowPower, full.VAAPIDevice = false, "/dev/dri/renderD129"
	out = append(out,
		argVector{"hls_vaapi_full_power_start", transcodeArgs(full), "hls"},
		argVector{"hls_vaapi_full_power_gpu_start", transcodeArgs(hwGPUPath(full, "")), "hls"},
	)
	return out
}

var (
	// reVAAPIGraph is vaapiGraph's output.
	reVAAPIGraph = regexp.MustCompile(`^\[0:[0-9]+\](setpts=PTS\+-?[0-9]+\.[0-9]{6}/TB,)?` +
		`(trim=(start=[0-9]+\.[0-9]{6}(:end=[0-9]+\.[0-9]{6})?|end=[0-9]+\.[0-9]{6}),)?` +
		`scale_vaapi=w=[0-9]+:h=[0-9]+:format=nv12:mode=hq,setsar=1\[v\]$`)
	// reVAAPIUploadGraph is transcodeGraph's output uploaded (vaapiUpload).
	reVAAPIUploadGraph = regexp.MustCompile(strings.TrimSuffix(strings.TrimSuffix(reTranscodeGraph.String(), "$"), `\[v\]`) + `,format=nv12,hwupload\[v\]$`)
	// reVAAPIDevice is hwDeviceArgs' device: a render node, by name.
	reVAAPIDevice = regexp.MustCompile(`^vaapi=va:/dev/dri/renderD[0-9]{1,4}$`)
	reLevelIDC    = regexp.MustCompile(`^[3-6][0-2]$`)
	hwFixed       = []string{"-init_hw_device", "-filter_hw_device", vaapiDeviceName, "-hwaccel_device", "vaapi", "videotoolbox",
		"h264_vaapi", "-low_power", "-rc_mode", "VBR", "-idr_interval", "-b_depth", "-sei",
		"h264_videotoolbox", "-allow_sw"}
)

// hwElementOK reports whether x is an element only hardware vectors hold.
func hwElementOK(x string) bool {
	return slices.Contains(hwFixed, x) || reVAAPIGraph.MatchString(x) || reVAAPIUploadGraph.MatchString(x) ||
		reVAAPIDevice.MatchString(x) || reLevelIDC.MatchString(x)
}

// TestHWPathsShareTheEncoder: for every hardware encoder and the same run,
// the GPU and the hybrid path give the encoder, the muxer and the outputs
// byte-for-byte the same arguments (so their init segments agree), the
// vector never names libx264 or another vendor's encoder, and the run's
// phase 3 rules hold (one frame for the init alone, limited range flagged
// with the matrix, forced keyframes).
func TestHWPathsShareTheEncoder(t *testing.T) {
	encoderOf := map[string]string{worker.HLSEncoderNVENC: "h264_nvenc", worker.HLSEncoderVAAPI: "h264_vaapi", worker.HLSEncoderVideoToolbox: "h264_videotoolbox"}
	for _, hw := range worker.HardwareEncoders {
		for _, mod := range []func(*transcodeOptions){
			func(*transcodeOptions) {},
			func(o *transcodeOptions) {
				o.Seek, o.SeekUS, o.TrimStartUS, o.StartNumber = true, 4_000_000, 6_000_000, 2
			},
			func(o *transcodeOptions) { o.Frames, o.KeyframesUS, o.TrimEndUS = 1, nil, 0 },
		} {
			h := hwBase(hw)
			if hw == worker.HLSEncoderNVENC {
				h.Preset = "p4"
			}
			mod(&h)
			g := hwGPUPath(h, "")
			ha, ga := transcodeArgs(h), transcodeArgs(g)
			if !slices.Equal(tailFrom(ha, "-map_metadata"), tailFrom(ga, "-map_metadata")) {
				t.Errorf("%s: encoder arguments differ between the paths\nhybrid %q\ngpu    %q", hw, tailFrom(ha, "-map_metadata"), tailFrom(ga, "-map_metadata"))
			}
			if !containsRun(ha, hwEncoderArgs(h)) || !containsRun(ga, hwEncoderArgs(g)) {
				t.Errorf("%s: a path does not use hwEncoderArgs", hw)
			}
			for _, a := range [][]string{ha, ga} {
				j := strings.Join(a, " ")
				if !slices.Contains(a, encoderOf[hw]) {
					t.Errorf("%s: vector lacks %s: %q", hw, encoderOf[hw], a)
				}
				for other, enc := range encoderOf {
					if other != hw && strings.Contains(j, enc) {
						t.Errorf("%s: vector names %s: %q", hw, enc, a)
					}
				}
				for _, bad := range []string{"libx264", "-x264-params"} {
					if strings.Contains(j, bad) {
						t.Errorf("%s: vector holds %q: %q", hw, bad, a)
					}
				}
				if (hw == worker.HLSEncoderVAAPI) != slices.Contains(a, "-init_hw_device") {
					t.Errorf("%s: -init_hw_device must be in VA-API vectors only: %q", hw, a)
				}
			}
			if !slices.Contains(ga, "-hwaccel") || slices.Contains(ha, "-hwaccel") {
				t.Errorf("%s: -hwaccel must be on the GPU path only", hw)
			}
			// A GPU path that filters on the CPU keeps the software graph;
			// every hybrid path keeps it too (uploaded for VA-API).
			sw := h
			sw.HW = ""
			swGraph := transcodeArgs(sw)[slices.Index(transcodeArgs(sw), "-filter_complex")+1]
			hg := ha[slices.Index(ha, "-filter_complex")+1]
			gg := ga[slices.Index(ga, "-filter_complex")+1]
			want := swGraph
			if hw == worker.HLSEncoderVAAPI {
				want = vaapiUpload(swGraph)
			}
			if hg != want {
				t.Errorf("%s: hybrid graph %q, want %q", hw, hg, want)
			}
			if !hwDecodeOnGPUFilters[hw] && gg != swGraph {
				t.Errorf("%s: GPU-path graph %q, want the software graph", hw, gg)
			}
		}
		o := hwBase(hw)
		o.Frames, o.Matrix = 1, "bt470bg"
		for _, a := range [][]string{transcodeArgs(o), transcodeArgs(hwGPUPath(o, ""))} {
			for _, pair := range [][]string{{"-frames:v", "1"}, {"-colorspace", "bt470bg"}, {"-color_range", "tv"}, {"-g", hwGOP}} {
				if !containsRun(a, pair) {
					t.Errorf("%s: missing %v in %q", hw, pair, a)
				}
			}
		}
		o.Matrix = "bt709,evil"
		if a := transcodeArgs(o); strings.Contains(strings.Join(a, " "), "evil") || !containsRun(a, []string{"-colorspace", "bt709"}) {
			t.Errorf("%s: vector %q", hw, a)
		}
	}
	// VA-API's low-power mode and level are spelt as the encoder reads
	// them.
	o := hwBase(worker.HLSEncoderVAAPI)
	o.Level = "3.0"
	if a := transcodeArgs(o); !containsRun(a, []string{"-low_power", "1"}) || !containsRun(a, []string{"-level:v", "30"}) {
		t.Errorf("VA-API vector %q", a)
	}
	o.LowPower = false
	if a := transcodeArgs(o); !containsRun(a, []string{"-low_power", "0"}) {
		t.Errorf("VA-API vector %q", a)
	}
}

// TestH264LevelIDC: every level the ladder picks becomes its level_idc,
// and anything else a harmless 0 rather than text.
func TestH264LevelIDC(t *testing.T) {
	for name, want := range map[string]string{"3.0": "30", "3.1": "31", "4.0": "40", "4.1": "41", "5.2": "52", "6.2": "62",
		"": "0", "4": "0", "4.1.1": "0", "x.1": "0", "9.0": "0", "-4.1": "0", "4.10": "0"} {
		if got := h264LevelIDC(name); got != want {
			t.Errorf("h264LevelIDC(%q) = %q, want %q", name, got, want)
		}
	}
	for _, idc := range []int{30, 31, 32, 40, 41, 42, 50, 51, 52, 60, 61, 62} {
		if got := h264LevelIDC(worker.H264LevelName(idc)); got != strconv.Itoa(idc) {
			t.Errorf("level %d: %q", idc, got)
		}
	}
}

// TestHWCheckGolden: the start-up checks are fixed vectors, encoding with
// exactly a job's encoder options.
func TestHWCheckGolden(t *testing.T) {
	cases := map[string]transcodeOptions{
		"tools_vaapi_check_low_power":  hwCheckOptions(worker.HLSEncoderVAAPI, defaultNVENCPreset, "/dev/dri/renderD128", true),
		"tools_vaapi_check":            hwCheckOptions(worker.HLSEncoderVAAPI, defaultNVENCPreset, "/dev/dri/renderD128", false),
		"tools_videotoolbox_check":     hwCheckOptions(worker.HLSEncoderVideoToolbox, defaultNVENCPreset, "", false),
		"tools_nvenc_check_via_hwopts": hwCheckOptions(worker.HLSEncoderNVENC, defaultNVENCPreset, "", false),
	}
	for name, o := range cases {
		a := hwCheckArgs(o)
		if name == "tools_nvenc_check_via_hwopts" {
			if !slices.Equal(a, nvencCheckArgs(defaultNVENCPreset)) {
				t.Errorf("NVENC check differs from nvencCheckArgs: %q", a)
			}
			continue
		}
		checkGolden(t, name, a)
		if !containsRun(a, hwEncoderArgs(o)) {
			t.Errorf("%s: the check does not use the job encoder options: %q", name, a)
		}
	}
}

// TestHWDecodeSuits: the VA-API GPU path takes what NVDEC's does (it too
// filters on the GPU); VideoToolbox's takes rotated, interlaced and
// full-range sources, since its frames go through the software graph.
func TestHWDecodeSuits(t *testing.T) {
	for _, c := range []struct {
		hw, codec, pixFmt, rng string
		rot                    int
		deint, av1             bool
		dec                    string
		ok                     bool
	}{
		{worker.HLSEncoderVAAPI, "h264", "yuv420p", "tv", 0, false, true, "", true},
		{worker.HLSEncoderVAAPI, "hevc", "yuv420p10le", "tv", 0, false, true, "", true},
		{worker.HLSEncoderVAAPI, "h264", "yuv420p", "pc", 0, false, true, "", false},
		{worker.HLSEncoderVAAPI, "h264", "yuv420p", "tv", 90, false, true, "", false},
		{worker.HLSEncoderVAAPI, "h264", "yuv420p", "tv", 0, true, true, "", false},
		{worker.HLSEncoderVAAPI, "av1", "yuv420p10le", "tv", 0, false, true, decoderNativeAV1, true},
		{worker.HLSEncoderVAAPI, "av1", "yuv420p", "tv", 0, false, false, "", false},
		{worker.HLSEncoderVAAPI, "vc1", "yuv420p", "tv", 0, false, true, "", false},
		{worker.HLSEncoderVAAPI, "h264", "yuv422p", "tv", 0, false, true, "", false},
		{worker.HLSEncoderVideoToolbox, "h264", "yuv420p", "tv", 0, false, true, "", true},
		{worker.HLSEncoderVideoToolbox, "h264", "yuv420p", "pc", 90, true, true, "", true},
		{worker.HLSEncoderVideoToolbox, "hevc", "yuv420p10le", "tv", 270, false, true, "", true},
		{worker.HLSEncoderVideoToolbox, "av1", "yuv420p", "tv", 0, false, true, decoderNativeAV1, true},
		{worker.HLSEncoderVideoToolbox, "mpeg2video", "yuv420p", "tv", 0, false, true, "", false},
		{worker.HLSEncoderVideoToolbox, "h264", "yuv444p", "tv", 0, false, true, "", false},
		{"software", "h264", "yuv420p", "tv", 0, false, true, "", false},
		{"", "h264", "yuv420p", "tv", 0, false, true, "", false},
	} {
		dec, ok := hwDecodeSuits(c.hw, c.codec, c.pixFmt, c.rng, c.rot, c.deint, c.av1)
		if ok != c.ok || ok && dec != c.dec {
			t.Errorf("%s %s %s %q rot %d deint %v av1 %v: %q %v, want %q %v", c.hw, c.codec, c.pixFmt, c.rng, c.rot, c.deint, c.av1, dec, ok, c.dec, c.ok)
		}
	}
	for hw, table := range hwDecodeFormats {
		if !worker.IsHardwareEncoder(hw) {
			t.Errorf("decode table for %q, not a hardware encoder", hw)
		}
		for codec := range table {
			if _, ok := transcodeDecoders[codec]; !ok {
				t.Errorf("%s: %s is in the GPU decode table but not decodable in software", hw, codec)
			}
		}
	}
	// Every hardware encoder has a backend, and every backend an encoder.
	for _, hw := range worker.HardwareEncoders {
		if !slices.ContainsFunc(hwBackends, func(b *hwBackend) bool { return b.encoder == hw }) {
			t.Errorf("no backend for %s", hw)
		}
	}
}

// TestVAAPIDevice: only render nodes reach a vector, and the lowest one
// in the directory is the default.
func TestVAAPIDevice(t *testing.T) {
	for p, ok := range map[string]bool{"/dev/dri/renderD128": true, "/dev/dri/renderD129": true, "/dev/dri/renderD1": true,
		"/dev/dri/card0": false, "/dev/dri/renderD": false, "/dev/dri/renderD12345": false, "/dev/dri/renderD128/../x": false,
		"/dev/dri/renderD128 ": false, "dev/dri/renderD128": false, "/dev/dri/renderD128\n": false, "": false} {
		if validVAAPIDevice(p) != ok {
			t.Errorf("validVAAPIDevice(%q) = %v", p, !ok)
		}
	}
	dir := t.TempDir()
	if got := findRenderNode(dir); got != "" {
		t.Errorf("empty dir: %q", got)
	}
	for _, n := range []string{"card0", "card1", "renderD130", "renderD129", "renderDx", "by-path"} {
		if err := os.WriteFile(dir+"/"+n, nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The directory is not /dev/dri, so no path it yields is valid.
	if got := findRenderNode(dir); got != "" {
		t.Errorf("non-/dev/dri dir: %q", got)
	}
}

// TestGPUCandidates: which backends a mode allows, on which system, with
// which pieces of ffmpeg.
func TestGPUCandidates(t *testing.T) {
	all := map[string]map[string]bool{
		"encoders": {"h264_nvenc": true, "h264_vaapi": true, "h264_videotoolbox": true},
		"filters":  {"color": true, "hwupload": true, "scale_cuda": true, "scale_vaapi": true},
		"decoders": {decoderNativeAV1: true},
	}
	hwaccels := map[string]bool{"cuda": true, "vaapi": true, "videotoolbox": true}
	names := func(cs []hwCandidate) (out []string) {
		for _, c := range cs {
			out = append(out, c.b.encoder)
		}
		return out
	}
	for _, c := range []struct {
		mode, goos string
		want       []string
	}{
		{HWAccelAuto, "linux", []string{"nvenc", "vaapi"}},
		{HWAccelAuto, "darwin", []string{"nvenc", "videotoolbox"}},
		{HWAccelNVIDIA, "linux", []string{"nvenc"}},
		{HWAccelVAAPI, "linux", []string{"vaapi"}},
		{HWAccelVAAPI, "darwin", nil},
		{HWAccelVideoToolbox, "darwin", []string{"videotoolbox"}},
		{HWAccelVideoToolbox, "linux", nil},
	} {
		got, av1, _ := gpuCandidates(c.mode, c.goos, all, hwaccels)
		if !slices.Equal(names(got), c.want) || !av1 {
			t.Errorf("%s on %s: %v (av1 %v), want %v", c.mode, c.goos, names(got), av1, c.want)
		}
		for _, g := range got {
			if !g.decode {
				t.Errorf("%s on %s: %s without its decode path", c.mode, c.goos, g.b.encoder)
			}
		}
	}
	// Without hwupload VA-API cannot encode software frames: not offered.
	noUpload := map[string]map[string]bool{"encoders": all["encoders"], "filters": {"color": true, "scale_vaapi": true}}
	if got, _, missing := gpuCandidates(HWAccelVAAPI, "linux", noUpload, hwaccels); len(got) != 0 || len(missing) != 1 || !strings.Contains(missing[0], "hwupload") {
		t.Errorf("no hwupload: %v %v", names(got), missing)
	}
	// Without scale_vaapi or the vaapi hwaccel only the GPU decode path
	// goes.
	noScale := map[string]map[string]bool{"encoders": all["encoders"], "filters": {"color": true, "hwupload": true}}
	if got, _, _ := gpuCandidates(HWAccelVAAPI, "linux", noScale, hwaccels); len(got) != 1 || got[0].decode {
		t.Errorf("no scale_vaapi: %+v", got)
	}
	if got, _, _ := gpuCandidates(HWAccelVAAPI, "linux", all, map[string]bool{"cuda": true}); len(got) != 1 || got[0].decode {
		t.Errorf("no vaapi hwaccel: %+v", got)
	}
}
