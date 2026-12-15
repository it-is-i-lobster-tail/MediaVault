package playback

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// rungs renders a ladder as "WxH@rate/max codecs" per variant.
func rungs(vs []VideoVariant) string {
	var out []string
	for i, v := range vs {
		if v.Name != VariantRendition(i) {
			return fmt.Sprintf("variant %d named %q", i, v.Name)
		}
		out = append(out, fmt.Sprintf("%dx%d@%d/%d %s", v.Width, v.Height, v.BitRate, v.MaxBitRate, v.Codecs))
	}
	return strings.Join(out, " ")
}

func h264Only() Capabilities {
	return Capabilities{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, MaxAudioChannels: 2}
}

// TestTranscodeDecisions covers every copy refusal that now transcodes and
// every case that still answers 422.
func TestTranscodeDecisions(t *testing.T) {
	interlaced := h264()
	interlaced.Interlaced = true
	twelve := h264()
	twelve.BitDepth = 12
	av1 := h264()
	av1.Codec, av1.Profile = "av1", "Main"
	vp9 := h264()
	vp9.Codec = "vp9"
	mpeg2 := h264()
	mpeg2.Codec, mpeg2.Profile = "mpeg2video", "Main"
	uhd := h264()
	uhd.Width, uhd.Height = 3840, 2160
	sdrHEVC10 := hevc("hev1")
	sdrHEVC10.HDR = "sdr"
	hdrHEVC := hevc("hvc1")
	hlgHEVC := hevc("hvc1")
	hlgHEVC.HDR = "hlg"
	plusHEVC := hevc("hvc1")
	plusHEVC.HDR = "hdr10plus"
	dv5 := dv(5, 0)
	dv81 := dv(8, 1)
	dv82 := dv(8, 2)
	realvideo := h264()
	realvideo.Codec = "rv40"
	sizeless := av1
	sizeless.Width, sizeless.Height = 0, 0
	capped := func(br int64) Capabilities { c := phone(); c.MaxVideoBitRate = br; return c }
	noDur := func(p *worker.ProbeResult) *worker.ProbeResult { p.DurationMS = 0; return p }

	cases := []struct {
		name   string
		probe  *worker.ProbeResult
		caps   Capabilities
		opts   Options
		reason string // the 422 reason; "" means a transcode
		source string // source codec of a transcode
		deint  bool
		top    string // "WxH" of the top rung
	}{
		// Each refusal that transcodes.
		{"codec not accepted (av1)", probeOf("mkv", []worker.VideoStream{av1}, aac2(1)), appleTV(), Options{}, "", "av1", false, "1920x1080"},
		{"codec not accepted (vp9)", probeOf("webm", []worker.VideoStream{vp9}, aac2(1)), appleTV(), Options{}, "", "vp9", false, "1920x1080"},
		{"codec not accepted (mpeg2)", probeOf("mpegts", []worker.VideoStream{mpeg2}, aac2(1)), appleTV(), Options{}, "", "mpeg2video", false, "1920x1080"},
		{"hevc on an h264-only client", probeOf("mkv", []worker.VideoStream{sdrHEVC10}, aac2(1)), h264Only(), Options{}, "", "hevc", false, "1920x1080"},
		{"larger than the client", probeOf("mp4", []worker.VideoStream{uhd}, aac2(1)), phone(), Options{}, "", "h264", false, "1920x1080"},
		{"interlaced", probeOf("mkv", []worker.VideoStream{interlaced}, aac2(1)), appleTV(), Options{}, "", "h264", true, "1920x1080"},
		{"12-bit sdr", probeOf("mkv", []worker.VideoStream{twelve}, aac2(1)), appleTV(), Options{}, "", "h264", false, "1920x1080"},
		{"over max_video_bit_rate", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1)), capped(4_500_000), Options{}, "", "h264", false, "1280x720"},
		{"dolby vision with an sdr base", probeOf("mkv", []worker.VideoStream{dv82}, aac2(1)), h264Only(), Options{}, "", "hevc", false, "1920x1080"},
		{"prefer hls transcodes too", probeOf("mkv", []worker.VideoStream{av1}, aac2(1)), appleTV(), Options{Prefer: PreferHLS}, "", "av1", false, "1920x1080"},

		// Still 422.
		{"no h264 on the client", probeOf("mkv", []worker.VideoStream{av1}, aac2(1)), Capabilities{VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"}}, Options{}, ReasonVideoCodec, "", false, ""},
		{"hdr10 the client cannot take", probeOf("mkv", []worker.VideoStream{hdrHEVC}, aac2(1)), h264Only(), Options{}, ReasonHDR, "", false, ""},
		{"hdr10 too large for the client", probeOf("mkv", []worker.VideoStream{hdrHEVC}, aac2(1)), phone(), Options{}, ReasonHDR, "", false, ""},
		{"hlg the client cannot take", probeOf("mkv", []worker.VideoStream{hlgHEVC}, aac2(1)), h264Only(), Options{}, ReasonHDR, "", false, ""},
		{"hdr10+ the client cannot take", probeOf("mkv", []worker.VideoStream{plusHEVC}, aac2(1)), h264Only(), Options{}, ReasonHDR, "", false, ""},
		{"dolby vision 5", probeOf("mkv", []worker.VideoStream{dv5}, aac2(1)), h264Only(), Options{}, ReasonHDR, "", false, ""},
		{"dolby vision with an hdr10 base", probeOf("mkv", []worker.VideoStream{dv81}, aac2(1)), h264Only(), Options{}, ReasonHDR, "", false, ""},
		{"unknown duration", noDur(probeOf("mkv", []worker.VideoStream{av1}, aac2(1))), appleTV(), Options{}, ReasonVideoCodec, "", false, ""},
		{"codec outside the decodable table", probeOf("rm", []worker.VideoStream{realvideo}, aac2(1)), appleTV(), Options{}, ReasonVideoCodec, "", false, ""},
		{"no picture size", probeOf("mkv", []worker.VideoStream{sizeless}, aac2(1)), appleTV(), Options{}, ReasonVideoCodec, "", false, ""},
		{"bit rate cap under 200 kb/s", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1)), capped(199_999), Options{}, ReasonVideoBitRate, "", false, ""},
		{"prefer direct does not transcode", probeOf("mkv", []worker.VideoStream{av1}, aac2(1)), appleTV(), Options{Prefer: PreferDirect}, ReasonVideoCodec, "", false, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := Decide(c.probe, c.caps, c.opts)
			if c.reason != "" {
				var ue *UnsupportedError
				if !errors.As(err, &ue) || ue.Reason != c.reason {
					t.Fatalf("err = %v, want unsupported %s", err, c.reason)
				}
				return
			}
			if err != nil {
				t.Fatalf("Decide: %v", err)
			}
			v := p.Video
			if p.Mode != ModeHLS || !p.Transcoded() || len(p.Variants) == 0 {
				t.Fatalf("mode %s delivery %q variants %d, want an HLS transcode", p.Mode, v.Delivery, len(p.Variants))
			}
			top := p.Variants[0]
			if got := fmt.Sprintf("%dx%d", v.Width, v.Height); got != c.top || got != fmt.Sprintf("%dx%d", top.Width, top.Height) {
				t.Errorf("video %s, top rung %dx%d, want %s", got, top.Width, top.Height, c.top)
			}
			if v.Codec != "h264" || v.Profile != "High" || v.BitDepth != 8 || v.HDR != "sdr" || v.VideoRange != "SDR" ||
				v.TagHVC1 || v.SupplementalCodecs != "" || v.Codecs != top.Codecs || v.BitRate != top.BitRate || v.FrameRate != top.FrameRate {
				t.Errorf("video plan %+v does not describe the top rung %+v as H.264 High SDR", v, top)
			}
			src := pickVideo(c.probe.Video)
			if v.SourceCodec != c.source || v.SourceWidth != src.Width || v.SourceHeight != src.Height || v.Deinterlace != c.deint {
				t.Errorf("source %s %dx%d deinterlace %v, want %s %dx%d %v", v.SourceCodec, v.SourceWidth, v.SourceHeight, v.Deinterlace,
					c.source, src.Width, src.Height, c.deint)
			}
			if p.Audio[0].Delivery != DeliveryCopy {
				t.Errorf("audio %s, want copy", p.Audio[0].Delivery)
			}
		})
	}
}

