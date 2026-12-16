package playback

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// ---------------------------------------------------------------- segments

// TestX3FixedSegmentsHugeDurations: a duration is data from a probe of an
// untrusted file; nothing may panic, and a plan over the cap is refused.
func TestX3FixedSegmentsHugeDurations(t *testing.T) {
	for _, d := range []int64{math.MaxInt64, math.MaxInt64 - 1, math.MaxInt64 - TargetSegmentMs + 2, math.MaxInt64 / 2, 1 << 62, 1 << 53} {
		func() {
			defer func() {
				if r := recover(); r != nil {
					t.Errorf("FixedSegments(%d) panics: %v", d, r)
				}
			}()
			if _, err := FixedSegments(d); !errors.Is(err, ErrUnsupported) {
				t.Errorf("FixedSegments(%d): %v, want an unsupported error", d, err)
			}
		}()
	}
}

// TestX3FixedSegmentsCap: the longest plan is MaxHLSSegments segments.
func TestX3FixedSegmentsCap(t *testing.T) {
	max := int64(worker.MaxHLSSegments)
	for _, c := range []struct {
		dur int64
		ok  bool
	}{
		{max * TargetSegmentMs, true},
		{max*TargetSegmentMs + 2999, true}, // the tail is folded in
		{max*TargetSegmentMs + 3000, false},
		{max*TargetSegmentMs + 1, true},
	} {
		s, err := FixedSegments(c.dur)
		if (err == nil) != c.ok {
			t.Errorf("FixedSegments(%d): %v, want ok %v", c.dur, err, c.ok)
			continue
		}
		if err == nil && s.Len() > worker.MaxHLSSegments {
			t.Errorf("FixedSegments(%d) made %d segments", c.dur, s.Len())
		}
	}
	// What the worker will take: no start past a week.
	s, err := FixedSegments(max * TargetSegmentMs)
	if err != nil {
		t.Fatal(err)
	}
	if last := s.StartsMS[s.Len()-1]; last > 7*24*3600*1000 {
		t.Errorf("last start %d ms is over a week: the worker refuses the job", last)
	}
}

// TestX3FixedSegmentsProperties sweeps durations.
func TestX3FixedSegmentsProperties(t *testing.T) {
	check := func(d int64) {
		s, err := FixedSegments(d)
		if err != nil {
			t.Fatalf("FixedSegments(%d): %v", d, err)
		}
		var sum int64
		for n := range s.StartsMS {
			if s.StartsMS[n] != int64(n)*TargetSegmentMs {
				t.Fatalf("d=%d start %d is %d", d, n, s.StartsMS[n])
			}
			l := s.SegmentDurationMs(n)
			sum += l
			if l <= 0 || l >= TargetSegmentMs+3000 {
				t.Fatalf("d=%d segment %d is %d ms long", d, n, l)
			}
			if s.Len() > 1 && l < 3000 {
				t.Fatalf("d=%d segment %d is %d ms long (under 3 s, in a plan of %d)", d, n, l, s.Len())
			}
		}
		if sum != d {
			t.Fatalf("d=%d: segments add up to %d", d, sum)
		}
		pl := string(MediaPlaylist(s))
		var total float64
		var longest float64
		for _, m := range regexp.MustCompile(`#EXTINF:([0-9.]+),`).FindAllStringSubmatch(pl, -1) {
			f, _ := strconv.ParseFloat(m[1], 64)
			total += f
			longest = max(longest, f)
		}
		if math.Abs(total*1000-float64(d)) > 0.5 {
			t.Fatalf("d=%d: EXTINF add up to %.3f s", d, total)
		}
		if td := float64(s.TargetDuration()); math.Round(longest) > td {
			t.Fatalf("d=%d: longest EXTINF %.3f rounds past TARGETDURATION %v", d, longest, td)
		}
		if !strings.HasPrefix(pl, "#EXTM3U\n") || !strings.HasSuffix(pl, "#EXT-X-ENDLIST\n") {
			t.Fatalf("d=%d: playlist not framed", d)
		}
	}
	for d := int64(1); d <= 14_000; d++ {
		check(d)
	}
	r := rand.New(rand.NewSource(3))
	for range 800 {
		check(1 + r.Int63n(3_600_000*6))
	}
}

