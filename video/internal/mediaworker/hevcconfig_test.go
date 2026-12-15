package mediaworker

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func TestHEVCConfigArgsGolden(t *testing.T) {
	args := hevcConfigArgs(inputURL, mediaFormats, 2, 3)
	checkGolden(t, "probe_hevc_config", args)
	for _, a := range args {
		if a == "-show_streams" || a == "-show_packets" {
			t.Errorf("%s would dump more than the one stream's extradata", a)
		}
	}
}

// spacedHex is mustHex of hex written in groups.
func spacedHex(t *testing.T, s string) []byte {
	t.Helper()
	return mustHex(t, strings.ReplaceAll(s, " ", ""))
}

// TestParseHEVCConfig: an hvcC's header is taken as it is; Annex B
// parameter sets are combined as ffmpeg's hvcC writer combines them, with
// emulation prevention bytes removed and other layers ignored.
func TestParseHEVCConfig(t *testing.T) {
	// The start of x265's hvcC for 4:4:4 (Range Extensions, constraint
	// bytes 9E 08) and of a Main one written with the non-packed flag (B0).
	rext := spacedHex(t, "0104 0800 0000 9e08 0000 0000 3cf0 00fc fff8 f800 000f 03")
	if got := parseHEVCConfig(rext).Codecs("hvc1"); got != "hvc1.4.10.L60.9E.8" {
		t.Errorf("rext hvcC: %s", got)
	}
	main := spacedHex(t, "0101 6000 0000 b000 0000 0000 7bf0 00fc fdf8 f800 000f 03")
	if got := parseHEVCConfig(main).Codecs("hvc1"); got != "hvc1.1.6.L123.B0" {
		t.Errorf("main hvcC: %s", got)
	}
	// High tier, Main 10, profile space 0, level 5.1.
	high := spacedHex(t, "0122 2000 0000 9000 0000 0000 99f0 00fc fdfa fa00 000f 03")
	if got := parseHEVCConfig(high).Codecs("hvc1"); got != "hvc1.2.4.H153.90" {
		t.Errorf("high tier hvcC: %s", got)
	}

	// x265's Annex B parameter sets as MPEG-TS carries them (Main 4:4:4
	// at level 2: the constraint bytes are 9E 08 with an emulation
	// prevention byte inside them).
	ts := spacedHex(t, "0000 0140 010c 01ff ff04 0800 0003 009e 0800 0003 0000 3c95 9809 0000 0001 4201"+
		"0104 0800 0003 009e 0800 0003 0000 3c90 0141 01e2 cb2b 3492 6578 0b70 2020 0040"+
		"0000 0300 4000 0006 4200 0000 0144 01c1 7286 0c46 2400")
	if got := parseHEVCConfig(ts).Codecs("hvc1"); got != "hvc1.4.10.L60.9E.8" {
		t.Errorf("annex b: %s", got)
	}
	// Flags count only when every parameter set sets them; the level is
	// the highest. VPS: Main, flags 1 and 2, B0, level 4.0; SPS: flag 1,
	// 90, level 4.1.
	vps := "4001 0c01 ffff 0160 0000 00b0 0000 0000 0078"
	sps := "4201 0101 4000 0000 9000 0000 0000 7b"
	if got := parseHEVCConfig(spacedHex(t, "0000 0001"+vps+"0000 01"+sps)).Codecs("hvc1"); got != "hvc1.1.2.L123.90" {
		t.Errorf("combined: %s", got)
	}
	// A parameter set of layer 1 is not the base layer's.
	layer1 := "4209 0101 4000 0000 9000 0000 0000 b4"
	if got := parseHEVCConfig(spacedHex(t, "0000 0001"+vps+"0000 01"+layer1)).Codecs("hvc1"); got != "hvc1.1.6.L120.B0" {
		t.Errorf("layer 1 counted: %s", got)
	}
	for name, b := range map[string][]byte{
		"empty":        nil,
		"short hvcC":   spacedHex(t, "0101 6000 0000 b000"),
		"no start":     spacedHex(t, "0201 6000 0000 b000 0000 0000 7bf0 00fc fdf8 f800 000f 03"),
		"only a PPS":   spacedHex(t, "0000 0144 01c1 7286 0c46 2400"),
		"truncated PS": spacedHex(t, "0000 0001 4201 0101 40"),
	} {
		if c := parseHEVCConfig(b); c != nil {
			t.Errorf("%s: %+v", name, c)
		}
	}
}