// TestCopyPlansUnchanged checks a copy keeps rendition v, has no variants
// and records its delivery and source.
func TestCopyPlansUnchanged(t *testing.T) {
	for _, prefer := range []string{PreferAuto, PreferHLS} {
		p, err := Decide(probeOf("mkv", []worker.VideoStream{h264()}, aac2(1)), appleTV(), Options{Prefer: prefer})
		if err != nil {
			t.Fatal(err)
		}
		if p.Transcoded() || len(p.Variants) != 0 || p.Video.Delivery != DeliveryCopy || p.Video.SourceCodec != "h264" ||
			p.Video.SourceWidth != 1920 || p.Video.SourceHeight != 1080 || p.Video.Codecs != "avc1.640028" {
			t.Fatalf("%s: copy plan %+v variants %v", prefer, p.Video, p.Variants)
		}
		if _, err := mediaRendition(p, VideoRendition); err != nil {
			t.Fatalf("copy plan refuses v: %v", err)
		}
		if _, err := mediaRendition(p, "v0"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("copy plan serves v0: %v", err)
		}
	}
}

func TestLadder(t *testing.T) {
	src := func(w, h int, fps float64, dar string, rot int) worker.VideoStream {
		return worker.VideoStream{Codec: "av1", Width: w, Height: h, FrameRate: fps, DisplayAspect: dar, Rotation: rot, BitDepth: 8}
	}
	anyCaps := Capabilities{VideoCodecs: []string{"h264"}}
	limit := func(w, h int, br int64) Capabilities {
		return Capabilities{VideoCodecs: []string{"h264"}, MaxWidth: w, MaxHeight: h, MaxVideoBitRate: br}
	}
	full1080 := "1920x1080@8000000/10000000 avc1.640028 1280x720@4000000/5000000 avc1.64001F " +
		"854x480@1800000/2250000 avc1.64001E 640x360@800000/1000000 avc1.64001E"
	cases := []struct {
		name string
		v    worker.VideoStream
		caps Capabilities
		want string
	}{
		{"2160p", src(3840, 2160, 23.976, "16:9", 0), anyCaps, full1080},
		{"1080p", src(1920, 1080, 23.976, "16:9", 0), anyCaps, full1080},
		{"1080p60", src(1920, 1080, 60, "", 0), anyCaps,
			"1920x1080@8000000/10000000 avc1.64002A 1280x720@4000000/5000000 avc1.640020 854x480@1800000/2250000 avc1.64001F 640x360@800000/1000000 avc1.64001F"},
		{"720p", src(1280, 720, 25, "16:9", 0), anyCaps,
			"1280x720@4000000/5000000 avc1.64001F 854x480@1800000/2250000 avc1.64001E 640x360@800000/1000000 avc1.64001E"},
		// PAL 16:9: the display picture is 1024x576, a height between the
		// table rows, its rate interpolated by pixel count.
		{"576p anamorphic", src(720, 576, 25, "16:9", 0), anyCaps,
			"1024x576@2574400/3218000 avc1.64001F 854x480@1800000/2250000 avc1.64001E 640x360@800000/1000000 avc1.64001E"},
		// NTSC 4:3: 720x480 stored, 640x480 shown.
		{"480p anamorphic", src(720, 480, 29.97, "4:3", 0), anyCaps,
			"640x480@1800000/2250000 avc1.64001E 480x360@800000/1000000 avc1.64001E"},
		{"1440x1080 anamorphic", src(1440, 1080, 24, "16:9", 0), anyCaps, full1080},
		{"odd-sized", src(1279, 719, 30, "", 0), anyCaps,
			"1278x718@3978031/4972538 avc1.64001F 854x480@1800000/2250000 avc1.64001F 640x360@800000/1000000 avc1.64001E"},
		{"tiny source", src(320, 240, 30, "", 0), anyCaps, "320x240@400000/500000 avc1.64001E"},
		{"portrait", src(1080, 1920, 30, "9:16", 0), anyCaps,
			"1080x1920@8000000/10000000 avc1.640028 720x1280@4000000/5000000 avc1.64001F 480x854@1800000/2250000 avc1.64001F 360x640@800000/1000000 avc1.64001E"},
		{"rotated phone video", src(1920, 1080, 30, "16:9", 90), anyCaps,
			"1080x1920@8000000/10000000 avc1.640028 720x1280@4000000/5000000 avc1.64001F 480x854@1800000/2250000 avc1.64001F 360x640@800000/1000000 avc1.64001E"},
		{"broken aspect tag ignored", src(1920, 1080, 24, "1000:1", 0), anyCaps, full1080},

		{"max size trims", src(1920, 1080, 24, "16:9", 0), limit(1280, 720, 0),
			"1280x720@4000000/5000000 avc1.64001F 854x480@1800000/2250000 avc1.64001E 640x360@800000/1000000 avc1.64001E"},
		{"max size fits portrait turned", src(1080, 1920, 30, "", 0), limit(1920, 1080, 0),
			"1080x1920@8000000/10000000 avc1.640028 720x1280@4000000/5000000 avc1.64001F 480x854@1800000/2250000 avc1.64001F 360x640@800000/1000000 avc1.64001E"},
		{"max bit rate trims", src(1920, 1080, 24, "", 0), limit(0, 0, 3_000_000),
			"854x480@1800000/2250000 avc1.64001E 640x360@800000/1000000 avc1.64001E"},
		{"max bit rate at a rung keeps it", src(1920, 1080, 24, "", 0), limit(0, 0, 4_000_000),
			"1280x720@4000000/5000000 avc1.64001F 854x480@1800000/2250000 avc1.64001E 640x360@800000/1000000 avc1.64001E"},
		{"fallback at the bit rate cap", src(1920, 1080, 24, "", 0), limit(0, 0, 500_000), "640x360@500000/625000 avc1.64001E"},
		{"fallback at exactly 200 kb/s", src(1920, 1080, 24, "", 0), limit(0, 0, 200_000), "640x360@200000/250000 avc1.64001E"},
		{"fallback for a small source", src(400, 300, 24, "", 0), limit(0, 0, 300_000), "400x300@300000/375000 avc1.64001E"},
		{"fallback shrunk to the size limits", src(1920, 1080, 24, "", 0), limit(320, 240, 0), "320x180@400000/500000 avc1.64001E"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			vs, err := ladder(c.v, c.caps.normalized())
			if err != nil {
				t.Fatal(err)
			}
			if got := rungs(vs); got != c.want {
				t.Fatalf("ladder\n got %s\nwant %s", got, c.want)
			}
			for _, v := range vs {
				if v.Width%2 != 0 || v.Height%2 != 0 || !workerFits(v.Width, v.Height) {
					t.Errorf("rung %dx%d is not even or not within the worker's bounds", v.Width, v.Height)
				}
				if min(v.Width, v.Height) > min(c.v.Width, c.v.Height) && c.v.DisplayAspect == "" {
					t.Errorf("rung %dx%d upscales %dx%d", v.Width, v.Height, c.v.Width, c.v.Height)
				}
				if v.FrameRate != c.v.FrameRate {
					t.Errorf("rung frame rate %v, want the source's %v", v.FrameRate, c.v.FrameRate)
				}
			}
		})
	}
	if _, err := ladder(src(1920, 1080, 24, "", 0), limit(0, 0, 199_999).normalized()); err == nil {
		t.Fatal("a cap under 200 kb/s was transcoded for")
	}
}