// TestX3VideoEnd: where a transcode's plan ends.
func TestX3VideoEnd(t *testing.T) {
	p := func(i int64) *int64 { return &i }
	cases := []struct {
		name  string
		v     worker.VideoStream
		total int64
		want  int64
	}{
		{"no timing", worker.VideoStream{}, 10_000, 10_000},
		{"start without duration", worker.VideoStream{StartMS: p(500)}, 10_000, 10_000},
		{"duration without start", worker.VideoStream{DurationMS: 9_000}, 10_000, 10_000},
		{"video ends before the file", worker.VideoStream{StartMS: p(0), DurationMS: 9_000}, 10_000, 9_000},
		{"late start", worker.VideoStream{StartMS: p(2_000), DurationMS: 6_000}, 10_000, 8_000},
		{"past the container", worker.VideoStream{StartMS: p(2_000), DurationMS: 9_000}, 10_000, 10_000},
		{"exactly the container", worker.VideoStream{StartMS: p(1_000), DurationMS: 9_000}, 10_000, 10_000},
		{"tiny video in a long file", worker.VideoStream{StartMS: p(0), DurationMS: 40}, 600_000, 40},
		{"huge duration", worker.VideoStream{StartMS: p(0), DurationMS: math.MaxInt64}, 10_000, 10_000},
		{"overflowing sum", worker.VideoStream{StartMS: p(math.MaxInt64), DurationMS: math.MaxInt64}, 10_000, 10_000},
		{"negative start", worker.VideoStream{StartMS: p(-3_000), DurationMS: 2_000}, 10_000, 10_000},
	}
	for _, c := range cases {
		got := videoEndMs(c.v, &worker.ProbeResult{DurationMS: c.total})
		if got != c.want {
			t.Errorf("%s: end %d, want %d", c.name, got, c.want)
		}
	}
}

// ---------------------------------------------------------------- levels

func TestX3LevelKnownValues(t *testing.T) {
	cases := []struct {
		w, h int
		fps  float64
		rate int
		want int
	}{
		{3840, 2160, 30, 8e6, 51}, {3840, 2160, 60, 8e6, 52}, {3840, 2160, 120, 8e6, 60},
		{1920, 1080, 120, 8e6, 51}, {1920, 1080, 240, 8e6, 52},
		{640, 360, 240, 8e5, 40}, {1280, 720, 120, 4e6, 42},
		{4096, 2304, 60, 8e6, 60}, {4096, 2304, 240, 8e6, 62},
		{2, 2, 1, 64_000, 30}, {2, 2, 100000, 64_000, 31},
		{4096, 2, 30, 64_000, 40}, // a side is limited to sqrt(8 MaxFS) macroblocks
	}
	for _, c := range cases {
		peak := c.rate + c.rate/4
		if got := worker.PickH264Level(c.w, c.h, c.fps, peak, worker.TranscodeBufSize(c.rate)); got != c.want {
			t.Errorf("PickH264Level(%dx%d @ %v, %d b/s) = %d, want %d", c.w, c.h, c.fps, c.rate, got, c.want)
		}
	}
	for _, fps := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), -1, 0} {
		if got := worker.PickH264Level(1920, 1080, fps, 10e6, 16e6); got != 42 {
			t.Errorf("unknown frame rate %v: level %d, want the 60 fps one (42)", fps, got)
		}
	}
}

// TestX3LevelMonotone: more pixels, a higher rate or a higher rate of frames
// never lowers the level, and a ladder's CODECS names a level of three hex
// digits' form avc1.6400XX with XX upper-case.
func TestX3LevelMonotone(t *testing.T) {
	r := rand.New(rand.NewSource(11))
	for range 20000 {
		w, h := 2*(1+r.Intn(2048)), 2*(1+r.Intn(1152))
		fps := 1 + r.Float64()*239
		rate := 64_000 + r.Intn(40_000_000)
		l := func(w, h int, fps float64, rate int) int {
			return worker.PickH264Level(w, h, fps, rate+rate/4, worker.TranscodeBufSize(rate))
		}
		base := l(w, h, fps, rate)
		if got := l(w, h, fps*1.5, rate); got < base {
			t.Fatalf("%dx%d at %.2f vs %.2f fps, %d b/s: level fell from %d to %d", w, h, fps, fps*1.5, rate, base, got)
		}
		if got := l(w, h, fps, rate*2); got < base {
			t.Fatalf("%dx%d at %.2f fps: doubling %d b/s lowered the level %d to %d", w, h, fps, rate, base, got)
		}
		if got := l(min(w*2, 4096), min(h*2, 2304), fps, rate); got < base {
			t.Fatalf("%dx%d at %.2f fps: a bigger picture lowered the level %d to %d", w, h, fps, base, got)
		}
		if base < 30 || base > 62 {
			t.Fatalf("level %d out of range", base)
		}
		v := newVariant(0, w, h, int64(rate), fps)
		if !regexp.MustCompile(`^avc1\.6400[0-9A-F]{2}$`).MatchString(v.Codecs) {
			t.Fatalf("codecs %q", v.Codecs)
		}
		if v.Codecs != fmt.Sprintf("avc1.6400%02X", base) {
			t.Fatalf("codecs %q for level %d", v.Codecs, base)
		}
	}
}

