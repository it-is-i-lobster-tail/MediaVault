package ctl

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/api/apigen"
)

// box builds an MP4 box; fullBox one with version and flags.
func box(typ string, body ...[]byte) []byte {
	b := bytes.Join(body, nil)
	out := binary.BigEndian.AppendUint32(nil, uint32(8+len(b)))
	return append(append(out, typ...), b...)
}

func u32(vs ...uint32) []byte {
	var out []byte
	for _, v := range vs {
		out = binary.BigEndian.AppendUint32(out, v)
	}
	return out
}

// testInit is an init segment of one track: timescale, a sample entry of
// the given type and size, and a 1-frame default duration.
func testInit(entry string, w, h int, timescale uint32) []byte {
	mdhd := box("mdhd", u32(0, 0, 0, timescale, 0, 0))
	visual := make([]byte, 78)
	binary.BigEndian.PutUint16(visual[24:], uint16(w))
	binary.BigEndian.PutUint16(visual[26:], uint16(h))
	stsd := box("stsd", u32(0, 1), box(entry, visual))
	trak := box("trak", box("mdia", mdhd, box("minf", box("stbl", stsd))))
	trex := box("trex", u32(0, 1, 1, 1000, 0, sampleNonSync))
	return append(box("ftyp", []byte("iso6"), u32(0)), box("moov", trak, box("mvex", trex))...)
}

// testSegment is a media segment of n frames of dur ticks from tfdt; the
// first sample is a sync sample when sync is set.
func testSegment(tfdt uint64, n int, dur uint32, sync bool) []byte {
	first := uint32(sampleNonSync)
	if sync {
		first = 0
	}
	trun := u32(0x000905, uint32(n), 0, first)
	for range n {
		trun = append(trun, u32(dur, 0)...)
	}
	tf := append(u32(1<<24), binary.BigEndian.AppendUint64(nil, tfdt)...)
	traf := box("traf", box("tfhd", u32(0x020000, 1)), box("tfdt", tf), box("trun", trun))
	return append(box("moof", box("mfhd", u32(0, 1)), traf), box("mdat")...)
}

func TestTranscodeProblems(t *testing.T) {
	tv := apigen.VideoVariant{Name: "v1", Width: 1280, Height: 720, BitRate: 4_000_000, MaxBitRate: 5_000_000, Codecs: "avc1.64001F"}
	// 6 s segments, the last 4 s, at 25 fps in a 12800 timescale (512 a frame).
	pl := &hlsMediaPlaylist{Segments: []hlsSegment{{"0.m4s", 6}, {"1.m4s", 6}, {"2.m4s", 6}, {"3.m4s", 4}}}
	const ts, frame = 12800, 512
	seg := func(i int, sync bool) []byte {
		start := uint64(i) * 6 * ts
		n := 150
		if i == 3 {
			n = 100
		}
		return testSegment(start, n, frame, sync)
	}
	picks := transcodePicks(len(pl.Segments))
	if want := []int{2, 1, 0, 3}; !slices.Equal(picks, want) {
		t.Fatalf("picks %v, want %v", picks, want)
	}
	good := func() [][]byte {
		var out [][]byte
		for _, i := range picks {
			out = append(out, seg(i, true))
		}
		return out
	}
	init := testInit("avc1", 1280, 720, ts)
	if probs := transcodeProblems(tv, pl, init, picks, good()); len(probs) != 0 {
		t.Fatalf("good variant: %v", probs)
	}
	for _, c := range []struct {
		name string
		init []byte
		segs func() [][]byte
		want string
	}{
		{"hevc", testInit("hvc1", 1280, 720, ts), good, `sample entry "hvc1"`},
		{"size", testInit("avc1", 1920, 1080, ts), good, "picture 1920x1080, the variant is 1280x720"},
		{"no keyframe", init, func() [][]byte { s := good(); s[1] = seg(1, false); return s }, "segment 1 does not start with a keyframe"},
		{"late", init, func() [][]byte { s := good(); s[0] = testSegment(2*6*ts+2*frame, 150, frame, true); return s }, "segment 2 starts at 12.080s"},
		{"gap", init, func() [][]byte { s := good(); s[1] = testSegment(6*ts, 148, frame, true); return s }, "segment 1 ends at 11.920s but segment 2 starts at 12.000s"},
		{"empty", init, func() [][]byte { s := good(); s[2] = box("moof"); return s }, "segment 0: segment holds no samples"},
	} {
		probs := strings.Join(transcodeProblems(tv, pl, c.init, picks, c.segs()), "\n")
		if !strings.Contains(probs, c.want) {
			t.Errorf("%s: want %q in:\n%s", c.name, c.want, probs)
		}
	}
}