func TestAVCLevel(t *testing.T) {
	cases := []struct {
		w, h int
		fps  float64
		rate int64 // target; peak is 1.25 times it
		want int
	}{
		{1920, 1080, 30, 8e6, 0x28}, {1920, 1080, 29.97, 8e6, 0x28}, {1920, 1080, 23.976, 8e6, 0x28},
		{1920, 1080, 50, 8e6, 0x2A}, {1920, 1080, 60, 8e6, 0x2A}, {1920, 1080, 0, 8e6, 0x2A}, // unknown counts as 60
		{1080, 1920, 30, 8e6, 0x28},
		{1280, 720, 30, 4e6, 0x1F}, {1280, 720, 60, 4e6, 0x20},
		{854, 480, 24, 1.8e6, 0x1E}, {854, 480, 30, 1.8e6, 0x1F}, {720, 480, 30, 1.8e6, 0x1E}, {640, 360, 30, 8e5, 0x1E}, {640, 360, 60, 8e5, 0x1F},
		{320, 180, 24, 4e5, 0x1E}, // nothing below 3.0
		{2560, 1440, 30, 8e6, 0x32}, {4096, 2304, 30, 8e6, 0x34}, {4096, 2304, 120, 8e6, 0x3D},
		// The rate control decides when it is above the size's level:
		// 3.1 allows a 17.5 Mb/s peak and a 17.5 Mb buffer (High profile);
		// the buffer is twice the target.
		{1280, 720, 30, 8.75e6, 0x1F}, {1280, 720, 30, 9e6, 0x20},
		// 4.0 allows 25 Mb/s and a 31.25 Mb buffer; 4.1 then holds it.
		{1920, 1080, 24, 16e6, 0x29},
	}
	for _, c := range cases {
		if got := avcLevel(c.w, c.h, c.fps, c.rate+c.rate/4, c.rate); got != c.want {
			t.Errorf("avcLevel(%d, %d, %v, rate %d) = %#x, want %#x", c.w, c.h, c.fps, c.rate, got, c.want)
		}
	}
}