// ---------------------------------------------------------------- decision

func x3Caps(maxW, maxH int, br int64) Capabilities {
	return Capabilities{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}, MaxAudioChannels: 2, MaxWidth: maxW, MaxHeight: maxH, MaxVideoBitRate: br}
}

// TestX3DecideSweep: whatever the source and the client, a decision is a
// valid copy plan, a valid transcode plan or an unsupported error; never
// another kind of error and never a panic.
func TestX3DecideSweep(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	codecs := []string{"h264", "hevc", "av1", "vp9", "mpeg2video", "vc1", "prores", "rv40", "H264", "", "mjpeg"}
	hdrs := []string{"", "sdr", "hdr10", "hdr10plus", "hlg", "dolby_vision", "bogus"}
	dars := []string{"", "16:9", "4:3", "0:1", "1:0", "-1:1", "a:b", "1000:1", "1:1000", "2.21:1", "16:9:1", "99999999:1", "1:99999999"}
	dims := []int{-1, 0, 1, 2, 3, 16, 100, 359, 360, 361, 480, 719, 720, 721, 1079, 1080, 1081, 1279, 1280, 1920, 2160, 3840, 4096, 4097, 7680, 8192, 100000}
	rates := []float64{0, 1, 0.25, 15, 23.976, 24, 25, 29.97, 30, 48, 50, 59.94, 60, 120, 240, 1000, 1e9}
	caps := func() Capabilities {
		c := x3Caps(0, 0, 0)
		if r.Intn(2) == 0 {
			c.MaxWidth = dims[r.Intn(len(dims))]
			c.MaxHeight = dims[r.Intn(len(dims))]
			c.MaxWidth, c.MaxHeight = max(c.MaxWidth, 0), max(c.MaxHeight, 0)
		}
		if r.Intn(2) == 0 {
			c.MaxVideoBitRate = []int64{0, 1, 199_999, 200_000, 399_999, 400_000, 800_000, 1_800_000, 4_000_000, 8_000_000, 100_000_000}[r.Intn(11)]
		}
		if r.Intn(3) == 0 {
			c.VideoCodecs = append(c.VideoCodecs, "hevc")
		}
		if r.Intn(5) == 0 {
			c.VideoCodecs = []string{"hevc"}
		}
		if r.Intn(3) == 0 {
			c.HDR = []string{"hdr10", "hlg", "dolby_vision"}
		}
		return c
	}
	var transcodes, copies, refused int
	for i := range 15000 {
		v := worker.VideoStream{
			Codec: codecs[r.Intn(len(codecs))], Width: dims[r.Intn(len(dims))], Height: dims[r.Intn(len(dims))],
			FrameRate: rates[r.Intn(len(rates))], DisplayAspect: dars[r.Intn(len(dars))],
			BitDepth: []int{0, 8, 10, 12, 16, -1}[r.Intn(6)], HDR: hdrs[r.Intn(len(hdrs))],
			Interlaced: r.Intn(4) == 0, Rotation: []int{0, 0, 90, 180, 270, 45, -90}[r.Intn(7)],
			BitRate: []int64{0, 1, 500_000, 5_000_000, 50_000_000}[r.Intn(5)], DVProfile: []int{0, 5, 7, 8}[r.Intn(4)],
			DVBLCompatID: []int{0, 1, 2, 4, 6}[r.Intn(5)],
		}
		if r.Intn(3) == 0 {
			s, d := int64(r.Intn(5000)), int64(r.Intn(700_000))
			v.StartMS, v.DurationMS = &s, d
		}
		pr := &worker.ProbeResult{Container: "mkv", DurationMS: []int64{-5, 0, 1, 999, 1000, 5999, 6000, 6999, 7000, 600_000, 86_400_000}[r.Intn(11)],
			Video: []worker.VideoStream{v}}
		c := caps()
		opts := Options{Prefer: []string{"", PreferAuto, PreferHLS, PreferDirect}[r.Intn(4)]}
		var plan Plan
		var err error
		func() {
			defer func() {
				if x := recover(); x != nil {
					t.Fatalf("case %d panics: %v\nsource %+v\ncaps %+v", i, x, v, c)
				}
			}()
			plan, err = Decide(pr, c, opts)
		}()
		if err != nil {
			var ue *UnsupportedError
			if !errors.As(err, &ue) {
				t.Fatalf("case %d: error %v is not unsupported\nsource %+v\ncaps %+v", i, err, v, c)
			}
			refused++
			continue
		}
		if !plan.Transcoded() {
			copies++
			if len(plan.Variants) != 0 || plan.Video.EndMs != 0 {
				t.Fatalf("case %d: copy plan with variants or an end: %+v", i, plan)
			}
			continue
		}
		transcodes++
		x3CheckTranscodePlan(t, i, v, pr, c, opts, plan)
	}
	t.Logf("%d copies, %d transcodes, %d refusals", copies, transcodes, refused)
	if transcodes < 1000 || copies < 100 || refused < 100 {
		t.Errorf("the sweep is lopsided: %d copies, %d transcodes, %d refusals", copies, transcodes, refused)
	}
}

