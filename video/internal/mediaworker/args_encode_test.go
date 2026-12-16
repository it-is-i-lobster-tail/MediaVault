package mediaworker

import (
	"regexp"
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// encodeVectors are the encoded download runs' argument lists under golden
// test and the invariants of TestArgsHLSInvariants: SDR from the start and
// seeking, PQ with and without HDR10 static metadata, HLG, the one-frame
// init run, a deinterlaced and rotated SDR source, and the frame side-data
// probe.
func encodeVectors() []argVector {
	base := transcodeOptions{Input: inputURL, Formats: mediaFormats, Threads: 2, Stream: 0, OffsetUS: -1_500_000,
		Width: 1280, Height: 720, MaxRate: 5_000_000, BufSize: worker.EncodeBufSize(5_000_000),
		Preset: "medium", Level: "4.0", StartNumber: 1, Matrix: "bt709",
		Encode: &encodeOptions{CRF: 19, Range: worker.HLSRangeSDR}}
	sdr := base
	sdr.TrimEndUS = 36_000_000
	sdr.KeyframesUS = []int64{6_000_000, 12_000_000, 18_000_000, 24_000_000, 30_000_000}

	seek := sdr
	seek.Seek, seek.SeekUS = true, 1_500_000+58_000_000
	seek.TrimStartUS, seek.TrimEndUS = 60_000_000, 96_000_000
	seek.KeyframesUS = []int64{66_000_000, 72_000_000, 78_000_000, 84_000_000, 90_000_000}
	seek.StartNumber = 11

	pq := base
	pq.OffsetUS = 0
	pq.Width, pq.Height, pq.MaxRate, pq.BufSize, pq.Level = 3840, 2160, 25_000_000, worker.EncodeBufSize(25_000_000), "5.1"
	pq.Matrix = "bt2020nc"
	pq.KeyframesUS = []int64{6_000_000, 12_000_000}
	pq.Encode = &encodeOptions{CRF: 20, Range: worker.HLSRangePQ, HDR: hdrMetadata{
		Display:    [10]int64{13250, 34500, 7500, 3000, 34000, 16000, 15635, 16450, 10000000, 1},
		HasDisplay: true, MaxCLL: 1000, MaxFALL: 400, HasLight: true,
	}}

	pqBare := pq
	pqBare.Encode = &encodeOptions{CRF: 20, Range: worker.HLSRangePQ}

	hlg := pq
	hlg.Width, hlg.Height, hlg.MaxRate, hlg.BufSize, hlg.Level = 1920, 1080, 10_000_000, worker.EncodeBufSize(10_000_000), "4.1"
	hlg.Encode = &encodeOptions{CRF: 19, Range: worker.HLSRangeHLG}

	initOnly := pq
	initOnly.KeyframesUS = nil
	initOnly.Frames = 1

	deintRot := base
	deintRot.Deinterlace, deintRot.Rotation = true, 90
	deintRot.Width, deintRot.Height, deintRot.Level = 406, 720, "3.1"
	deintRot.Matrix = "smpte170m"
	deintRot.Preset = "veryfast"
	deintRot.KeyframesUS = []int64{6_000_000}

	return []argVector{
		{"hls_encode_sdr_start", transcodeArgs(sdr), "hls"},
		{"hls_encode_sdr_seek", transcodeArgs(seek), "hls"},
		{"hls_encode_pq_hdr10", transcodeArgs(pq), "hls"},
		{"hls_encode_pq_no_metadata", transcodeArgs(pqBare), "hls"},
		{"hls_encode_hlg", transcodeArgs(hlg), "hls"},
		{"hls_encode_init_only", transcodeArgs(initOnly), "hls"},
		{"hls_encode_deinterlace_rotate", transcodeArgs(deintRot), "hls"},
		{"hls_encode_hdr_probe", encodeProbeArgs(inputURL, mediaFormats, 2, 0), "probe"},
	}
}

var (
	reEncodeGraph = regexp.MustCompile(`^\[0:[0-9]+\](setpts=PTS\+-?[0-9]+\.[0-9]{6}/TB,)?(bwdif=mode=send_frame:parity=auto:deint=all,)?` +
		`(transpose=clock,|hflip,vflip,|transpose=cclock,)?(trim=(start=[0-9]+\.[0-9]{6}(:end=[0-9]+\.[0-9]{6})?|end=[0-9]+\.[0-9]{6}),)?` +
		`scale=[0-9]+:[0-9]+:flags=bicubic:out_range=tv,setsar=1,format=yuv420p(10le)?\[v\]$`)
	reX265Params = regexp.MustCompile(`^keyint=-1:min-keyint=1:scenecut=0:open-gop=0:info=0:high-tier=0:level-idc=[3-6]\.[0-2]` +
		`(:hdr10=1(:master-display=G\([0-9]+,[0-9]+\)B\([0-9]+,[0-9]+\)R\([0-9]+,[0-9]+\)WP\([0-9]+,[0-9]+\)L\([0-9]+,[0-9]+\))?(:max-cll=[0-9]+,[0-9]+)?)?$`)
	encodeFixed = []string{"libx265", "-crf", "-maxrate", "-bufsize", "-profile:v", worker.HEVCMain, worker.HEVCMain10,
		"-color_primaries", "bt2020", "-color_trc", "smpte2084", "arib-std-b67", "-colorspace", "bt2020nc", "bt709", "smpte170m",
		"-color_range", "tv", "-forced-idr", "-force_key_frames", "-x265-params", "-tag:v", "hvc1",
		"-select_streams", "%+#1", "-show_entries", "frame=stream_index:side_data", "-read_intervals", "-print_format", "json"}
)

// encodeElementOK vets an element of an encode vector.
func encodeElementOK(x string) bool {
	return slices.Contains(encodeFixed, x) || x265Presets[x] || reEncodeGraph.MatchString(x) || reX265Params.MatchString(x)
}

func TestX265Params(t *testing.T) {
	sdr := x265ParamString("4.1", encodeOptions{CRF: 19, Range: worker.HLSRangeSDR,
		HDR: hdrMetadata{HasLight: true, MaxCLL: 1, MaxFALL: 1}})
	if sdr != "keyint=-1:min-keyint=1:scenecut=0:open-gop=0:info=0:high-tier=0:level-idc=4.1" {
		t.Errorf("SDR never carries HDR metadata: %q", sdr)
	}
	light := x265ParamString("5.1", encodeOptions{Range: worker.HLSRangePQ, HDR: hdrMetadata{HasLight: true, MaxCLL: 1000, MaxFALL: 400}})
	if want := "keyint=-1:min-keyint=1:scenecut=0:open-gop=0:info=0:high-tier=0:level-idc=5.1:hdr10=1:max-cll=1000,400"; light != want {
		t.Errorf("got %q, want %q", light, want)
	}
	hlg := x265ParamString("5.1", encodeOptions{Range: worker.HLSRangeHLG, HDR: hdrMetadata{HasLight: true, MaxCLL: 1000, MaxFALL: 400}})
	if !reX265Params.MatchString(hlg) || regexp.MustCompile(`hdr10`).MatchString(hlg) {
		t.Errorf("HLG carries no HDR10 metadata: %q", hlg)
	}
}

func TestParseHDRMetadata(t *testing.T) {
	out := []byte(`{"packets_and_frames":[{"type":"packet"},{"type":"frame","side_data_list":[{"side_data_type":"H.26[45] User Data Unregistered SEI message"},
		{"side_data_type":"Mastering display metadata","red_x":"34000/50000","red_y":"16000/50000","green_x":"13250/50000",
		"green_y":"34500/50000","blue_x":"7500/50000","blue_y":"3000/50000","white_point_x":"15635/50000",
		"white_point_y":"16450/50000","min_luminance":"1/10000","max_luminance":"10000000/10000"},
		{"side_data_type":"Content light level metadata","max_content":1000,"max_average":400}]}]}`)
	got := parseHDRMetadata(out)
	want := hdrMetadata{Display: [10]int64{13250, 34500, 7500, 3000, 34000, 16000, 15635, 16450, 10000000, 1},
		HasDisplay: true, MaxCLL: 1000, MaxFALL: 400, HasLight: true}
	if got != want {
		t.Errorf("got %+v, want %+v", got, want)
	}
	for name, doc := range map[string]string{
		"none":          `{"frames":[{}]}`,
		"no frames":     `{}`,
		"garbage":       `not json`,
		"bad rational":  `{"frames":[{"side_data_list":[{"side_data_type":"Mastering display metadata","red_x":"x/y"}]}]}`,
		"negative":      `{"frames":[{"side_data_list":[{"side_data_type":"Mastering display metadata","red_x":"-1/2","red_y":"1/2","green_x":"1/2","green_y":"1/2","blue_x":"1/2","blue_y":"1/2","white_point_x":"1/2","white_point_y":"1/2","min_luminance":"0/1","max_luminance":"1000/1"}]}]}`,
		"over limit":    `{"frames":[{"side_data_list":[{"side_data_type":"Mastering display metadata","red_x":"3/2","red_y":"1/2","green_x":"1/2","green_y":"1/2","blue_x":"1/2","blue_y":"1/2","white_point_x":"1/2","white_point_y":"1/2","min_luminance":"0/1","max_luminance":"1000/1"}]}]}`,
		"min above max": `{"frames":[{"side_data_list":[{"side_data_type":"Mastering display metadata","red_x":"1/2","red_y":"1/2","green_x":"1/2","green_y":"1/2","blue_x":"1/2","blue_y":"1/2","white_point_x":"1/2","white_point_y":"1/2","min_luminance":"10/1","max_luminance":"1/1"}]}]}`,
		"cll too large": `{"frames":[{"side_data_list":[{"side_data_type":"Content light level metadata","max_content":70000,"max_average":400}]}]}`,
	} {
		if got := parseHDRMetadata([]byte(doc)); got != (hdrMetadata{}) {
			t.Errorf("%s: got %+v, want none", name, got)
		}
	}
}

func TestValidateHEVC(t *testing.T) {
	ok := worker.HLSJobRequest{Root: "r", Path: "p", Kind: worker.HLSKindVideo, Download: true,
		SegmentStartsMS: []int64{0, 6000, 12000},
		Video: &worker.HLSVideo{Mode: worker.HLSVideoHEVC, Width: 1280, Height: 720, MaxRate: 5_000_000, CRF: 19,
			Range: worker.HLSRangeSDR, Preset: "medium"}}
	if err := validateHLSRequest(&ok); err != nil {
		t.Fatalf("valid request refused: %v", err)
	}
	for name, mut := range map[string]func(r *worker.HLSJobRequest){
		"not a download": func(r *worker.HLSJobRequest) { r.Download = false },
		"h264 download":  func(r *worker.HLSJobRequest) { r.Video.Mode = worker.HLSVideoH264; r.Video.BitRate = 1_000_000 },
		"hardware":       func(r *worker.HLSJobRequest) { r.Video.Encoder = worker.HLSEncoderNVENC },
		"bit rate":       func(r *worker.HLSJobRequest) { r.Video.BitRate = 1_000_000 },
		"crf over":       func(r *worker.HLSJobRequest) { r.Video.CRF = 52 },
		"crf negative":   func(r *worker.HLSJobRequest) { r.Video.CRF = -1 },
		"range":          func(r *worker.HLSJobRequest) { r.Video.Range = "dolby_vision" },
		"no range":       func(r *worker.HLSJobRequest) { r.Video.Range = "" },
		"preset":         func(r *worker.HLSJobRequest) { r.Video.Preset = "placebo" },
		"max rate low":   func(r *worker.HLSJobRequest) { r.Video.MaxRate = 1000 },
		"max rate high":  func(r *worker.HLSJobRequest) { r.Video.MaxRate = worker.MaxHLSVideoBitRate + 1 },
		"odd width":      func(r *worker.HLSJobRequest) { r.Video.Width = 1281 },
		"not uniform":    func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 6000, 13000} },
		"tag hvc1":       func(r *worker.HLSJobRequest) { r.TagHVC1 = true },
		"h264 with crf": func(r *worker.HLSJobRequest) {
			r.Download = false
			r.Video.Mode = worker.HLSVideoH264
			r.Video.BitRate = 1_000_000
		},
		"h264 with preset": func(r *worker.HLSJobRequest) {
			r.Download = false
			r.Video = &worker.HLSVideo{Mode: worker.HLSVideoH264, Width: 2, Height: 2, BitRate: 100_000, MaxRate: 100_000, Preset: "fast"}
		},
	} {
		r := ok
		v := *ok.Video
		r.Video = &v
		r.SegmentStartsMS = slices.Clone(ok.SegmentStartsMS)
		mut(&r)
		if err := validateHLSRequest(&r); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSourceRange(t *testing.T) {
	for tr, want := range map[string]string{"smpte2084": worker.HLSRangePQ, "arib-std-b67": worker.HLSRangeHLG,
		"bt709": worker.HLSRangeSDR, "": worker.HLSRangeSDR} {
		if got := sourceRange(tr); got != want {
			t.Errorf("%q: %q, want %q", tr, got, want)
		}
	}
}

// TestX265CheckGolden: the start-up check's encodes, one per bit depth.
func TestX265CheckGolden(t *testing.T) {
	checkGolden(t, "tools_x265_check_main", x265CheckArgs(worker.HLSRangeSDR))
	checkGolden(t, "tools_x265_check_main10", x265CheckArgs(worker.HLSRangePQ))
}
