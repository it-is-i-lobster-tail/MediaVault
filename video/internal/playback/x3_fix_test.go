package playback

import (
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func x3Reason(err error) string {
	var ue *UnsupportedError
	if errors.As(err, &ue) {
		return ue.Reason
	}
	return ""
}

// TestX3SizeLimitNothingFits: a client limit no picture the worker can make
// fits is a 422 with the resolution reason, not a rung over the limit.
func TestX3SizeLimitNothingFits(t *testing.T) {
	av1 := h264()
	av1.Codec = "av1"
	for _, c := range []struct{ w, h int }{{1, 1}, {0, 1}, {1, 0}, {1, 1080}, {1920, 1}} {
		_, err := Decide(probeOf("mkv", []worker.VideoStream{av1}, aac2(1)), x3Caps(c.w, c.h, 0), Options{})
		if x3Reason(err) != ReasonResolution {
			t.Errorf("limit %dx%d: %v, want the resolution reason", c.w, c.h, err)
		}
	}
	// An extreme shape whose short side would shrink under a pixel.
	wide := av1
	wide.Width, wide.Height = 4000, 360
	if _, err := Decide(probeOf("mkv", []worker.VideoStream{wide}, aac2(1)), x3Caps(4, 4, 0), Options{}); x3Reason(err) != ReasonResolution {
		t.Errorf("4000x360 into 4x4: %v", err)
	}
	// The smallest that fits does.
	p, err := Decide(probeOf("mkv", []worker.VideoStream{av1}, aac2(1)), x3Caps(4, 4, 0), Options{})
	if err != nil || p.Variants[0].Width > 4 || p.Variants[0].Height > 4 {
		t.Errorf("4x4: %v %+v", err, p.Variants)
	}
}

// TestX3HDRFirst: HDR video that cannot be copied is refused for HDR even
// when its bit rate or size is also over the client's limits; the fallback
// rung's rate is the lower of the ladder's and the cap.
func TestX3HDRFirst(t *testing.T) {
	sdrOnly := Capabilities{VideoCodecs: []string{"h264", "hevc"}, AudioCodecs: []string{"aac"}, MaxAudioChannels: 2, MaxVideoBitRate: 1_000_000, MaxWidth: 1280, MaxHeight: 720}
	for _, hdr := range []string{worker.HDR10, worker.HDR10Plus, worker.HDRHLG} {
		v := hevc("hvc1")
		v.HDR = hdr
		_, err := Decide(probeOf("mkv", []worker.VideoStream{v}, aac2(1)), sdrOnly, Options{})
		if x3Reason(err) != ReasonHDR {
			t.Errorf("%s over the rate and size: %v, want the HDR reason", hdr, err)
		}
	}
	// Also when nothing else would allow a transcode (no h264 on the client).
	hevcOnly := sdrOnly
	hevcOnly.VideoCodecs = []string{"hevc"}
	if _, err := Decide(probeOf("mkv", []worker.VideoStream{hevc("hvc1")}, aac2(1)), hevcOnly, Options{}); x3Reason(err) != ReasonHDR {
		t.Errorf("hdr10 on an hevc-only SDR client: %v, want the HDR reason", err)
	}
	av1 := h264()
	av1.Codec = "av1"
	for cap, want := range map[int64]int64{799_999: 799_999, 300_000: 300_000} {
		p, err := Decide(probeOf("mkv", []worker.VideoStream{av1}, aac2(1)), x3Caps(0, 0, cap), Options{})
		if err != nil || len(p.Variants) != 1 || p.Variants[0].BitRate != want {
			t.Errorf("cap %d: %v %+v", cap, err, p.Variants)
		}
	}
	// A tiny source's fallback keeps its own lower rate under a higher cap.
	tiny := av1
	tiny.Width, tiny.Height = 320, 180
	p, err := Decide(probeOf("mkv", []worker.VideoStream{tiny}, aac2(1)), x3Caps(0, 0, 350_000), Options{})
	if err != nil || len(p.Variants) != 1 || p.Variants[0].BitRate != 350_000 {
		t.Errorf("tiny under a cap: %v %+v", err, p.Variants)
	}
	p, err = Decide(probeOf("mkv", []worker.VideoStream{tiny}, aac2(1)), x3Caps(0, 0, 50_000_000), Options{})
	if err != nil || p.Variants[0].BitRate != ladderRate(180) {
		t.Errorf("tiny, high cap: %v %+v", err, p.Variants)
	}
}

// TestX3Chroma: H.264 and HEVC are copied (and played directly) only in
// 4:2:0; other chroma is transcoded. A probe without pix_fmt is as before.
func TestX3Chroma(t *testing.T) {
	for _, c := range []struct {
		codec, pixFmt string
		copy          bool
	}{
		{"h264", "yuv420p", true}, {"h264", "yuvj420p", true}, {"h264", "", true}, {"h264", "nv12", true},
		{"h264", "yuv422p", false}, {"h264", "yuv444p", false}, {"h264", "yuv422p10le", false}, {"h264", "gray", false},
		{"hevc", "yuv420p10le", true}, {"hevc", "p010le", true}, {"hevc", "yuv422p10le", false}, {"hevc", "yuv444p12le", false},
	} {
		v := h264()
		v.Codec, v.PixFmt = c.codec, c.pixFmt
		if c.codec == "hevc" {
			v.CodecTag, v.BitDepth = "hvc1", 10
		}
		pr := probeOf("mp4", []worker.VideoStream{v}, aac2(1))
		p, err := Decide(pr, appleTV(), Options{})
		if err != nil || p.Transcoded() == c.copy {
			t.Errorf("%s %s: %v transcoded %v, want copy %v", c.codec, c.pixFmt, err, p.Transcoded(), c.copy)
		}
		_, err = Decide(pr, appleTV(), Options{Prefer: PreferDirect})
		if c.copy != (err == nil) {
			t.Errorf("%s %s direct: %v", c.codec, c.pixFmt, err)
		}
	}
}