func x3CheckTranscodePlan(t *testing.T, i int, v worker.VideoStream, pr *worker.ProbeResult, c Capabilities, opts Options, plan Plan) {
	t.Helper()
	fail := func(f string, a ...any) {
		t.Helper()
		t.Fatalf("case %d: %s\nsource %+v duration %d\ncaps %+v opts %+v\nplan video %+v\nvariants %+v", i, fmt.Sprintf(f, a...), v, pr.DurationMS, c, opts, plan.Video, plan.Variants)
	}
	if plan.Mode != ModeHLS {
		fail("transcode in mode %s", plan.Mode)
	}
	if opts.Prefer == PreferDirect {
		fail("a transcode for prefer direct")
	}
	if pr.DurationMS <= 0 {
		fail("a transcode of a file of unknown duration")
	}
	if v.HDR != "" && v.HDR != "sdr" && !(v.HDR == "dolby_vision" && v.DVProfile != 5 && v.DVBLCompatID == 2) {
		fail("a transcode of %s video", v.HDR)
	}
	if !slices.Contains(c.normalized().VideoCodecs, "h264") {
		fail("a transcode for a client without h264")
	}
	if len(plan.Variants) == 0 || len(plan.Variants) > 4 {
		fail("%d variants", len(plan.Variants))
	}
	vp := plan.Video
	top := plan.Variants[0]
	if vp.Codec != "h264" || vp.Width != top.Width || vp.Height != top.Height || vp.BitRate != top.BitRate || vp.Codecs != top.Codecs ||
		vp.FrameRate != top.FrameRate || vp.HDR != "sdr" || vp.VideoRange != "SDR" || vp.BitDepth != 8 || vp.TagHVC1 || vp.Delivery != DeliveryTranscode {
		fail("video plan does not describe the top variant")
	}
	if vp.SourceWidth != v.Width || vp.SourceHeight != v.Height || vp.SourceCodec != strings.ToLower(v.Codec) || vp.Deinterlace != v.Interlaced {
		fail("source fields")
	}
	if vp.EndMs <= 0 || vp.EndMs > pr.DurationMS {
		fail("plan end %d outside (0, %d]", vp.EndMs, pr.DurationMS)
	}
	dw, dh := displaySize(v)
	short := min(dw, dh)
	prev := math.MaxInt
	for n, vv := range plan.Variants {
		if vv.Name != VariantRendition(n) {
			fail("variant %d is named %q", n, vv.Name)
		}
		if vv.Width%2 != 0 || vv.Height%2 != 0 || vv.Width < 2 || vv.Height < 2 || vv.Width > worker.MaxHLSVideoWidth || vv.Height > worker.MaxHLSVideoHeight {
			fail("variant %s is %dx%d", vv.Name, vv.Width, vv.Height)
		}
		if got := min(vv.Width, vv.Height); got >= prev {
			fail("variant %s is not smaller than the one before", vv.Name)
		} else {
			prev = got
		}
		if min(vv.Width, vv.Height) > max(short, 2) {
			fail("variant %s upscales the %d-line picture", vv.Name, short)
		}
		if vv.BitRate <= 0 || vv.MaxBitRate < vv.BitRate || vv.MaxBitRate != vv.BitRate+vv.BitRate/4 {
			fail("variant %s rates %d/%d", vv.Name, vv.BitRate, vv.MaxBitRate)
		}
		if c.MaxVideoBitRate > 0 && vv.BitRate > c.MaxVideoBitRate {
			fail("variant %s is over max_video_bit_rate", vv.Name)
		}
		if vv.BitRate < 64_000 {
			fail("variant %s target %d b/s is under the worker's floor", vv.Name, vv.BitRate)
		}
		// What the worker takes: its own bounds (min 64 kb/s, max rate under 240 Mb/s).
		if vv.MaxBitRate > 240_000_000 {
			fail("variant %s peak over the worker's ceiling", vv.Name)
		}
		if vv.FrameRate != v.FrameRate {
			fail("variant %s frame rate %v", vv.Name, vv.FrameRate)
		}
		wantLevel := fmt.Sprintf("avc1.6400%02X", worker.PickH264Level(vv.Width, vv.Height, vv.FrameRate, int(vv.MaxBitRate), worker.TranscodeBufSize(int(vv.BitRate))))
		if vv.Codecs != wantLevel {
			fail("variant %s codecs %s, the worker will write %s", vv.Name, vv.Codecs, wantLevel)
		}
		// Aspect: the picture keeps the display shape, within the rounding of
		// two even sizes, unless it was shrunk to the client's limits.
		if short >= 2 && max(dw, dh) <= 8*short && (len(plan.Variants) > 1 || (c.MaxWidth == 0 && c.MaxHeight == 0)) && vv.BitRate >= 400_000 {
			want := float64(dw) / float64(dh)
			got := float64(vv.Width) / float64(vv.Height)
			if math.Abs(got-want)/want > 2.5/float64(min(vv.Width, vv.Height)) {
				fail("variant %s is %dx%d, display shape %dx%d", vv.Name, vv.Width, vv.Height, dw, dh)
			}
		}
	}
	// The client's size limits, in either orientation, unless nothing could
	// fit them (a limit under 2 pixels).
	for _, vv := range plan.Variants {
		if !fits(vv.Width, vv.Height, c.MaxWidth, c.MaxHeight) && min(c.MaxWidth, c.MaxHeight) >= 2 && !(c.MaxWidth == 0 || c.MaxHeight == 0) {
			fail("variant %s does not fit %dx%d", vv.Name, c.MaxWidth, c.MaxHeight)
		}
		if !fits(vv.Width, vv.Height, c.MaxWidth, c.MaxHeight) && c.MaxWidth >= 2 && c.MaxHeight == 0 || !fits(vv.Width, vv.Height, c.MaxWidth, c.MaxHeight) && c.MaxHeight >= 2 && c.MaxWidth == 0 {
			fail("variant %s does not fit %dx%d", vv.Name, c.MaxWidth, c.MaxHeight)
		}
	}
	// The plan the segments come from.
	if _, err := FixedSegments(plan.transcodeEndMs()); err != nil {
		fail("segments: %v", err)
	}
	// And it survives its own storage.
	b, err := json.Marshal(plan)
	if err != nil {
		fail("marshal: %v", err)
	}
	var back Plan
	if err := json.Unmarshal(b, &back); err != nil {
		fail("unmarshal: %v", err)
	}
	if !reflect.DeepEqual(plan.Video, back.Video) || !reflect.DeepEqual(plan.Variants, back.Variants) || !back.Transcoded() {
		fail("a stored plan reads back different: %s", b)
	}
}

