package playback

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// appleTV is a capable client: everything Apple decodes, surround up to 8.
func appleTV() Capabilities {
	return Capabilities{
		VideoCodecs: []string{"h264", "hevc"}, HDR: []string{"sdr", "hdr10", "hlg", "dolby_vision"},
		MaxWidth: 3840, MaxHeight: 2160, AudioCodecs: []string{"aac", "ac3", "eac3", "alac", "flac", "mp3"},
		MaxAudioChannels: 8,
	}
}

func phone() Capabilities {
	return Capabilities{
		VideoCodecs: []string{"h264", "hevc"}, HDR: []string{"sdr", "hdr10"},
		MaxWidth: 1920, MaxHeight: 1080, AudioCodecs: []string{"aac", "ac3", "eac3", "alac", "flac", "mp3"},
		MaxAudioChannels: 2,
	}
}

func h264() worker.VideoStream {
	return worker.VideoStream{Index: 0, Codec: "h264", Profile: "High", Level: 40, Width: 1920, Height: 1080,
		FrameRate: 23.976, BitDepth: 8, HDR: "sdr", CodecTag: "avc1", BitRate: 5_000_000, Default: true}
}

func hevc(tag string) worker.VideoStream {
	return worker.VideoStream{Index: 0, Codec: "hevc", Profile: "Main 10", Level: 150, Width: 3840, Height: 2160,
		FrameRate: 24, BitDepth: 10, HDR: "hdr10", CodecTag: tag, BitRate: 20_000_000}
}

func dv(profile, compat int) worker.VideoStream {
	v := hevc("dvh1")
	v.HDR, v.DVProfile, v.DVLevel, v.DVBLCompatID = "dolby_vision", profile, 6, compat
	return v
}

func aac2(idx int) worker.AudioStream {
	return worker.AudioStream{Index: idx, Codec: "aac", Profile: "LC", Channels: 2, BitRate: 160_000, Language: "eng", Default: true}
}

func aud(idx int, codec string, ch int) worker.AudioStream {
	return worker.AudioStream{Index: idx, Codec: codec, Channels: ch, Language: "eng"}
}

func probeOf(container string, v []worker.VideoStream, a ...worker.AudioStream) *worker.ProbeResult {
	return &worker.ProbeResult{Container: container, DurationMS: 600_000, Video: v, Audio: a}
}

func ip(n int) *int { return &n }

