package playback

import (
	"errors"
	"math"
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func allLevels() DownloadSettings {
	return DownloadSettings{Enabled: true, Levels: DownloadLevels, LossyHDR: true}
}

func reasonOf(t *testing.T, err error) string {
	t.Helper()
	var ue *DownloadUnavailableError
	if !errors.As(err, &ue) {
		t.Fatalf("err %v, want a DownloadUnavailableError", err)
	}
	return ue.Reason
}

func TestDecideDownloadHighestAudioModes(t *testing.T) {
	probe := hlsProbe() // hevc HDR10 4K; ac3 5.1 (default), dts 5.1
	caps := appleTVCaps()
	caps.MaxVideoBitRate = 1_000_000 // a download ignores it
	cases := []struct {
		mode     string
		delivery []string
		channels []int
	}{
		{AudioLossless, []string{DeliveryCopy, DeliveryEAC3}, []int{6, 6}},
		{AudioSurround, []string{DeliveryAAC, DeliveryAAC}, []int{6, 6}},
		{AudioStereo, []string{DeliveryAAC, DeliveryAAC}, []int{2, 2}},
	}
	for _, c := range cases {
		p, err := DecideDownload(&probe, caps, DownloadChoice{Level: LevelHighest, AudioMode: c.mode}, allLevels(), 0, nil)
		if err != nil {
			t.Fatalf("%s: %v", c.mode, err)
		}
		if p.Mode != ModeHLS || p.Transcoded() || p.Video.Codec != "hevc" || !p.Video.TagHVC1 {
			t.Fatalf("%s: video %+v mode %s", c.mode, p.Video, p.Mode)
		}
		if len(p.Audio) != 2 {
			t.Fatalf("%s: %d audio renditions", c.mode, len(p.Audio))
		}
		for i, a := range p.Audio {
			if a.Delivery != c.delivery[i] || a.OutChannels != c.channels[i] {
				t.Errorf("%s: stream %d delivered %s %d ch, want %s %d", c.mode, a.Stream, a.Delivery, a.OutChannels, c.delivery[i], c.channels[i])
			}
			if a.Delivery == DeliveryAAC && a.BitRate != aacBitRate(a.OutChannels) {
				t.Errorf("%s: AAC rate %d", c.mode, a.BitRate)
			}
			if a.Name == "" {
				t.Errorf("%s: stream %d has no name", c.mode, a.Stream)
			}
		}
		if !p.Audio[0].Selected || p.Audio[1].Selected || p.SelectedAudio != 1 {
			t.Errorf("%s: default rendition %+v", c.mode, p.Audio)
		}
	}
	// The default is the first listed when the file's default is left out.
	p, err := DecideDownload(&probe, caps, DownloadChoice{Level: LevelHighest, AudioStreams: []int{2}}, allLevels(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Audio) != 1 || p.Audio[0].Stream != 2 || !p.Audio[0].Selected || p.SelectedAudio != 2 {
		t.Errorf("streams [2]: %+v", p.Audio)
	}
	// No audio at all is not a choice (the spec's minItems 1).
	if _, err = DecideDownload(&probe, caps, DownloadChoice{Level: LevelHighest, AudioStreams: []int{}}, allLevels(), 0, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("streams []: %v, want invalid", err)
	}
	// AAC within the mode's limit is copied; above it, converted.
	aac := directProbe() // aac stereo
	for _, mode := range DownloadAudioModes {
		p, err := DecideDownload(&aac, caps, DownloadChoice{Level: LevelHighest, AudioMode: mode}, allLevels(), 0, nil)
		if err != nil || p.Audio[0].Delivery != DeliveryCopy {
			t.Errorf("%s of stereo AAC: %+v %v", mode, p.Audio, err)
		}
	}
	aac.Audio[0].Channels = 6
	p, err = DecideDownload(&aac, caps, DownloadChoice{Level: LevelHighest, AudioMode: AudioStereo}, allLevels(), 0, nil)
	if err != nil || p.Audio[0].Delivery != DeliveryAAC || p.Audio[0].OutChannels != 2 {
		t.Errorf("stereo of 5.1 AAC: %+v %v", p.Audio, err)
	}
}

func TestDecideDownloadRefusals(t *testing.T) {
	probe := hlsProbe()
	caps := appleTVCaps()
	set := allLevels()
	bad := []DownloadChoice{
		{Level: "best"},
		{Level: LevelHighest, AudioMode: "dolby"},
		{Level: LevelHighest, DynamicRange: "hdr"},
		{Level: LevelHighest, AudioStreams: []int{1, 1}},
		{Level: LevelHighest, AudioStreams: []int{3}},
	}
	for _, c := range bad {
		if _, err := DecideDownload(&probe, caps, c, set, 0, nil); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v: %v, want invalid", c, err)
		}
	}
	reason := func(c DownloadChoice, caps Capabilities, set DownloadSettings) string {
		t.Helper()
		_, err := DecideDownload(&probe, caps, c, set, 0, nil)
		return reasonOf(t, err)
	}
	if r := reason(DownloadChoice{Level: LevelMedium}, caps, set); r != UnavailableEncoderUnavailable {
		t.Errorf("medium: %s", r)
	}
	if r := reason(DownloadChoice{Level: LevelHighest, DynamicRange: RangeSDR}, caps, set); r != UnavailableNeedsToneMapping {
		t.Errorf("sdr of hdr10: %s", r)
	}
	noHDR := caps
	noHDR.HDR = []string{"sdr"}
	if r := reason(DownloadChoice{Level: LevelHighest}, noHDR, set); r != UnavailableVideoUnsupported {
		t.Errorf("hdr10 to an SDR client: %s", r)
	}
	if r := reason(DownloadChoice{Level: LevelHighest, DynamicRange: RangeSDR}, noHDR, set); r != UnavailableVideoUnsupported {
		t.Errorf("sdr of hdr10 to an SDR client: %s (video_unsupported comes first)", r)
	}
	noHEVC := caps
	noHEVC.VideoCodecs = []string{"h264"}
	if r := reason(DownloadChoice{Level: LevelHighest}, noHEVC, set); r != UnavailableVideoUnsupported {
		t.Errorf("hevc to an h264 client: %s", r)
	}
	small := caps
	small.MaxWidth, small.MaxHeight = 1920, 1080
	if r := reason(DownloadChoice{Level: LevelHighest}, small, set); r != UnavailableVideoUnsupported {
		t.Errorf("4K to a 1080p client: %s", r)
	}
	only := set
	only.Levels = []string{LevelLow}
	if r := reason(DownloadChoice{Level: LevelHighest}, caps, only); r != UnavailableNotPermitted {
		t.Errorf("highest not offered: %s", r)
	}
	// SDR of an SDR source is the same as source.
	sdr := directProbe()
	if _, err := DecideDownload(&sdr, caps, DownloadChoice{Level: LevelHighest, DynamicRange: RangeSDR}, set, 0, nil); err != nil {
		t.Errorf("sdr of sdr: %v", err)
	}
	// Dolby Vision profile 8.1 on an SDR client with sdr asked: its HDR10
	// base needs tone mapping.
	dv := hlsProbe()
	dv.Video[0].HDR, dv.Video[0].DVProfile, dv.Video[0].DVBLCompatID = worker.HDRDolbyVision, 8, 1
	_, err := DecideDownload(&dv, caps, DownloadChoice{Level: LevelHighest, DynamicRange: RangeSDR}, set, 0, nil)
	if r := reasonOf(t, err); r != UnavailableNeedsToneMapping {
		t.Errorf("sdr of dv 8.1: %s", r)
	}
	// Dolby Vision on an SDR base layer: sdr delivers the base layer.
	dv.Video[0].DVBLCompatID = 2
	dvCaps := caps
	dvCaps.HDR = append(dvCaps.HDR, worker.HDRDolbyVision)
	p, err := DecideDownload(&dv, dvCaps, DownloadChoice{Level: LevelHighest, DynamicRange: RangeSDR}, set, 0, nil)
	if err != nil || p.Video.HDR != worker.HDRNone || p.Video.VideoRange != "SDR" {
		t.Errorf("sdr of dv 8.2: %+v %v", p.Video, err)
	}
}

func TestDownloadOptionsLevels(t *testing.T) {
	caps := appleTVCaps()
	set := allLevels()
	type want struct {
		reason string
		w, h   int
		prof   string
	}
	check := func(label string, probe worker.ProbeResult, caps Capabilities, set DownloadSettings, wants map[string]want) {
		t.Helper()
		levels, _, err := DownloadOptionsFor(&probe, caps, RangeSource, set, 0, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(levels) != 4 {
			t.Fatalf("%s: %d levels", label, len(levels))
		}
		for i, l := range levels {
			if l.Level != DownloadLevels[i] {
				t.Errorf("%s: level %d is %s", label, i, l.Level)
			}
			w, ok := wants[l.Level]
			if !ok {
				continue
			}
			if l.Reason != w.reason || l.Available != (w.reason == "") {
				t.Errorf("%s %s: reason %q available %v, want %q", label, l.Level, l.Reason, l.Available, w.reason)
			}
			if w.w > 0 && (l.Video == nil || l.Video.Width != w.w || l.Video.Height != w.h || l.Video.Profile != w.prof) {
				t.Errorf("%s %s: video %+v, want %dx%d %s", label, l.Level, l.Video, w.w, w.h, w.prof)
			}
		}
	}
	// A 4K HDR10 source.
	check("4K HDR", hlsProbe(), caps, set, map[string]want{
		LevelHighest: {"", 3840, 2160, "Main 10"},
		LevelHigh:    {UnavailableEncoderUnavailable, 3840, 2160, "Main 10"},
		LevelMedium:  {UnavailableEncoderUnavailable, 1920, 1080, "Main 10"},
		LevelLow:     {UnavailableEncoderUnavailable, 1280, 720, "Main 10"},
	})
	// A 1080p SDR source: high would add nothing.
	check("1080p", directProbe(), caps, set, map[string]want{
		LevelHighest: {"", 1920, 1080, "High"},
		LevelHigh:    {UnavailableAboveSource, 1920, 1080, "Main"},
		LevelMedium:  {UnavailableEncoderUnavailable, 1920, 1080, "Main"},
		LevelLow:     {UnavailableEncoderUnavailable, 1280, 720, "Main"},
	})
	// Order of reasons: not offered first, then lossy HDR off.
	noHigh := set
	noHigh.Levels = []string{LevelHighest, LevelMedium, LevelLow}
	noHigh.LossyHDR = false
	check("settings", hlsProbe(), caps, noHigh, map[string]want{
		LevelHigh:   {reason: UnavailableNotPermitted},
		LevelMedium: {reason: UnavailableHDRDisabled},
	})
	// A client without the source's range: highest cannot copy it, the
	// encoded levels would need tone mapping.
	sdrOnly := caps
	sdrOnly.HDR = nil
	check("sdr client", hlsProbe(), sdrOnly, set, map[string]want{
		LevelHighest: {reason: UnavailableVideoUnsupported},
		LevelMedium:  {reason: UnavailableNeedsToneMapping},
	})
	// Without hevc nothing encoded can be taken; a small screen limits the
	// sizes.
	h264 := caps
	h264.VideoCodecs = []string{"h264"}
	check("h264 client", directProbe(), h264, set, map[string]want{
		LevelMedium: {reason: UnavailableVideoUnsupported},
		LevelLow:    {reason: UnavailableVideoUnsupported},
	})
	small := caps
	small.MaxWidth, small.MaxHeight = 1280, 720
	check("720p client", hlsProbe(), small, set, map[string]want{
		LevelHighest: {reason: UnavailableVideoUnsupported},
		LevelHigh:    {reason: UnavailableVideoUnsupported},
		LevelMedium:  {reason: UnavailableVideoUnsupported},
		LevelLow:     {UnavailableEncoderUnavailable, 1280, 720, "Main 10"},
	})
	// Dolby Vision profile 5 has no base layer to keep.
	dv5 := hlsProbe()
	dv5.Video[0].HDR, dv5.Video[0].DVProfile = worker.HDRDolbyVision, 5
	check("dv5", dv5, caps, set, map[string]want{LevelMedium: {reason: UnavailableNeedsToneMapping}})
	// Anamorphic and rotated pictures are sized as displayed.
	portrait := directProbe()
	portrait.Video[0].Rotation = 90
	check("portrait", portrait, caps, set, map[string]want{LevelLow: {UnavailableEncoderUnavailable, 720, 1280, "Main"}})
}

func TestDownloadOptionsEstimates(t *testing.T) {
	probe := hlsProbe()
	levels, audio, err := DownloadOptionsFor(&probe, appleTVCaps(), "", allLevels(), 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	const dur = 600_000
	// Highest: the stream's rate over the duration without an index.
	if want := int64(18_000_000) * dur / 8000; levels[0].VideoBytes != want {
		t.Errorf("highest video bytes %d, want %d", levels[0].VideoBytes, want)
	}
	// Its total adds every stream in its default mode (lossless).
	lossless := int64(0)
	for _, a := range audio {
		if a.Modes[0].Mode != AudioLossless {
			t.Fatalf("modes out of order: %+v", a.Modes)
		}
		lossless += a.Modes[0].Bytes
	}
	if levels[0].Bytes != levels[0].VideoBytes+lossless {
		t.Errorf("highest bytes %d, want %d", levels[0].Bytes, levels[0].VideoBytes+lossless)
	}
	// With an index the measured bytes win.
	levels, _, _ = DownloadOptionsFor(&probe, appleTVCaps(), "", allLevels(), 123_456_789, nil)
	if levels[0].VideoBytes != 123_456_789 {
		t.Errorf("highest from the index: %d", levels[0].VideoBytes)
	}
	// AAC 5.1 at 384 kb/s, stereo at 128 kb/s; the ac3 copy at its rate.
	ac3 := audio[0]
	if len(ac3.Modes) != 3 || ac3.Name == "" || ac3.SourceCodec != "ac3" || !ac3.Default {
		t.Fatalf("ac3 option %+v", ac3)
	}
	for _, m := range ac3.Modes {
		var rate int64
		switch m.Mode {
		case AudioLossless:
			rate = 640_000
		case AudioSurround:
			rate = 384_000
		case AudioStereo:
			rate = 128_000
		}
		if m.BitRate != rate || m.Bytes != rate*dur/8000 {
			t.Errorf("ac3 %s: %d b/s %d bytes, want %d", m.Mode, m.BitRate, m.Bytes, rate)
		}
	}
	// Encoded levels: medium's 10 Mb/s ceiling fits within the 18 Mb/s
	// HEVC source; its estimate is the source rate scaled by a quarter of
	// the pixels to the power 0.75 (HEVC, so no codec share). High's 25
	// Mb/s ceiling would exceed the source: its peak is lowered until the
	// bound fits the source's bytes, and the estimate, the source's own
	// rate per pixel, is held to it.
	levels, _, _ = DownloadOptionsFor(&probe, appleTVCaps(), "", allLevels(), 0, nil)
	medium := levels[2]
	want := int64(18_000_000 * math.Pow(0.25, 0.75))
	if medium.Video == nil || medium.Video.BitRate != want || medium.Video.MaxBitRate != 10_000_000 {
		t.Errorf("medium video %+v, want rate %d", medium.Video, want)
	}
	high := levels[1]
	src := bytesFor(18_000_000, 600_000)
	if p := high.Video.MaxBitRate; p >= 18_000_000 || worker.EncodedMaxBytes(int(p), 600_000, 100, 24) > src ||
		worker.EncodedMaxBytes(int(p+1000), 600_000, 100, 24) <= src {
		t.Errorf("high peak %d: not the highest whose bound fits the source's %d bytes", p, src)
	}
	if high.Video.BitRate != high.Video.MaxBitRate {
		t.Errorf("high rate %d, peak %d", high.Video.BitRate, high.Video.MaxBitRate)
	}
	// The index's bytes, when there are any, are the source's size: 123 MB
	// over ten minutes is 1.65 Mb/s, under every ceiling, so every level's
	// bound fits them.
	levels, _, _ = DownloadOptionsFor(&probe, appleTVCaps(), "", allLevels(), 123_456_789, nil)
	for _, lo := range levels[1:] {
		if p := lo.Video.MaxBitRate; p >= 1_650_000 || worker.EncodedMaxBytes(int(p), 600_000, 100, 24) > 123_456_789 {
			t.Errorf("%s peak %d over the indexed source", lo.Level, p)
		}
		if lo.VideoBytes > 123_456_789 {
			t.Errorf("%s estimated at %d bytes, the copy is 123456789", lo.Level, lo.VideoBytes)
		}
	}
}

func TestAACChannels(t *testing.T) {
	for _, c := range []struct{ src, limit, want int }{
		{1, 6, 1}, {2, 6, 2}, {0, 6, 2}, {3, 6, 6}, {5, 6, 6}, {6, 6, 6}, {8, 6, 6},
		{6, 2, 2}, {6, 1, 1}, {4, 4, 2}, {2, 1, 1},
	} {
		if got := aacChannels(c.src, c.limit); got != c.want {
			t.Errorf("aacChannels(%d, %d) = %d, want %d", c.src, c.limit, got, c.want)
		}
	}
	if aacBitRate(6) != 384_000 || aacBitRate(2) != 128_000 || aacBitRate(1) != 128_000 {
		t.Error("AAC rates")
	}
}

func TestPickSubtitles(t *testing.T) {
	probe := hlsProbe()
	all := SubtitleTracks(&probe, []ExternalSubtitle{{ID: "x1", Format: "srt", Language: "en"}, {ID: "x2", Format: "idx"}})
	keys := func(ts []SubtitlePlan) []string {
		out := []string{}
		for _, t := range ts {
			out = append(out, t.Key)
		}
		return out
	}
	def, err := pickSubtitles(all, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Text tracks and the PGS image track, in file order.
	var want []string
	for _, tr := range all {
		if tr.Deliverable || imageKind(tr.Format) != "" {
			want = append(want, tr.Key)
		}
	}
	if got := keys(def); !slices.Equal(got, want) || !slices.Contains(got, "e3") || !slices.Contains(got, "e4") || len(got) == len(all) {
		t.Errorf("default subtitles %v of %v", got, keys(all))
	}
	none, err := pickSubtitles(all, []string{})
	if err != nil || len(none) != 0 {
		t.Errorf("none: %v %v", none, err)
	}
	some, err := pickSubtitles(all, []string{"e4", "e3"})
	if err != nil || !slices.Equal(keys(some), []string{"e3", "e4"}) {
		t.Errorf("named: %v %v", keys(some), err)
	}
	for _, bad := range [][]string{{"e9"}, {"e3", "e3"}} {
		if _, err := pickSubtitles(all, bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%v: %v", bad, err)
		}
	}
}