// TestX3DecideEdges: single cases the sweep cannot name.
func TestX3DecideEdges(t *testing.T) {
	reasonOf := func(err error) string {
		var ue *UnsupportedError
		if errors.As(err, &ue) {
			return ue.Reason
		}
		return fmt.Sprint(err)
	}
	av1 := func() worker.VideoStream {
		v := h264()
		v.Codec, v.Profile = "av1", "Main"
		return v
	}
	t.Run("hdr10 over the bit rate cap on an hdr10 client", func(t *testing.T) {
		v := hevc("hvc1")
		c := appleTV()
		c.MaxVideoBitRate = 10_000_000
		_, err := Decide(probeOf("mkv", []worker.VideoStream{v}, aac2(1)), c, Options{})
		// HDR is never tone-mapped: a client that takes HDR10 but not this
		// bit rate gets 422. Either reason names a real obstacle.
		if r := reasonOf(err); r != ReasonHDR && r != ReasonVideoBitRate {
			t.Fatalf("got %v", err)
		}
	})
	t.Run("prefer hls keeps the copy of an acceptable file", func(t *testing.T) {
		p, err := Decide(probeOf("mkv", []worker.VideoStream{h264()}, aac2(1)), appleTV(), Options{Prefer: PreferHLS})
		if err != nil || p.Transcoded() {
			t.Fatalf("%v transcoded %v", err, p.Transcoded())
		}
	})
	t.Run("uppercase source codec", func(t *testing.T) {
		v := av1()
		v.Codec = "AV1"
		p, err := Decide(probeOf("mkv", []worker.VideoStream{v}, aac2(1)), appleTV(), Options{})
		if err != nil || !p.Transcoded() || p.Video.SourceCodec != "av1" {
			t.Fatalf("%v %+v", err, p.Video)
		}
	})
	t.Run("two video streams, the default one is transcoded", func(t *testing.T) {
		a, b := h264(), av1()
		a.Default, b.Default = false, true
		p, err := Decide(probeOf("mkv", []worker.VideoStream{a, b}, aac2(1)), appleTV(), Options{})
		if err != nil || !p.Transcoded() || p.Video.SourceCodec != "av1" {
			t.Fatalf("%v %+v", err, p.Video)
		}
	})
	t.Run("a limit of 2 pixels fits a rung", func(t *testing.T) {
		p, err := Decide(probeOf("mkv", []worker.VideoStream{av1()}, aac2(1)), x3Caps(2, 2, 0), Options{})
		if err != nil {
			t.Fatal(err)
		}
		if v := p.Variants[0]; v.Width > 2 || v.Height > 2 {
			t.Errorf("rung %dx%d", v.Width, v.Height)
		}
	})
	t.Run("a bit rate cap of 400 kb/s on a 1080p source keeps a valid 360p", func(t *testing.T) {
		p, err := Decide(probeOf("mkv", []worker.VideoStream{av1()}, aac2(1)), x3Caps(0, 0, 400_000), Options{})
		if err != nil || len(p.Variants) != 1 || p.Variants[0].BitRate != 400_000 || p.Variants[0].Height != 360 {
			t.Fatalf("%v %+v", err, p.Variants)
		}
	})
	t.Run("a cap just under 800 kb/s drops the 360p rung for the fallback", func(t *testing.T) {
		p, err := Decide(probeOf("mkv", []worker.VideoStream{av1()}, aac2(1)), x3Caps(0, 0, 799_999), Options{})
		if err != nil || len(p.Variants) != 1 || p.Variants[0].BitRate != 799_999 {
			t.Fatalf("%v %+v", err, p.Variants)
		}
	})
	t.Run("a 100 kb/s cap is the bit rate reason, with a tiny source too", func(t *testing.T) {
		v := av1()
		v.Width, v.Height = 160, 90
		_, err := Decide(probeOf("mkv", []worker.VideoStream{v}, aac2(1)), x3Caps(0, 0, 100_000), Options{})
		if reasonOf(err) != ReasonVideoBitRate {
			t.Fatalf("%v", err)
		}
	})
	t.Run("duration of one millisecond", func(t *testing.T) {
		pr := probeOf("mkv", []worker.VideoStream{av1()}, aac2(1))
		pr.DurationMS = 1
		p, err := Decide(pr, appleTV(), Options{})
		if err != nil {
			t.Fatal(err)
		}
		s, err := FixedSegments(p.transcodeEndMs())
		if err != nil || s.Len() != 1 || s.SegmentDurationMs(0) != 1 {
			t.Fatalf("%v %+v", err, s)
		}
	})
	t.Run("audio only decisions stay a 422", func(t *testing.T) {
		_, err := Decide(&worker.ProbeResult{Container: "mka", DurationMS: 1000, Audio: []worker.AudioStream{aac2(0)}}, appleTV(), Options{})
		if reasonOf(err) != ReasonNoVideo {
			t.Fatalf("%v", err)
		}
	})
	t.Run("rotation of 90 swaps the limits", func(t *testing.T) {
		v := av1()
		v.Width, v.Height, v.Rotation = 1920, 1080, 90 // shown 1080x1920
		p, err := Decide(probeOf("mkv", []worker.VideoStream{v}, aac2(1)), x3Caps(1080, 1920, 0), Options{})
		if err != nil || p.Variants[0].Width != 1080 || p.Variants[0].Height != 1920 {
			t.Fatalf("%v %+v", err, p.Variants)
		}
	})
	t.Run("rotation of 180 does not swap", func(t *testing.T) {
		v := av1()
		v.Rotation = 180
		p, err := Decide(probeOf("mkv", []worker.VideoStream{v}, aac2(1)), x3Caps(0, 0, 0), Options{})
		if err != nil || p.Variants[0].Width != 1920 || p.Variants[0].Height != 1080 {
			t.Fatalf("%v %+v", err, p.Variants)
		}
	})
}