// TestSegmentPeakRate: BANDWIDTH's video share is the VBV bound on the
// shortest planned segment (at most 6 s), the peak rate plus the 2 s buffer
// spread over that segment.
func TestSegmentPeakRate(t *testing.T) {
	for rate, want := range map[int64]int64{8e6: 12_666_666, 4e6: 6_333_333, 1.8e6: 2_850_000, 8e5: 1_266_666} {
		v := newVariant(0, 640, 360, rate, 24)
		if got := v.segmentPeakRate(TargetSegmentMs); got != want {
			t.Errorf("%d b/s rung: peak %d, want %d", rate, got, want)
		}
	}
	// The shortest segment of the plan: a full one, the tail (3 s at
	// least) or the whole of a short video, never under a second.
	for end, want := range map[int64]int64{600_000: 6000, 602_999: 6000, 603_000: 3000, 604_500: 4500, 9000: 3000, 8999: 6000, 6000: 6000, 4000: 4000, 1500: 1500, 999: 1000, 1: 1000} {
		p := Plan{DurationMs: end, Video: VideoPlan{Delivery: DeliveryTranscode, EndMs: end}}
		if got := p.shortestSegmentMs(); got != want {
			t.Errorf("end %d: shortest segment %d ms, want %d", end, got, want)
		}
	}
	// A 4 s video at 4 Mb/s: 5 Mb/s peak plus an 8 Mb buffer over 4 s.
	v := newVariant(0, 1280, 720, 4e6, 24)
	if got := v.segmentPeakRate(4000); got != 7_000_000 {
		t.Errorf("4 s segment: %d", got)
	}
	// The multivariant playlist uses it.
	for end, want := range map[int64]string{4000: "BANDWIDTH=7000000,", 603_000: "BANDWIDTH=7666666,", 600_000: "BANDWIDTH=6333333,"} {
		p := Plan{Mode: ModeHLS, DurationMs: end, Video: VideoPlan{Delivery: DeliveryTranscode, EndMs: end}, Variants: []VideoVariant{v}}
		if got := string(MasterPlaylist(p)); !strings.Contains(got, want) {
			t.Errorf("end %d: want %s in\n%s", end, want, got)
		}
	}
}