func TestTranscodePicks(t *testing.T) {
	for n, want := range map[int][]int{0: nil, 1: {0}, 2: {0, 1}, 3: {2, 1, 0}, 4: {2, 1, 0, 3}, 10: {6, 5, 0, 9}} {
		if got := transcodePicks(n); len(got)+len(want) > 0 && !slices.Equal(got, want) {
			t.Errorf("transcodePicks(%d) = %v, want %v", n, got, want)
		}
	}
}

func transcodedSession() *apigen.PlaySession {
	fr := 24.0
	enc := apigen.Software
	return &apigen.PlaySession{Mode: apigen.PlaybackModeHls, Video: apigen.PlaybackVideo{
		Encoder: &enc, Codec: apigen.H264, Width: 1920, Height: 1080, Hdr: apigen.VideoRangeSdr, FrameRate: &fr, Delivery: apigen.VideoDeliveryTranscode,
		SourceCodec: "av1", SourceWidth: 1920, SourceHeight: 1080,
		Variants: []apigen.VideoVariant{
			{Name: "v0", Width: 1920, Height: 1080, BitRate: 8_000_000, MaxBitRate: 10_000_000, FrameRate: 24, Codecs: "avc1.640028"},
			{Name: "v1", Width: 1280, Height: 720, BitRate: 4_000_000, MaxBitRate: 5_000_000, FrameRate: 24, Codecs: "avc1.64001F"},
			{Name: "v2", Width: 854, Height: 480, BitRate: 1_800_000, MaxBitRate: 2_250_000, FrameRate: 24, Codecs: "avc1.64001E"},
		}}}
}

func TestVideoDeliveryProblems(t *testing.T) {
	if probs := videoDeliveryProblems(transcodedSession()); len(probs) != 0 {
		t.Errorf("good transcode: %v", probs)
	}
	// Either encoder is right for a transcode.
	nv := transcodedSession()
	nvenc := apigen.Nvenc
	nv.Video.Encoder = &nvenc
	if probs := videoDeliveryProblems(nv); len(probs) != 0 {
		t.Errorf("good nvenc transcode: %v", probs)
	}
	copied := &apigen.PlaySession{Mode: apigen.PlaybackModeHls, Video: apigen.PlaybackVideo{Codec: apigen.Hevc, Width: 3840, Height: 2160,
		Delivery: apigen.VideoDeliveryCopy, SourceCodec: "hevc", SourceWidth: 3840, SourceHeight: 2160, Variants: []apigen.VideoVariant{}}}
	if probs := videoDeliveryProblems(copied); len(probs) != 0 {
		t.Errorf("good copy: %v", probs)
	}
	for _, c := range []struct {
		name string
		edit func(*apigen.PlaySession)
		want string
	}{
		{"copy with variants", func(p *apigen.PlaySession) {
			p.Video.Delivery = apigen.VideoDeliveryCopy
			p.Video.SourceCodec = "h264"
		}, "copied video with 3 variants"},
		{"copy with an encoder", func(p *apigen.PlaySession) {
			p.Video.Delivery = apigen.VideoDeliveryCopy
		}, "copied video with encoder software"},
		{"no encoder", func(p *apigen.PlaySession) { p.Video.Encoder = nil }, "transcoded video with encoder "},
		{"unknown encoder", func(p *apigen.PlaySession) {
			e := apigen.VideoEncoder("qsv")
			p.Video.Encoder = &e
		}, "transcoded video with encoder qsv"},
		{"direct", func(p *apigen.PlaySession) { p.Mode = apigen.PlaybackModeDirect }, "transcoded video in mode direct"},
		{"hevc", func(p *apigen.PlaySession) { p.Video.Codec = apigen.Hevc }, "want h264 sdr"},
		{"none", func(p *apigen.PlaySession) { p.Video.Variants = nil }, "without variants"},
		{"top", func(p *apigen.PlaySession) { p.Video.Width = 1280 }, "is not the top variant"},
		{"name", func(p *apigen.PlaySession) { p.Video.Variants[1].Name = "v" }, `variant 1 named "v"`},
		{"odd", func(p *apigen.PlaySession) { p.Video.Variants[2].Width = 853 }, "not even"},
		{"rate", func(p *apigen.PlaySession) { p.Video.Variants[1].MaxBitRate = 1 }, "variant v1 bit rate"},
		{"main", func(p *apigen.PlaySession) { p.Video.Variants[1].Codecs = "avc1.4D401F" }, "not H.264 High"},
		{"order", func(p *apigen.PlaySession) { p.Video.Variants[2].Width, p.Video.Variants[2].Height = 1280, 720 }, "v2 is not smaller than v1"},
	} {
		p := transcodedSession()
		c.edit(p)
		if probs := strings.Join(videoDeliveryProblems(p), "\n"); !strings.Contains(probs, c.want) {
			t.Errorf("%s: want %q in:\n%s", c.name, c.want, probs)
		}
	}
}