// TestX3LadderRates: the interpolated rate of a rung between table heights
// lies between its neighbours, rises with the height, and the table's own
// heights give the table's rates.
func TestX3LadderRates(t *testing.T) {
	prev := int64(0)
	for lines := 2; lines <= 1080; lines += 2 {
		r := ladderRate(lines)
		if r < prev {
			t.Fatalf("rate of %d lines (%d) is under that of %d lines (%d)", lines, r, lines-2, prev)
		}
		prev = r
		if r < minRungRate {
			t.Fatalf("rate of %d lines is %d", lines, r)
		}
	}
	for _, row := range videoLadder {
		if got := ladderRate(row.lines); got != row.rate {
			t.Errorf("rate of %d lines %d, want %d", row.lines, got, row.rate)
		}
	}
	if ladderRate(1078) > 8_000_000 || ladderRate(1078) < 7_900_000 {
		t.Errorf("rate of 1078 lines %d", ladderRate(1078))
	}
}

// ---------------------------------------------------------------- playlists

type x3StreamInf struct {
	attrs map[string]string
	uri   string
}

var x3Attr = regexp.MustCompile(`([A-Z0-9-]+)=("[^"]*"|[^,]*)`)

func x3ParseMaster(t *testing.T, b []byte) (infs []x3StreamInf) {
	t.Helper()
	lines := strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
	for i, l := range lines {
		rest, ok := strings.CutPrefix(l, "#EXT-X-STREAM-INF:")
		if !ok {
			continue
		}
		inf := x3StreamInf{attrs: map[string]string{}}
		for _, m := range x3Attr.FindAllStringSubmatch(rest, -1) {
			inf.attrs[m[1]] = strings.Trim(m[2], `"`)
		}
		if i+1 >= len(lines) {
			t.Fatalf("STREAM-INF without a URI:\n%s", b)
		}
		inf.uri = lines[i+1]
		infs = append(infs, inf)
	}
	return infs
}