func TestFixedSegments(t *testing.T) {
	cases := []struct {
		dur    int64
		n      int
		last   int64
		target int64
	}{
		{600_000, 100, 6000, 6},
		{600_999, 100, 6999, 7}, // a 999 ms tail is folded in
		{602_999, 100, 8999, 9}, // so is a 2999 ms tail
		{603_000, 101, 3000, 6}, // a 3 s tail is its own segment
		{9000, 2, 3000, 6},
		{8999, 1, 8999, 9},
		{-1, 0, 0, 0},
		{6000, 1, 6000, 6},
		{5000, 1, 5000, 5},
		{500, 1, 500, 1},
		{6500, 1, 6500, 7},
	}
	for _, c := range cases {
		s, err := FixedSegments(c.dur)
		if c.n == 0 {
			if !errors.Is(err, ErrUnsupported) {
				t.Errorf("FixedSegments(%d): %v, want unsupported", c.dur, err)
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if s.Len() != c.n || s.SegmentDurationMs(s.Len()-1) != c.last || s.TargetDuration() != c.target || s.DurationMs != c.dur {
			t.Errorf("FixedSegments(%d): %d segments, last %d ms, target %d; want %d, %d, %d", c.dur, s.Len(),
				s.SegmentDurationMs(s.Len()-1), s.TargetDuration(), c.n, c.last, c.target)
		}
		for i, st := range s.StartsMS {
			if st != int64(i)*TargetSegmentMs {
				t.Fatalf("FixedSegments(%d): start %d is %d", c.dur, i, st)
			}
		}
	}
	if _, err := FixedSegments(0); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("unknown duration: %v", err)
	}
	s, err := FixedSegments(27_527)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "media_transcode.m3u8", MediaPlaylist(s))
}