func TestDecide(t *testing.T) {
	type want struct {
		mode, reason   string
		hdr, vrange    string
		codecs, suppl  string
		tagHVC1        bool
		selected       int
		deliveries     string // "copy:aac:2 eac3:eac3:6 ..." per audio stream
		invalidRequest bool
	}
	interlaced := h264()
	interlaced.Interlaced = true
	twelve := hevc("hvc1")
	twelve.BitDepth = 12
	portrait := h264()
	portrait.Width, portrait.Height = 1080, 1920
	plus := hevc("hvc1")
	plus.HDR = "hdr10plus"
	plus.Width, plus.Height = 1920, 1080
	hlgV := hevc("hvc1")
	hlgV.HDR = "hlg"
	sdrHEVC := hevc("hvc1")
	sdrHEVC.HDR, sdrHEVC.Profile, sdrHEVC.BitDepth, sdrHEVC.Level = "sdr", "Main", 8, 120
	sdrHEVC.Width, sdrHEVC.Height = 1920, 1080
	vp9 := h264()
	vp9.Codec = "vp9"
	noBitRate := h264()
	noBitRate.BitRate = 0
	secondDefault := aac2(2)
	firstNotDefault := aac2(1)
	firstNotDefault.Default = false
	// Stream timing on the file's timeline (start, duration in ms).
	timed := func(start, dur int64) (*int64, int64) { return &start, dur }
	timedV := h264()
	timedV.StartMS, timedV.DurationMS = timed(0, 600_000)
	lateA := aac2(1)
	lateA.StartMS, lateA.DurationMS = timed(501, 599_499)
	slightlyLateA := aac2(1)
	slightlyLateA.StartMS, slightlyLateA.DurationMS = timed(500, 599_500)
	shortA := aud(1, "ac3", 6)
	shortA.StartMS, shortA.DurationMS = timed(0, 599_499)
	shortStereoA := aac2(1)
	shortStereoA.StartMS, shortStereoA.DurationMS = timed(0, 599_000)
	coveringA := aac2(2)
	coveringA.StartMS, coveringA.DurationMS = timed(20, 599_990)
	startOnlyA := aac2(1)
	startOnlyA.StartMS, _ = timed(0, 0)
	untimedV := h264()
	lateVideo := h264()
	lateVideo.StartMS, lateVideo.DurationMS = timed(2_000, 598_000)
	earlyA := aac2(1)
	earlyA.StartMS, earlyA.DurationMS = timed(0, 600_000)
	shortDTS := aud(1, "dts", 6)
	shortDTS.StartMS, shortDTS.DurationMS = timed(5_000, 1_000)
	shortFLAC := aud(1, "flac", 6)
	shortFLAC.StartMS, shortFLAC.DurationMS = timed(0, 590_000)

	cases := []struct {
		name  string
		probe *worker.ProbeResult
		caps  Capabilities
		opts  Options
		want  want
	}{
		{"mp4 h264 aac direct", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1)), phone(), Options{},
			want{mode: ModeDirect, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"m4v counts as mp4", probeOf("m4v", []worker.VideoStream{h264()}, aac2(1)), phone(), Options{},
			want{mode: ModeDirect, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"mov needs mov accepted", probeOf("mov", []worker.VideoStream{h264()}, aac2(1)), func() Capabilities { c := phone(); c.Containers = []string{"mp4"}; return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"mkv goes hls", probeOf("mkv", []worker.VideoStream{h264()}, aac2(1)), phone(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"no audio direct", probeOf("mp4", []worker.VideoStream{h264()}), phone(), Options{},
			want{mode: ModeDirect, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: -1}},
		{"hev1 in mp4 forces hls with hvc1 tag", probeOf("mp4", []worker.VideoStream{hevc("hev1")}, aac2(1)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "hdr10", vrange: "PQ", codecs: "hvc1.2.4.L150.90", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"hvc1 in mp4 direct", probeOf("mp4", []worker.VideoStream{hevc("hvc1")}, aac2(1)), appleTV(), Options{},
			want{mode: ModeDirect, hdr: "hdr10", vrange: "PQ", codecs: "hvc1.2.4.L150.90", selected: 1, deliveries: "copy:aac:2"}},
		{"sdr hevc main", probeOf("mkv", []worker.VideoStream{sdrHEVC}, aac2(1)), phone(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "hvc1.1.6.L120.90", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"dolby vision 5 on a dv device", probeOf("mp4", []worker.VideoStream{dv(5, 0)}, aac2(1)), appleTV(), Options{},
			want{mode: ModeDirect, hdr: "dolby_vision", vrange: "PQ", codecs: "dvh1.05.06", selected: 1, deliveries: "copy:aac:2"}},
		{"dolby vision 5 in mkv on a dv device", probeOf("mkv", []worker.VideoStream{dv(5, 0)}, aac2(1)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "dolby_vision", vrange: "PQ", codecs: "dvh1.05.06", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"dolby vision 5 without dv", probeOf("mp4", []worker.VideoStream{dv(5, 0)}, aac2(1)), func() Capabilities { c := appleTV(); c.HDR = []string{"hdr10", "hlg"}; return c }(), Options{},
			want{reason: ReasonHDR}},
		{"dolby vision 8.1 on a dv device", probeOf("mkv", []worker.VideoStream{dv(8, 1)}, aac2(1)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "dolby_vision", vrange: "PQ", codecs: "hvc1.2.4.L150.90", suppl: "dvh1.08.06/db1p", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"dolby vision 8.1 as hdr10", probeOf("mkv", []worker.VideoStream{dv(8, 1)}, aac2(1)), func() Capabilities { c := appleTV(); c.HDR = []string{"hdr10"}; return c }(), Options{},
			want{mode: ModeHLS, hdr: "hdr10", vrange: "PQ", codecs: "hvc1.2.4.L150.90", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"dolby vision 8.4 as hlg", probeOf("mkv", []worker.VideoStream{dv(8, 4)}, aac2(1)), func() Capabilities { c := appleTV(); c.HDR = []string{"hlg"}; return c }(), Options{},
			want{mode: ModeHLS, hdr: "hlg", vrange: "HLG", codecs: "hvc1.2.4.L150.90", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"dolby vision 8.4 on a dv device", probeOf("mkv", []worker.VideoStream{dv(8, 4)}, aac2(1)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "dolby_vision", vrange: "HLG", codecs: "hvc1.2.4.L150.90", suppl: "dvh1.08.06/db4h", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"dolby vision 8.1 on sdr only", probeOf("mkv", []worker.VideoStream{dv(8, 1)}, aac2(1)), Capabilities{VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"}}, Options{},
			want{reason: ReasonHDR}},
		{"dolby vision 8.1 in mp4 direct as hdr10", probeOf("mp4", []worker.VideoStream{dv(8, 1)}, aac2(1)), func() Capabilities { c := appleTV(); c.HDR = []string{"hdr10"}; return c }(), Options{},
			want{mode: ModeDirect, hdr: "hdr10", vrange: "PQ", codecs: "hvc1.2.4.L150.90", selected: 1, deliveries: "copy:aac:2"}},
		{"hdr10 on sdr device", probeOf("mp4", []worker.VideoStream{hevc("hvc1")}, aac2(1)), Capabilities{VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"}}, Options{},
			want{reason: ReasonHDR}},
		{"hdr10plus as hdr10", probeOf("mkv", []worker.VideoStream{plus}, aac2(1)), phone(), Options{},
			want{mode: ModeHLS, hdr: "hdr10", vrange: "PQ", codecs: "hvc1.2.4.L150.90", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"hlg", probeOf("mkv", []worker.VideoStream{hlgV}, aac2(1)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "hlg", vrange: "HLG", codecs: "hvc1.2.4.L150.90", tagHVC1: true, selected: 1, deliveries: "copy:aac:2"}},
		{"10-bit is fine", probeOf("mp4", []worker.VideoStream{hevc("hvc1")}), appleTV(), Options{},
			want{mode: ModeDirect, hdr: "hdr10", vrange: "PQ", codecs: "hvc1.2.4.L150.90", selected: -1}},
		// HDR is never transcoded (no tone mapping): an HDR source the
		// client cannot take as it is answers the HDR reason whatever else
		// stopped the copy. Transcodes themselves are TestTranscodeDecisions.
		{"12-bit hdr10 unsupported", probeOf("mp4", []worker.VideoStream{twelve}), appleTV(), Options{}, want{reason: ReasonHDR}},
		{"4k hdr10 on a 1080p device", probeOf("mp4", []worker.VideoStream{hevc("hvc1")}), phone(), Options{}, want{reason: ReasonHDR}},
		{"interlaced without h264", probeOf("mp4", []worker.VideoStream{func() worker.VideoStream { v := interlaced; v.Codec = "hevc"; return v }()}),
			Capabilities{VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"}}, Options{}, want{reason: ReasonInterlaced}},
		{"codec not accepted without h264", probeOf("mkv", []worker.VideoStream{vp9}), Capabilities{VideoCodecs: []string{"hevc"}, AudioCodecs: []string{"aac"}}, Options{}, want{reason: ReasonVideoCodec}},
		{"portrait fits turned", probeOf("mp4", []worker.VideoStream{portrait}), phone(), Options{},
			want{mode: ModeDirect, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: -1}},
		{"video bit rate cap prefer direct", probeOf("mp4", []worker.VideoStream{h264()}), func() Capabilities { c := phone(); c.MaxVideoBitRate = 4_000_000; return c }(), Options{Prefer: PreferDirect},
			want{reason: ReasonVideoBitRate}},
		{"video bit rate from container", &worker.ProbeResult{Container: "mp4", BitRate: 3_160_000, Video: []worker.VideoStream{noBitRate}, Audio: []worker.AudioStream{aac2(1)}},
			func() Capabilities { c := phone(); c.MaxVideoBitRate = 3_000_000; return c }(), Options{},
			want{mode: ModeDirect, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"no video", probeOf("mp4", nil, aac2(1)), appleTV(), Options{}, want{reason: ReasonNoVideo}},
		{"not probed", nil, appleTV(), Options{}, want{reason: ReasonNotProbed}},

		// Audio rules.
		{"dts 5.1 to flac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "dts", 6)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:6"}},
		{"truehd 7.1 to flac 7.1", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "truehd", 8)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:8"}},
		{"mlp to flac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "mlp", 6)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:6"}},
		{"dts-hd ma 7.1 to flac capped by channels", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "dts", 8)), func() Capabilities { c := appleTV(); c.MaxAudioChannels = 6; return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:6"}},
		{"pcm to flac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "pcm_s24le", 2)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:2"}},
		{"alac to flac for a client without alac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "alac", 2)), func() Capabilities { c := appleTV(); c.AudioCodecs = []string{"aac", "eac3", "flac"}; return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:2"}},
		{"truehd without flac to eac3 5.1", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "truehd", 8)), func() Capabilities { c := appleTV(); c.AudioCodecs = []string{"aac", "ac3", "eac3"}; return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "eac3:eac3:6"}},
		{"dts without flac or eac3 to aac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "dts", 6)), func() Capabilities { c := appleTV(); c.AudioCodecs = []string{"aac"}; return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2"}},
		{"vorbis 5.1 still to eac3", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "vorbis", 6)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "eac3:eac3:6"}},
		{"dts on stereo device to aac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "dts", 6)), phone(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2"}},
		{"dts without eac3 to aac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "dts", 6)), func() Capabilities { c := appleTV(); c.AudioCodecs = []string{"aac", "ac3"}; return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2"}},
		{"ac3 5.1 over channel cap to aac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "ac3", 6)), phone(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2"}},
		{"eac3 limited to max channels", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "vorbis", 8)), func() Capabilities { c := appleTV(); c.MaxAudioChannels = 6; return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "eac3:eac3:6"}},
		{"opus copied when listed", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "opus", 6)), func() Capabilities { c := appleTV(); c.AudioCodecs = append(c.AudioCodecs, "opus"); return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:opus:6"}},
		{"opus converted when not listed", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "opus", 2)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2"}},
		{"flac copied", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "flac", 2)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:flac:2"}},
		{"mono vorbis to mono aac", probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "vorbis", 1)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:1"}},
		{"several audio streams", probeOf("mkv", []worker.VideoStream{h264()}, aac2(1), aud(2, "dts", 6), aud(3, "ac3", 6)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2 flac:flac:6 copy:ac3:6"}},

		// Audio that does not cover the video is converted up front in HLS
		// (the worker will not copy it); unknown timing keeps the copy.
		{"late-start audio converted", probeOf("mkv", []worker.VideoStream{timedV}, lateA), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2"}},
		{"audio 0.5 s late still copied", probeOf("mkv", []worker.VideoStream{timedV}, slightlyLateA), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"early-end surround converted to eac3", probeOf("mkv", []worker.VideoStream{timedV}, shortA), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "eac3:eac3:6"}},
		{"only the short track converted", probeOf("mkv", []worker.VideoStream{timedV}, shortStereoA, coveringA), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2 copy:aac:2"}},
		{"timing unknown on both", probeOf("mkv", []worker.VideoStream{untimedV}, aac2(1)), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"video timing unknown", probeOf("mkv", []worker.VideoStream{untimedV}, lateA), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"audio duration unknown", probeOf("mkv", []worker.VideoStream{timedV}, startOnlyA), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"audio before a late video covers it", probeOf("mkv", []worker.VideoStream{lateVideo}, earlyA), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"late-start audio direct play unaffected", probeOf("mp4", []worker.VideoStream{timedV}, lateA), appleTV(), Options{},
			want{mode: ModeDirect, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"already converted audio unaffected", probeOf("mkv", []worker.VideoStream{timedV}, shortDTS), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:6"}},
		{"already converted audio unaffected without flac", probeOf("mkv", []worker.VideoStream{timedV}, shortDTS), func() Capabilities { c := appleTV(); c.AudioCodecs = []string{"aac", "eac3"}; return c }(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "eac3:eac3:6"}},
		{"early-end flac re-encoded as flac", probeOf("mkv", []worker.VideoStream{timedV}, shortFLAC), appleTV(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:6"}},
		{"early-end flac on a stereo client to aac", probeOf("mkv", []worker.VideoStream{timedV}, shortFLAC), phone(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2"}},

		// Direct-play audio conditions.
		{"second audio chosen forces hls", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1), aac2(2)), phone(), Options{AudioStream: ip(2)},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 2, deliveries: "copy:aac:2 copy:aac:2"}},
		{"default flag picks the audio", probeOf("mp4", []worker.VideoStream{h264()}, firstNotDefault, secondDefault), phone(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 2, deliveries: "copy:aac:2 copy:aac:2"}},
		{"first audio not accepted forces hls", probeOf("mp4", []worker.VideoStream{h264()}, aud(1, "dts", 2)), phone(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "flac:flac:2"}},
		{"first audio over channel cap forces hls", probeOf("mp4", []worker.VideoStream{h264()}, aud(1, "ac3", 6)), phone(), Options{},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "aac:aac:2"}},
		{"bad audio stream", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1)), phone(), Options{AudioStream: ip(0)},
			want{invalidRequest: true}},

		// Prefer.
		{"prefer hls", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1)), phone(), Options{Prefer: PreferHLS},
			want{mode: ModeHLS, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"prefer direct possible", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1)), phone(), Options{Prefer: PreferDirect},
			want{mode: ModeDirect, hdr: "sdr", vrange: "SDR", codecs: "avc1.640028", selected: 1, deliveries: "copy:aac:2"}},
		{"prefer direct impossible", probeOf("mkv", []worker.VideoStream{h264()}, aac2(1)), phone(), Options{Prefer: PreferDirect},
			want{reason: ReasonDirectNotPossible}},
		{"prefer unknown", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1)), phone(), Options{Prefer: "fast"},
			want{invalidRequest: true}},
		{"bad caps", probeOf("mp4", []worker.VideoStream{h264()}, aac2(1)), Capabilities{MaxWidth: -1}, Options{},
			want{invalidRequest: true}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p, err := Decide(c.probe, c.caps, c.opts)
			w := c.want
			if w.invalidRequest {
				if !errors.Is(err, ErrInvalid) {
					t.Fatalf("err = %v, want ErrInvalid", err)
				}
				return
			}
			if w.reason != "" {
				var ue *UnsupportedError
				if !errors.As(err, &ue) || ue.Reason != w.reason || !errors.Is(err, ErrUnsupported) {
					t.Fatalf("err = %v, want unsupported %s", err, w.reason)
				}
				return
			}
			if err != nil {
				t.Fatalf("Decide: %v", err)
			}
			if p.Mode != w.mode || p.Video.HDR != w.hdr || p.Video.VideoRange != w.vrange || p.Video.Codecs != w.codecs ||
				p.Video.SupplementalCodecs != w.suppl || p.Video.TagHVC1 != w.tagHVC1 || p.SelectedAudio != w.selected {
				t.Fatalf("plan = mode %s hdr %s range %s codecs %s suppl %s hvc1 %v sel %d; want %+v",
					p.Mode, p.Video.HDR, p.Video.VideoRange, p.Video.Codecs, p.Video.SupplementalCodecs, p.Video.TagHVC1, p.SelectedAudio, w)
			}
			got := ""
			for i, a := range p.Audio {
				if i > 0 {
					got += " "
				}
				got += fmt.Sprintf("%s:%s:%d", a.Delivery, a.OutCodec, a.OutChannels)
				if a.Selected != (a.Stream == w.selected) {
					t.Fatalf("audio %d selected = %v", a.Stream, a.Selected)
				}
			}
			if got != w.deliveries {
				t.Fatalf("audio = %q, want %q", got, w.deliveries)
			}
		})
	}
}