func TestParseHEVCConfigOutput(t *testing.T) {
	out := []byte(`{"programs":[],"streams":[{"index":3,"extradata":"\n00000000: 0101 6000 0000 b000 0000 0000 7bf0 00fc  ..` + "`" + `.............\n00000010: fdf8 f800 000f 03                        .......\n"}]}`)
	if c := parseHEVCConfigOutput(out, 3); c == nil || c.Codecs("hvc1") != "hvc1.1.6.L123.B0" {
		t.Errorf("parsed %+v", c)
	}
	if c := parseHEVCConfigOutput(out, 0); c != nil {
		t.Errorf("another stream's: %+v", c)
	}
	for _, bad := range []string{``, `{}`, `{"streams":[{"index":3}]}`, `{"streams":[{"index":3,"extradata":"zz"}]}`} {
		if c := parseHEVCConfigOutput([]byte(bad), 3); c != nil {
			t.Errorf("%q: %+v", bad, c)
		}
	}
}

// FuzzParseHEVCConfig: extradata comes from untrusted files; reading it
// never panics.
func FuzzParseHEVCConfig(f *testing.F) {
	f.Add([]byte{1, 1, 0x60, 0, 0, 0, 0xb0, 0, 0, 0, 0, 0, 0x7b, 0xf0, 0, 0xfc, 0xfd, 0xf8, 0xf8, 0, 0, 0x0f, 3})
	f.Add([]byte{0, 0, 1, 0x42, 1, 1, 1, 0x40, 0, 0, 3, 0, 0x90})
	f.Fuzz(func(t *testing.T, b []byte) { parseHEVCConfig(b) })
}

// TestHEVCConfigMatchesCopiedInit: for x265 sources in Matroska, MP4 and
// MPEG-TS (an hvcC, and Annex B parameter sets), the probe's HEVC
// configuration names exactly the hvcC that the worker's copy job writes
// into its init segment, which is what a player compares CODECS with.
func TestHEVCConfigMatchesCopiedInit(t *testing.T) {
	e := newEnv(t, nil)
	needEncoders(t, "libx265")
	for i, c := range []struct {
		rel   string
		extra []string
	}{
		{"main.mkv", []string{"-pix_fmt", "yuv420p"}},
		{"main10.mp4", []string{"-pix_fmt", "yuv420p10le", "-tag:v", "hvc1"}},
		{"main.ts", []string{"-pix_fmt", "yuv420p"}},
	} {
		t.Run(c.rel, func(t *testing.T) {
			args := []string{"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25", "-t", "2",
				"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=error"}
			e.genFile(c.rel, append(args, c.extra...)...)
			r := e.probe("films", c.rel)
			if r.Code != 200 {
				t.Fatalf("probe: %d %s", r.Code, r.Body)
			}
			var res worker.ProbeResult
			if err := json.Unmarshal(r.Body, &res); err != nil {
				t.Fatal(err)
			}
			if len(res.Video) != 1 || res.Video[0].HEVC == nil {
				t.Fatalf("probe video %+v", res.Video)
			}
			id := testJobID(900 + i)
			kf := e.keyframes(c.rel, 0)
			if cr := e.createJob(id, worker.HLSJobRequest{Root: "films", Path: c.rel, Kind: worker.HLSKindVideo, Stream: 0,
				TagHVC1: true, SegmentStartsMS: planSegments(kf.TimesMS, 6000)}); cr.Code/100 != 2 {
				t.Fatalf("create: %d %s", cr.Code, cr.Body)
			}
			ir := e.initSeg(id)
			if ir.Code != 200 {
				t.Fatalf("init: %d %.200s", ir.Code, ir.Body)
			}
			t.Logf("CODECS %s", res.Video[0].HEVC.Codecs("hvc1"))
			if got, want := res.Video[0].HEVC.Codecs("hvc1"), hvcCCodecs(t, ir.Body); got != want {
				t.Errorf("probe says %s, the copy's hvcC %s", got, want)
			}
		})
	}
}