// TestX3MasterPlaylistProperties: for varied sources, the multivariant
// playlist lists every variant once, with the attributes the plan says.
func TestX3MasterPlaylistProperties(t *testing.T) {
	r := rand.New(rand.NewSource(21))
	for i := range 600 {
		v := h264()
		v.Codec = "av1"
		v.Width, v.Height = 2*(8+r.Intn(2400)), 2*(8+r.Intn(1200))
		v.FrameRate = []float64{0, 24, 23.976, 25, 29.97, 50, 60}[r.Intn(7)]
		v.Rotation = []int{0, 90, 180, 270}[r.Intn(4)]
		c := x3Caps(0, 0, 0)
		if r.Intn(3) == 0 {
			c.MaxVideoBitRate = []int64{1_000_000, 2_000_000, 5_000_000}[r.Intn(3)]
		}
		if r.Intn(3) == 0 {
			c.MaxWidth, c.MaxHeight = 1920, 1080
		}
		audio := []worker.AudioStream{aac2(1)}
		if r.Intn(2) == 0 {
			audio = append(audio, worker.AudioStream{Index: 2, Codec: "ac3", Channels: 6, Language: "fra", BitRate: 448_000})
		}
		if r.Intn(5) == 0 {
			audio = nil
		}
		c.AudioCodecs = []string{"aac", "ac3"}
		c.MaxAudioChannels = 6
		plan, err := Decide(probeOf("mkv", []worker.VideoStream{v}, audio...), c, Options{})
		if err != nil {
			continue
		}
		plan.Subtitles = nil
		if r.Intn(2) == 0 {
			plan.Subtitles = []SubtitlePlan{{Key: "e3", Deliverable: true, Language: "eng"}}
		}
		infs := x3ParseMaster(t, MasterPlaylist(plan))
		if len(infs) != len(plan.Variants) {
			t.Fatalf("case %d: %d STREAM-INF for %d variants", i, len(infs), len(plan.Variants))
		}
		var audioMax int64
		for _, a := range plan.Audio {
			audioMax = max(audioMax, a.BitRate)
		}
		// Order: the first is the highest rung of at most 720 lines; the
		// others follow highest first.
		var order []string
		for _, inf := range infs {
			order = append(order, strings.TrimSuffix(inf.uri, "/media.m3u8"))
		}
		wantFirst := ""
		for _, vv := range plan.Variants {
			if min(vv.Width, vv.Height) <= 720 {
				wantFirst = vv.Name
				break
			}
		}
		if wantFirst != "" && order[0] != wantFirst {
			t.Fatalf("case %d: first listed %s, want %s (%v)", i, order[0], wantFirst, order)
		}
		rest := order
		if wantFirst != "" {
			rest = order[1:]
		}
		if !slices.IsSortedFunc(rest, func(a, b string) int { return strings.Compare(a, b) }) {
			t.Fatalf("case %d: the rest is not highest first: %v", i, order)
		}
		seen := map[string]bool{}
		for _, inf := range infs {
			name := strings.TrimSuffix(inf.uri, "/media.m3u8")
			vv, ok := plan.variant(name)
			if !ok || seen[name] {
				t.Fatalf("case %d: bad or repeated variant %q", i, inf.uri)
			}
			seen[name] = true
			a := inf.attrs
			if a["RESOLUTION"] != fmt.Sprintf("%dx%d", vv.Width, vv.Height) {
				t.Fatalf("case %d: %s RESOLUTION %s", i, name, a["RESOLUTION"])
			}
			if vv.FrameRate > 0 {
				if fr, err := strconv.ParseFloat(a["FRAME-RATE"], 64); err != nil || math.Abs(fr-vv.FrameRate) > 0.001 {
					t.Fatalf("case %d: %s FRAME-RATE %q for %v", i, name, a["FRAME-RATE"], vv.FrameRate)
				}
			} else if _, has := a["FRAME-RATE"]; has {
				t.Fatalf("case %d: %s FRAME-RATE %q for an unknown rate", i, name, a["FRAME-RATE"])
			}
			if a["VIDEO-RANGE"] != "SDR" {
				t.Fatalf("case %d: VIDEO-RANGE %q", i, a["VIDEO-RANGE"])
			}
			bw, _ := strconv.ParseInt(a["BANDWIDTH"], 10, 64)
			avg, _ := strconv.ParseInt(a["AVERAGE-BANDWIDTH"], 10, 64)
			if avg != vv.BitRate+audioMax {
				t.Fatalf("case %d: %s AVERAGE-BANDWIDTH %d, want %d", i, name, avg, vv.BitRate+audioMax)
			}
			if bw < avg || bw < vv.MaxBitRate+audioMax {
				t.Fatalf("case %d: %s BANDWIDTH %d under the peak %d or the average %d", i, name, bw, vv.MaxBitRate+audioMax, avg)
			}
			codecs := strings.Split(a["CODECS"], ",")
			if codecs[0] != vv.Codecs {
				t.Fatalf("case %d: %s CODECS %q", i, name, a["CODECS"])
			}
			if len(codecs) != len(slices.Compact(slices.Sorted(slices.Values(codecs)))) {
				t.Fatalf("case %d: duplicate codecs in %q", i, a["CODECS"])
			}
			if len(plan.Audio) > 0 && a["AUDIO"] != "audio" {
				t.Fatalf("case %d: AUDIO %q", i, a["AUDIO"])
			}
			if len(plan.Audio) == 0 && a["AUDIO"] != "" {
				t.Fatalf("case %d: AUDIO %q with no audio", i, a["AUDIO"])
			}
			if (len(plan.Subtitles) > 0) != (a["SUBTITLES"] == "subs") {
				t.Fatalf("case %d: SUBTITLES %q for %d tracks", i, a["SUBTITLES"], len(plan.Subtitles))
			}
		}
	}
}