func TestCodecStrings(t *testing.T) {
	cases := []struct {
		v    worker.VideoStream
		want string
	}{
		{worker.VideoStream{Codec: "h264", Profile: "Main", Level: 31}, "avc1.4D401F"},
		{worker.VideoStream{Codec: "h264", Profile: "Constrained Baseline", Level: 30}, "avc1.42E01E"},
		{worker.VideoStream{Codec: "h264", Profile: "High", Level: 51}, "avc1.640033"},
		{worker.VideoStream{Codec: "h264", Profile: "High 10", Level: 41}, "avc1.6E0029"},
		{worker.VideoStream{Codec: "h264", Profile: "", Width: 1280, Height: 720}, "avc1.64001F"},
		{worker.VideoStream{Codec: "hevc", Profile: "Main", Level: 93}, "hvc1.1.6.L93.90"},
		{worker.VideoStream{Codec: "hevc", Profile: "Main 10", Level: 153}, "hvc1.2.4.L153.90"},
		{worker.VideoStream{Codec: "hevc", Profile: "Rext", Level: 120}, "hvc1.4.10.L120.90"},
		{worker.VideoStream{Codec: "hevc", Width: 3840, Height: 2160, BitDepth: 10}, "hvc1.2.4.L153.90"},
		{worker.VideoStream{Codec: "av1", Profile: "Main", Level: 8}, "av01.0.08M.08"},
	}
	for _, c := range cases {
		depth := c.v.BitDepth
		if depth == 0 {
			depth = 8
		}
		if got, _ := videoCodecStrings(c.v, depth, false); got != c.want {
			t.Errorf("%+v: %s, want %s", c.v, got, c.want)
		}
	}
	// A missing Dolby Vision level is guessed from size and rate.
	v := dv(5, 0)
	v.DVLevel = 0
	if got, _ := videoCodecStrings(v, 10, true); got != "dvh1.05.06" {
		t.Errorf("dv level guess: %s", got)
	}
	for _, c := range []struct{ codec, delivery, profile, want string }{
		{"aac", DeliveryCopy, "LC", "mp4a.40.2"}, {"aac", DeliveryCopy, "HE-AAC", "mp4a.40.5"},
		{"aac", DeliveryCopy, "HE-AACv2", "mp4a.40.29"}, {"aac", DeliveryAAC, "HE-AAC", "mp4a.40.2"},
		{"ac3", DeliveryCopy, "", "ac-3"}, {"eac3", DeliveryEAC3, "", "ec-3"}, {"alac", DeliveryCopy, "", "alac"},
		{"flac", DeliveryCopy, "", "fLaC"}, {"mp3", DeliveryCopy, "", "mp4a.40.34"},
	} {
		if got := audioCodecString(c.codec, c.delivery, c.profile); got != c.want {
			t.Errorf("%s/%s: %s, want %s", c.codec, c.profile, got, c.want)
		}
	}
}