func TestTranscodedVariantChecks(t *testing.T) {
	ps := transcodedSession()
	attrs := func(codecs, res string) map[string]string {
		return map[string]string{"BANDWIDTH": "1", "CODECS": codecs + ",mp4a.40.2", "RESOLUTION": res, "FRAME-RATE": "24.000", "VIDEO-RANGE": "SDR", "AUDIO": "aud"}
	}
	groups := map[string]bool{"aud": true}
	good := hlsVariant{URI: "v1/media.m3u8", Attrs: attrs("avc1.64001F", "1280x720")}
	if probs := variantProblems(good, ps, groups); len(probs) != 0 {
		t.Errorf("good variant: %v", probs)
	}
	for _, c := range []struct {
		v    hlsVariant
		want string
	}{
		{hlsVariant{URI: "v/media.m3u8", Attrs: attrs("avc1.640028", "1920x1080")}, "plays none of the session's variants"},
		{hlsVariant{URI: "v1/media.m3u8", Attrs: attrs("avc1.640028", "1280x720")}, "does not name the variant's avc1.64001F"},
		{hlsVariant{URI: "v1/media.m3u8", Attrs: attrs("avc1.64001F", "1920x1080")}, "RESOLUTION 1920x1080, the session's video is 1280x720"},
	} {
		if probs := strings.Join(variantProblems(c.v, ps, groups), "\n"); !strings.Contains(probs, c.want) {
			t.Errorf("want %q in:\n%s", c.want, probs)
		}
	}

	master := func(order ...string) *hlsMaster {
		m := &hlsMaster{}
		for _, n := range order {
			m.Variants = append(m.Variants, hlsVariant{URI: n + "/media.m3u8"})
		}
		return m
	}
	if probs := variantOrderProblems(master("v1", "v0", "v2"), ps); len(probs) != 0 {
		t.Errorf("good order: %v", probs)
	}
	if probs := variantOrderProblems(master("v0", "v1", "v2"), ps); len(probs) == 0 {
		t.Error("1080p first was accepted")
	}
	// A ladder whose top is at most 720 lines is listed highest first.
	ps.Video.Variants = ps.Video.Variants[1:]
	ps.Video.Variants[0].Name, ps.Video.Variants[1].Name = "v0", "v1"
	if probs := variantOrderProblems(master("v0", "v1"), ps); len(probs) != 0 {
		t.Errorf("720p top: %v", probs)
	}
}

func TestLimitCapabilities(t *testing.T) {
	c, _ := capabilities("appletv-hd")
	if err := limitCapabilities(&c, 3_000_000, 720); err != nil {
		t.Fatal(err)
	}
	if *c.MaxVideoBitRate != 3_000_000 || c.MaxHeight != 720 || c.MaxWidth != 1920 {
		t.Errorf("lowered: rate %d, %dx%d", *c.MaxVideoBitRate, c.MaxWidth, c.MaxHeight)
	}
	// Limits are only ever lowered.
	if err := limitCapabilities(&c, 50_000_000, 2160); err != nil {
		t.Fatal(err)
	}
	if *c.MaxVideoBitRate != 3_000_000 || c.MaxHeight != 720 {
		t.Errorf("raised: rate %d, height %d", *c.MaxVideoBitRate, c.MaxHeight)
	}
	c, _ = capabilities("appletv-4k")
	if err := limitCapabilities(&c, 5_000_000, 0); err != nil || c.MaxVideoBitRate == nil || *c.MaxVideoBitRate != 5_000_000 || c.MaxHeight != 2160 {
		t.Errorf("no cap before: %v %v %d", err, c.MaxVideoBitRate, c.MaxHeight)
	}
	if err := limitCapabilities(&c, -1, 0); err == nil {
		t.Error("negative limit accepted")
	}
	if deviceProfiles["appletv-4k"].MaxVideoBitRate != nil {
		t.Error("limiting a copy changed the profile")
	}
	h, ok := capabilities("h264-1080")
	if !ok || len(h.VideoCodecs) != 1 || h.VideoCodecs[0] != apigen.H264 || h.MaxHeight != 1080 || len(*h.Hdr) != 1 {
		t.Errorf("h264-1080 profile: %+v", h)
	}
}

func TestPlaySessionOutputShowsVariants(t *testing.T) {
	var out bytes.Buffer
	c := &cmdCtx{env: Env{Stdout: &out}}
	c.playSession(transcodedSession())
	for _, want := range []string{"video delivery:", "transcode", "video encoder:", "software", "transcoded from:", "av1 1920x1080", "== Variants", "v1", "1280x720", "4000000", "5000000", "avc1.64001F"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("missing %q in:\n%s", want, out.String())
		}
	}
}