// TestX3OldPlansAndOddPlans: plans stored before this change or damaged
// read sensibly.
func TestX3OldPlansAndOddPlans(t *testing.T) {
	var old Plan
	if err := json.Unmarshal([]byte(`{"mode":"hls","container":"mkv","duration_ms":600000,"video":{"stream":0,"codec":"h264","profile":"High","width":1920,"height":1080,"frame_rate":24,"bit_depth":8,"hdr":"sdr","video_range":"SDR","bit_rate":8000000,"codecs":"avc1.640028"},"audio":[],"selected_audio":-1,"subtitles":[],"jobs":{"v":"x"},"part":{"index":0,"count":1,"offset_ms":0,"item_duration_ms":600000}}`), &old); err != nil {
		t.Fatal(err)
	}
	if old.Transcoded() {
		t.Fatal("a plan without delivery is a transcode")
	}
	if _, err := mediaRendition(old, VideoRendition); err != nil {
		t.Errorf("v: %v", err)
	}
	for _, r := range []string{"v0", "v1", "v00", "v-0", "v+0", "V0", "v0 ", "v0.0"} {
		if _, err := mediaRendition(old, r); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: %v", r, err)
		}
	}
	if got := string(MasterPlaylist(old)); !strings.Contains(got, "\nv/media.m3u8\n") || strings.Contains(got, "v0/") {
		t.Errorf("old plan master:\n%s", got)
	}
	// A transcode without an end falls back to the file's duration.
	tp := Plan{DurationMs: 90_000, Video: VideoPlan{Delivery: DeliveryTranscode}}
	if tp.transcodeEndMs() != 90_000 {
		t.Errorf("end %d", tp.transcodeEndMs())
	}
	// Variants with a mangled name are not served.
	tp.Variants = []VideoVariant{{Name: "v1"}, {Name: "v0"}}
	tp.Jobs = map[string]string{"v0": "a", "v1": "b"}
	for _, r := range []string{"v0", "v1"} {
		if _, err := mediaRendition(tp, r); !errors.Is(err, ErrNotFound) && (r == "v0" || r == "v1") {
			// v0 names index 0, whose name is v1: mismatch.
			t.Errorf("%s of a plan whose variants are misnamed: %v", r, err)
		}
	}
	// A plan whose variant has no job is not served.
	tp.Variants = []VideoVariant{{Name: "v0"}}
	tp.Jobs = map[string]string{}
	if _, err := mediaRendition(tp, "v0"); !errors.Is(err, ErrNotFound) {
		t.Errorf("v0 without a job: %v", err)
	}
	// Huge, signed or padded numbers are no rendition.
	tp.Variants = []VideoVariant{{Name: "v0"}}
	tp.Jobs = map[string]string{"v0": "a"}
	for _, r := range []string{"v99999999999999999999", "v+0", "v 0", "v0\n", "v٠", "", "a0"} {
		if _, err := mediaRendition(tp, r); !errors.Is(err, ErrNotFound) {
			t.Errorf("%q: %v", r, err)
		}
	}
}