func TestSubtitleTracks(t *testing.T) {
	p := &worker.ProbeResult{Subtitles: []worker.SubtitleStream{
		{Index: 3, Codec: "subrip", Text: true, Language: "eng"},
		{Index: 4, Codec: "hdmv_pgs_subtitle", Text: false, Language: "eng"},
		{Index: 5, Codec: "ass", Text: true, Language: "fra", Forced: true},
	}}
	tracks := SubtitleTracks(p, []ExternalSubtitle{
		{ID: "11111111-1111-4111-8111-111111111111", Format: "srt", Language: "de", SDH: true},
		{ID: "22222222-2222-4222-8222-222222222222", Format: "sup"},
	})
	got := ""
	for _, s := range tracks {
		got += fmt.Sprintf("%s:%v ", s.Key, s.Deliverable)
	}
	want := "e3:true e4:false e5:true x11111111-1111-4111-8111-111111111111:true x22222222-2222-4222-8222-222222222222:false "
	if got != want {
		t.Fatalf("tracks = %q\nwant %q", got, want)
	}
}

// TestSubtitleTracksBeyondWorkerCap: the file's one conversion call carries
// at most worker.MaxSubtitleStreams tracks (the lowest stream indexes), so
// embedded text tracks past them are listed but not deliverable, whatever
// order the probe lists them in; bitmap tracks among them do not count and
// external files are not affected.
func TestSubtitleTracksBeyondWorkerCap(t *testing.T) {
	const extra = 5
	p := &worker.ProbeResult{}
	// Listed in reverse order, with a bitmap track every tenth index.
	for i := worker.MaxSubtitleStreams + extra + 10; i >= 1; i-- {
		if i%10 == 0 {
			p.Subtitles = append(p.Subtitles, worker.SubtitleStream{Index: i, Codec: "hdmv_pgs_subtitle"})
			continue
		}
		p.Subtitles = append(p.Subtitles, worker.SubtitleStream{Index: i, Codec: "subrip", Text: true})
	}
	tracks := SubtitleTracks(p, []ExternalSubtitle{{ID: "11111111-1111-4111-8111-111111111111", Format: "srt"}})
	var textIdx []int
	for _, s := range p.Subtitles {
		if s.Text {
			textIdx = append(textIdx, s.Index)
		}
	}
	slices.Sort(textIdx)
	allowed := map[int]bool{}
	for _, i := range textIdx[:worker.MaxSubtitleStreams] {
		allowed[i] = true
	}
	deliverable := 0
	for _, tr := range tracks {
		if tr.External {
			if !tr.Deliverable {
				t.Errorf("external %s not deliverable", tr.Key)
			}
			continue
		}
		if want := allowed[*tr.Stream]; tr.Deliverable != want {
			t.Errorf("%s (%s): deliverable %v, want %v", tr.Key, tr.Format, tr.Deliverable, want)
		}
		if tr.Deliverable {
			deliverable++
		}
	}
	if deliverable != worker.MaxSubtitleStreams {
		t.Fatalf("%d embedded tracks deliverable, want %d", deliverable, worker.MaxSubtitleStreams)
	}
	if len(textIdx) <= worker.MaxSubtitleStreams {
		t.Fatalf("the probe has only %d text tracks; the test needs more than %d", len(textIdx), worker.MaxSubtitleStreams)
	}
}