// transcodePlan is an AV1 film for an H.264 client, with two audio codecs
// and subtitles.
func transcodePlan(t *testing.T, caps Capabilities) Plan {
	t.Helper()
	v := h264()
	v.Codec, v.Profile = "av1", "Main"
	probe := &worker.ProbeResult{
		Container: "mkv", DurationMS: 5_400_250, Video: []worker.VideoStream{v},
		Audio: []worker.AudioStream{
			{Index: 1, Codec: "aac", Profile: "LC", Channels: 2, Language: "eng", Default: true, BitRate: 160_000},
			{Index: 2, Codec: "ac3", Channels: 6, Language: "fra", BitRate: 448_000},
		},
		Subtitles: []worker.SubtitleStream{{Index: 3, Codec: "subrip", Text: true, Language: "eng"}},
	}
	p, err := Decide(probe, caps, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Transcoded() {
		t.Fatal("not transcoded")
	}
	p.Subtitles = SubtitleTracks(probe, nil)
	return p
}

func TestTranscodeMasterPlaylistGolden(t *testing.T) {
	// Four rungs: 720p is listed first, then 1080p, 480p, 360p.
	four := transcodePlan(t, appleTV())
	golden(t, "master_transcode.m3u8", MasterPlaylist(four))
	// Three rungs (1080p cut by the bit rate cap): the top rung is 720p
	// and stays first.
	three := transcodePlan(t, func() Capabilities { c := appleTV(); c.MaxVideoBitRate = 5_000_000; return c }())
	if len(three.Variants) != 3 {
		t.Fatalf("%d variants, want 3", len(three.Variants))
	}
	golden(t, "master_transcode3.m3u8", MasterPlaylist(three))
	// One rung, the fallback.
	one := transcodePlan(t, func() Capabilities { c := appleTV(); c.MaxVideoBitRate = 600_000; return c }())
	if len(one.Variants) != 1 {
		t.Fatalf("%d variants, want 1", len(one.Variants))
	}
	golden(t, "master_transcode1.m3u8", MasterPlaylist(one))

	b := string(MasterPlaylist(four))
	order := []string{"v1/media.m3u8", "v0/media.m3u8", "v2/media.m3u8", "v3/media.m3u8"}
	last := -1
	for _, u := range order {
		i := strings.Index(b, "\n"+u+"\n")
		if i < last {
			t.Fatalf("%s out of order in\n%s", u, b)
		}
		last = i
	}
	if strings.Contains(b, "\nv/media.m3u8") {
		t.Fatal("transcoded master lists the copy rendition")
	}
}

func TestVariantOrder(t *testing.T) {
	mk := func(sizes ...[2]int) []VideoVariant {
		var out []VideoVariant
		for i, s := range sizes {
			out = append(out, VideoVariant{Name: VariantRendition(i), Width: s[0], Height: s[1]})
		}
		return out
	}
	names := func(vs []VideoVariant) string {
		var out []string
		for _, v := range vs {
			out = append(out, v.Name)
		}
		return strings.Join(out, ",")
	}
	cases := []struct {
		vs   []VideoVariant
		want string
	}{
		{mk([2]int{1920, 1080}, [2]int{1280, 720}, [2]int{854, 480}), "v1,v0,v2"},
		{mk([2]int{1280, 720}, [2]int{854, 480}), "v0,v1"},
		{mk([2]int{1920, 1080}), "v0"},
		{mk([2]int{1080, 1920}, [2]int{720, 1280}), "v1,v0"}, // portrait: lines are the shorter side
		{mk([2]int{1920, 1080}, [2]int{1278, 718}, [2]int{854, 480}), "v1,v0,v2"},
		{mk([2]int{1920, 1080}, [2]int{1600, 900}), "v0,v1"}, // none at 720 or below
	}
	for _, c := range cases {
		if got := names(variantOrder(c.vs)); got != c.want {
			t.Errorf("order %s, want %s", got, c.want)
		}
	}
}

// TestRenditionNames: v only for copy plans, v<n> only for rungs of
// transcode plans; anything else is the uniform not found.
func TestRenditionNames(t *testing.T) {
	tp := transcodePlan(t, appleTV())
	tp.Mode = ModeHLS
	tp.Jobs = map[string]string{"a1": "j", "a2": "j"}
	for _, v := range tp.Variants {
		tp.Jobs[v.Name] = "j"
	}
	for _, r := range []string{"v0", "v1", "v2", "v3", "a1"} {
		if _, err := mediaRendition(tp, r); err != nil {
			t.Errorf("transcode plan refuses %s: %v", r, err)
		}
	}
	for _, r := range []string{"v", "v4", "v00", "v01", "v-1", "v+1", "v 1", "V0", "v0 ", "v1x", "v9999999999999999999", ""} {
		if _, err := mediaRendition(tp, r); !errors.Is(err, ErrNotFound) {
			t.Errorf("transcode plan serves %q: %v", r, err)
		}
	}
	delete(tp.Jobs, "v2")
	if _, err := mediaRendition(tp, "v2"); !errors.Is(err, ErrNotFound) {
		t.Errorf("rung without a job served: %v", err)
	}
}

// TestPhase2PlanReadsAsCopy loads a plan stored before transcoding existed
// (no delivery, no variants) and checks it behaves as a copy.
func TestPhase2PlanReadsAsCopy(t *testing.T) {
	const old = `{"mode":"hls","container":"mkv","duration_ms":600000,` +
		`"video":{"stream":0,"codec":"hevc","profile":"Main 10","width":3840,"height":2160,"frame_rate":24,"bit_depth":10,` +
		`"hdr":"hdr10","video_range":"PQ","bit_rate":18000000,"codecs":"hvc1.2.4.L150.B0","tag_hvc1":true},` +
		`"audio":[{"stream":1,"codec":"ac3","profile":"","channels":6,"language":"en","title":"","default":true,"selected":true,` +
		`"delivery":"copy","out_codec":"ac3","out_channels":6,"bit_rate":640000,"codecs":"ac-3","name":"en"}],` +
		`"selected_audio":1,"subtitles":[],"jobs":{"v":"11111111-1111-4111-8111-111111111111","a1":"22222222-2222-4222-8222-222222222222"},` +
		`"part":{"index":0,"count":1,"offset_ms":0,"item_duration_ms":600000}}`
	var p Plan
	if err := json.Unmarshal([]byte(old), &p); err != nil {
		t.Fatal(err)
	}
	if p.Transcoded() || len(p.Variants) != 0 {
		t.Fatal("old plan reads as a transcode")
	}
	if _, err := mediaRendition(p, VideoRendition); err != nil {
		t.Fatalf("old plan refuses v: %v", err)
	}
	if _, err := mediaRendition(p, "v0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("old plan serves v0: %v", err)
	}
	b := string(MasterPlaylist(p))
	if !strings.HasSuffix(b, "\nv/media.m3u8\n") || strings.Count(b, "#EXT-X-STREAM-INF") != 1 {
		t.Fatalf("old plan master:\n%s", b)
	}
	// Re-encoding the plan adds nothing it did not have.
	out, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"delivery":"transcode"`, `"variants"`, `"source_codec"`} {
		if strings.Contains(string(out), k) {
			t.Errorf("re-encoded old plan has %s", k)
		}
	}
	if !slices.Equal(jobIDsSorted(p), []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"}) {
		t.Errorf("job ids %v", jobIDsSorted(p))
	}
}

func jobIDsSorted(p Plan) []string {
	ids := jobIDs(p)
	slices.Sort(ids)
	return ids
}

// TestTranscodePlanEndsWithTheVideo: the fixed plan ends where the video
// stream does when the probe knows it, not at the container's duration
// (which may include a start offset or audio longer than the video), so no
// planned segment is left without frames.
func TestTranscodePlanEndsWithTheVideo(t *testing.T) {
	av1 := h264()
	av1.Codec = "av1"
	for _, c := range []struct {
		name        string
		start       *int64
		dur, file   int64
		end, nSeg   int64
		lastSegment int64
	}{
		{"video shorter than the file", ptrTo(int64(0)), 15_000, 20_000, 15_000, 3, 3_000},
		{"a short tail folds in", ptrTo(int64(0)), 13_000, 20_000, 13_000, 2, 7_000},
		{"video starting late", ptrTo(int64(500)), 12_400, 13_100, 12_900, 2, 6_900},
		{"no stream times", nil, 0, 20_000, 20_000, 3, 8_000},
		{"stream end past the file", ptrTo(int64(0)), 21_000, 20_000, 20_000, 3, 8_000},
	} {
		t.Run(c.name, func(t *testing.T) {
			v := av1
			v.StartMS, v.DurationMS = c.start, c.dur
			p := probeOf("mkv", []worker.VideoStream{v}, aac2(1))
			p.DurationMS = c.file
			plan, err := Decide(p, appleTV(), Options{})
			if err != nil || !plan.Transcoded() {
				t.Fatalf("plan %+v, %v", plan.Video, err)
			}
			if plan.Video.EndMs != c.end || plan.DurationMs != c.file {
				t.Errorf("end %d, duration %d; want %d, %d", plan.Video.EndMs, plan.DurationMs, c.end, c.file)
			}
			seg, err := FixedSegments(plan.transcodeEndMs())
			if err != nil || int64(seg.Len()) != c.nSeg || seg.SegmentDurationMs(seg.Len()-1) != c.lastSegment {
				t.Errorf("segments %+v (%v); want %d, the last %d ms", seg, err, c.nSeg, c.lastSegment)
			}
		})
	}
	// A plan stored before end_ms existed ends at the file's duration.
	if got := (Plan{DurationMs: 9_000, Video: VideoPlan{Delivery: DeliveryTranscode}}).transcodeEndMs(); got != 9_000 {
		t.Errorf("old plan ends at %d", got)
	}
}

func ptrTo[T any](v T) *T { return &v }