// TestFLACDelivery: the bit-rate estimate and the switch after a refused
// copy for FLAC renditions.
func TestFLACDelivery(t *testing.T) {
	truehd := aud(1, "truehd", 8)
	truehd.BitRate = 4_000_000
	p, err := Decide(probeOf("mkv", []worker.VideoStream{h264()}, truehd, aud(2, "dts", 6)), appleTV(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	// Source rate plus 10% when known, else 700 kb/s a channel.
	if got := p.Audio[0].BitRate; got != 4_400_000 {
		t.Errorf("truehd as flac: %d b/s, want 4400000", got)
	}
	if got := p.Audio[1].BitRate; got != 6*700_000 {
		t.Errorf("dts without a bit rate as flac: %d b/s, want %d", got, 6*700_000)
	}
	if p.Audio[0].Codecs != "fLaC" {
		t.Errorf("codecs %q", p.Audio[0].Codecs)
	}
	// Folded down by the client's channel cap: the source rate says
	// nothing about the result.
	c := appleTV()
	c.MaxAudioChannels = 6
	p, err = Decide(probeOf("mkv", []worker.VideoStream{h264()}, truehd), c, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Audio[0].BitRate; p.Audio[0].OutChannels != 6 || got != 6*700_000 {
		t.Errorf("truehd folded to %d channels: %d b/s", p.Audio[0].OutChannels, got)
	}
	// A copied FLAC track the worker refuses (its audio does not cover the
	// video) is re-encoded as FLAC for a client that takes FLAC.
	p, err = Decide(probeOf("mkv", []worker.VideoStream{h264()}, aud(1, "flac", 6)), appleTV(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Audio[0].Delivery != DeliveryCopy {
		t.Fatalf("flac source delivered as %s, want copy", p.Audio[0].Delivery)
	}
	convertAudio(&p.Audio[0], appleTV())
	if a := p.Audio[0]; a.Delivery != DeliveryFLAC || a.OutChannels != 6 || a.Codecs != "fLaC" || a.BitRate != 6*700_000 {
		t.Errorf("after the switch: %s %d ch %q %d b/s", a.Delivery, a.OutChannels, a.Codecs, a.BitRate)
	}
}
