package playback

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// The device profiles of the brief (the same ones cuemarkdctl claims).
func xProfiles() map[string]Capabilities {
	std := []string{"aac", "ac3", "eac3", "alac", "flac", "mp3"}
	return map[string]Capabilities{
		"iphone": {VideoCodecs: []string{"h264", "hevc"}, HDR: []string{"sdr", "hdr10", "hlg", "dolby_vision"},
			MaxWidth: 3840, MaxHeight: 2160, AudioCodecs: std, MaxAudioChannels: 6, Containers: []string{"mp4", "mov"}},
		"mac": {VideoCodecs: []string{"h264", "hevc", "av1"}, HDR: []string{"sdr", "hdr10", "hlg", "dolby_vision"},
			MaxWidth: 7680, MaxHeight: 4320, AudioCodecs: append(append([]string{}, std...), "opus"), MaxAudioChannels: 8, Containers: []string{"mp4", "mov"}},
		"appletv-hd": {VideoCodecs: []string{"h264"}, HDR: []string{"sdr"}, MaxWidth: 1920, MaxHeight: 1080,
			MaxVideoBitRate: 40_000_000, AudioCodecs: []string{"aac", "ac3", "eac3", "alac", "mp3"}, MaxAudioChannels: 6, Containers: []string{"mp4", "mov"}},
		"appletv-4k": {VideoCodecs: []string{"h264", "hevc"}, HDR: []string{"sdr", "hdr10", "hdr10plus", "hlg", "dolby_vision"},
			MaxWidth: 3840, MaxHeight: 2160, AudioCodecs: std, MaxAudioChannels: 8, Containers: []string{"mp4", "mov"}},
		"limited": {VideoCodecs: []string{"h264"}, HDR: []string{"sdr"}, MaxWidth: 1920, MaxHeight: 1080,
			AudioCodecs: []string{"aac"}, MaxAudioChannels: 2, Containers: []string{"mp4"}},
	}
}

func xH264(w, h int) worker.VideoStream {
	return worker.VideoStream{Index: 0, Codec: "h264", Profile: "High", Level: 40, Width: w, Height: h, FrameRate: 24,
		BitDepth: 8, HDR: "sdr", CodecTag: "avc1", BitRate: 8_000_000, Default: true}
}

func xHEVC(w, h int, hdr, tag string) worker.VideoStream {
	return worker.VideoStream{Index: 0, Codec: "hevc", Profile: "Main 10", Level: 150, Width: w, Height: h, FrameRate: 24,
		BitDepth: 10, HDR: hdr, CodecTag: tag, BitRate: 20_000_000, Default: true}
}

func xAudio(idx int, codec string, ch int, def bool) worker.AudioStream {
	return worker.AudioStream{Index: idx, Codec: codec, Channels: ch, BitRate: 192_000, Language: "en", Default: def}
}

func xProbe(container string, v worker.VideoStream, a ...worker.AudioStream) *worker.ProbeResult {
	return &worker.ProbeResult{Container: container, DurationMS: 3_600_000, Video: []worker.VideoStream{v}, Audio: a}
}

// TestXDecisionTable is the fixture-like probes against the device profiles
// of the brief, with the outcomes worked out by hand from the brief's rules.
func TestXDecisionTable(t *testing.T) {
	dv5 := xHEVC(3840, 2160, "dolby_vision", "dvh1")
	dv5.DVProfile, dv5.DVLevel = 5, 10
	dv81 := xHEVC(3840, 2160, "dolby_vision", "dvh1")
	dv81.DVProfile, dv81.DVLevel, dv81.DVBLCompatID = 8, 10, 1
	dv84 := dv81
	dv84.DVBLCompatID = 4
	dv82 := dv81
	dv82.DVBLCompatID = 2
	interlaced := xH264(1920, 1080)
	interlaced.Interlaced = true
	deep := xH264(1920, 1080)
	deep.BitDepth = 12
	av1 := xH264(1920, 1080)
	av1.Codec = "av1"
	hlg := xHEVC(3840, 2160, "hlg", "hvc1")

	const (
		D = "direct"
		H = "hls"
		T = "transcode" // HLS with the video transcoded
		U = "unsupported"
	)
	cases := []struct {
		name  string
		probe *worker.ProbeResult
		want  map[string]string
		// audio is the delivery of the selected stream per profile in HLS mode, "" = do not check.
		audio map[string]string
	}{
		{"mp4 h264 1080p aac", xProbe("mp4", xH264(1920, 1080), xAudio(1, "aac", 2, true)),
			map[string]string{"iphone": D, "mac": D, "appletv-hd": D, "appletv-4k": D, "limited": D}, nil},
		{"mkv h264 1080p aac", xProbe("mkv", xH264(1920, 1080), xAudio(1, "aac", 2, true)),
			map[string]string{"iphone": H, "mac": H, "appletv-hd": H, "appletv-4k": H, "limited": H},
			map[string]string{"iphone": "copy", "limited": "copy"}},
		{"mp4 hevc hvc1 4K hdr10 eac3 6ch", xProbe("mp4", xHEVC(3840, 2160, "hdr10", "hvc1"), xAudio(1, "eac3", 6, true)),
			map[string]string{"iphone": D, "mac": D, "appletv-hd": U, "appletv-4k": D, "limited": U}, nil},
		{"mp4 hevc hev1 4K sdr", xProbe("mp4", xHEVC(3840, 2160, "sdr", "hev1"), xAudio(1, "aac", 2, true)),
			map[string]string{"iphone": H, "mac": H, "appletv-hd": T, "appletv-4k": H, "limited": T}, nil},
		{"mkv hevc hdr10 dts 6ch", xProbe("mkv", xHEVC(3840, 2160, "hdr10", "hvc1"), xAudio(1, "dts", 6, true)),
			map[string]string{"iphone": H, "mac": H, "appletv-hd": U, "appletv-4k": H, "limited": U},
			map[string]string{"iphone": "flac", "mac": "flac", "appletv-4k": "flac"}},
		{"mp4 h264 ac3 6ch", xProbe("mp4", xH264(1920, 1080), xAudio(1, "ac3", 6, true)),
			map[string]string{"iphone": D, "mac": D, "appletv-hd": D, "appletv-4k": D, "limited": H},
			map[string]string{"limited": "aac"}},
		{"mp4 dv profile 5", xProbe("mp4", dv5, xAudio(1, "eac3", 6, true)),
			map[string]string{"iphone": D, "mac": D, "appletv-hd": U, "appletv-4k": D, "limited": U}, nil},
		{"mp4 dv profile 8.1 (hdr10 base)", xProbe("mp4", dv81, xAudio(1, "eac3", 6, true)),
			map[string]string{"iphone": D, "mac": D, "appletv-hd": U, "appletv-4k": D, "limited": U}, nil},
		{"mp4 dv profile 8.4 (hlg base)", xProbe("mp4", dv84, xAudio(1, "eac3", 6, true)),
			map[string]string{"iphone": D, "appletv-4k": D, "appletv-hd": U}, nil},
		{"mp4 dv profile 8.2 (sdr base) on h264-only limited", xProbe("mp4", dv82, xAudio(1, "aac", 2, true)),
			map[string]string{"limited": T}, nil},
		{"interlaced", xProbe("mp4", interlaced, xAudio(1, "aac", 2, true)),
			map[string]string{"iphone": T, "mac": T, "appletv-hd": T, "appletv-4k": T, "limited": T}, nil},
		{"12 bit", xProbe("mp4", deep, xAudio(1, "aac", 2, true)),
			map[string]string{"iphone": T, "mac": T, "appletv-hd": T, "appletv-4k": T, "limited": T}, nil},
		{"av1 mkv", xProbe("mkv", av1, xAudio(1, "aac", 2, true)),
			map[string]string{"iphone": T, "mac": H, "appletv-hd": T, "appletv-4k": T, "limited": T}, nil},
		{"mp4 hlg hevc", xProbe("mp4", hlg, xAudio(1, "aac", 2, true)),
			map[string]string{"iphone": D, "mac": D, "appletv-4k": D, "appletv-hd": U}, nil},
		{"mp4 h264 opus", xProbe("mp4", xH264(1920, 1080), xAudio(1, "opus", 2, true)),
			map[string]string{"iphone": H, "mac": D, "limited": H},
			map[string]string{"iphone": "aac", "limited": "aac"}},
		{"mp4 no audio", xProbe("mp4", xH264(1920, 1080)),
			map[string]string{"iphone": D, "limited": D, "appletv-hd": D}, nil},
		{"mkv truehd 8ch", xProbe("mkv", xH264(1920, 1080), xAudio(1, "truehd", 8, true)),
			map[string]string{"mac": H, "appletv-4k": H, "iphone": H, "appletv-hd": H, "limited": H},
			map[string]string{"mac": "flac", "appletv-4k": "flac", "iphone": "flac", "appletv-hd": "eac3", "limited": "aac"}},
		{"mkv flac 2ch", xProbe("mkv", xH264(1920, 1080), xAudio(1, "flac", 2, true)),
			map[string]string{"iphone": H, "limited": H},
			map[string]string{"iphone": "copy", "limited": "aac"}},
		{"mov container h264", xProbe("mov", xH264(1920, 1080), xAudio(1, "aac", 2, true)),
			map[string]string{"iphone": D, "limited": H}, nil}, // limited accepts mp4 only
		{"mp4 4K h264 on a 1080p device", xProbe("mp4", xH264(3840, 2160), xAudio(1, "aac", 2, true)),
			map[string]string{"appletv-hd": T, "limited": T, "iphone": D}, nil},
		{"portrait 1080x1920 on a 1080p device", xProbe("mp4", xH264(1080, 1920), xAudio(1, "aac", 2, true)),
			map[string]string{"limited": D, "appletv-hd": D}, nil},
		{"h264 over the bit rate cap", xProbe("mp4", func() worker.VideoStream { v := xH264(1920, 1080); v.BitRate = 41_000_000; return v }(), xAudio(1, "aac", 2, true)),
			map[string]string{"appletv-hd": T, "iphone": D}, nil},
		{"two audio streams, default second", xProbe("mp4", xH264(1920, 1080), xAudio(1, "aac", 2, false), xAudio(2, "aac", 2, true)),
			map[string]string{"iphone": H, "limited": H}, nil},
	}
	profs := xProfiles()
	for _, c := range cases {
		for name, want := range c.want {
			t.Run(c.name+"/"+name, func(t *testing.T) {
				plan, err := Decide(c.probe, profs[name], Options{})
				if want == U {
					if err == nil {
						t.Fatalf("decided %s, want an unsupported error", plan.Mode)
					}
					if _, ok := err.(*UnsupportedError); !ok {
						t.Fatalf("error %T %v, want *UnsupportedError", err, err)
					}
					return
				}
				if err != nil {
					t.Fatalf("Decide: %v", err)
				}
				got := plan.Mode
				if plan.Transcoded() {
					got = T
					if plan.Mode != ModeHLS {
						t.Fatalf("transcoded in mode %s", plan.Mode)
					}
				}
				if got != want {
					t.Fatalf("mode %s, want %s", got, want)
				}
				if wa := c.audio[name]; wa != "" && plan.Mode == ModeHLS {
					var got string
					for _, a := range plan.Audio {
						if a.Selected {
							got = a.Delivery
							if a.Delivery == DeliveryEAC3 && a.OutChannels != min(a.Channels, 6, profs[name].MaxAudioChannels) {
								t.Errorf("eac3 channels %d", a.OutChannels)
							}
							if a.Delivery == DeliveryFLAC && a.OutChannels != min(a.Channels, 8, profs[name].MaxAudioChannels) {
								t.Errorf("flac channels %d", a.OutChannels)
							}
							if a.Delivery == DeliveryAAC && a.OutChannels > 2 {
								t.Errorf("aac channels %d", a.OutChannels)
							}
						}
					}
					if got != wa {
						t.Fatalf("selected audio delivery %q, want %q", got, wa)
					}
				}
				if plan.Mode == ModeHLS && plan.Video.Codec == "hevc" && !plan.Video.TagHVC1 {
					t.Error("hevc in HLS without tag_hvc1")
				}
			})
		}
	}
}

// TestXDecisionDVPlaysAsBase checks a Dolby Vision profile 8 stream on a
// client without Dolby Vision is delivered as its base layer's range.
func TestXDecisionDVPlaysAsBase(t *testing.T) {
	v := xHEVC(3840, 2160, "dolby_vision", "dvh1")
	v.DVProfile, v.DVBLCompatID = 8, 1
	caps := xProfiles()["appletv-4k"]
	caps.HDR = []string{"sdr", "hdr10"}
	plan, err := Decide(xProbe("mp4", v, xAudio(1, "eac3", 6, true)), caps, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if plan.Video.HDR != "hdr10" || plan.Video.VideoRange != "PQ" {
		t.Fatalf("delivered %s/%s, want hdr10/PQ", plan.Video.HDR, plan.Video.VideoRange)
	}
	if strings.HasPrefix(plan.Video.Codecs, "dvh1") || plan.Video.SupplementalCodecs != "" {
		t.Errorf("Dolby Vision signalled to a client without it: %q %q", plan.Video.Codecs, plan.Video.SupplementalCodecs)
	}
	v.DVBLCompatID = 4
	caps.HDR = []string{"sdr", "hlg"}
	plan, err = Decide(xProbe("mp4", v, xAudio(1, "eac3", 6, true)), caps, Options{})
	if err != nil || plan.Video.HDR != "hlg" || plan.Video.VideoRange != "HLG" {
		t.Fatalf("profile 8.4: %+v %v", plan.Video, err)
	}
	// Profile 5 never plays as anything else.
	v.DVProfile, v.DVBLCompatID = 5, 0
	caps.HDR = []string{"sdr", "hdr10", "hlg"}
	if _, err := Decide(xProbe("mp4", v, xAudio(1, "eac3", 6, true)), caps, Options{}); err == nil {
		t.Fatal("profile 5 played on a client without Dolby Vision")
	}
}

// TestXDecisionForcing checks prefer=direct and prefer=hls.
func TestXDecisionForcing(t *testing.T) {
	profs := xProfiles()
	mkv := xProbe("mkv", xH264(1920, 1080), xAudio(1, "aac", 2, true))
	if _, err := Decide(mkv, profs["iphone"], Options{Prefer: PreferDirect}); err == nil {
		t.Fatal("prefer=direct on a file that cannot play directly succeeded")
	} else if _, ok := err.(*UnsupportedError); !ok {
		t.Fatalf("error %T, want *UnsupportedError", err)
	}
	mp4 := xProbe("mp4", xH264(1920, 1080), xAudio(1, "aac", 2, true))
	p, err := Decide(mp4, profs["iphone"], Options{Prefer: PreferHLS})
	if err != nil || p.Mode != ModeHLS {
		t.Fatalf("prefer=hls: %v %v", p.Mode, err)
	}
	// Forcing hls does not make an uncopyable video copyable.
	if _, err := Decide(mp4, profs["mac"], Options{Prefer: "bogus"}); err == nil {
		t.Fatal("unknown prefer accepted")
	} else if _, ok := err.(*InvalidError); !ok {
		t.Fatalf("error %T, want *InvalidError", err)
	}
	// An audio stream that does not exist.
	bad := 99
	if _, err := Decide(mp4, profs["iphone"], Options{AudioStream: &bad}); err == nil {
		t.Fatal("unknown audio stream accepted")
	}
	// A chosen audio stream that is not the first forces HLS.
	two := xProbe("mp4", xH264(1920, 1080), xAudio(1, "aac", 2, true), xAudio(2, "aac", 2, false))
	second := 2
	p, err = Decide(two, profs["iphone"], Options{AudioStream: &second})
	if err != nil || p.Mode != ModeHLS || p.SelectedAudio != 2 {
		t.Fatalf("second audio: %v %v %d", p.Mode, err, p.SelectedAudio)
	}
	// With a stream index of a *video or subtitle* stream.
	vidIdx := 0
	if _, err := Decide(two, profs["iphone"], Options{AudioStream: &vidIdx}); err == nil {
		t.Fatal("a video stream index was accepted as the audio stream")
	}
}

// TestXDecisionHostileProbes feeds absurd probes: nothing may panic and an
// accepted plan must be usable (playlists render without invalid values).
func TestXDecisionHostileProbes(t *testing.T) {
	caps := xProfiles()["appletv-4k"]
	big := int(^uint(0) >> 1)
	cases := map[string]*worker.ProbeResult{
		"no video":          {Container: "mp4"},
		"zero dimensions":   xProbe("mp4", xH264(0, 0), xAudio(1, "aac", 2, true)),
		"negative dims":     xProbe("mp4", xH264(-1, -1), xAudio(1, "aac", 2, true)),
		"huge dims":         xProbe("mp4", xH264(big, big), xAudio(1, "aac", 2, true)),
		"zero channels":     xProbe("mp4", xH264(1920, 1080), xAudio(1, "aac", 0, true)),
		"negative channels": xProbe("mp4", xH264(1920, 1080), xAudio(1, "aac", -5, true)),
		"negative bitrate":  xProbe("mkv", func() worker.VideoStream { v := xH264(1920, 1080); v.BitRate = -1; return v }(), xAudio(1, "aac", 2, true)),
		"zero duration":     {Container: "mkv", Video: []worker.VideoStream{xH264(1920, 1080)}, Audio: []worker.AudioStream{xAudio(1, "aac", 2, true)}},
		"negative duration": {Container: "mkv", DurationMS: -5, Video: []worker.VideoStream{xH264(1920, 1080)}},
		"empty codec":       xProbe("mkv", worker.VideoStream{Width: 1920, Height: 1080}, worker.AudioStream{Index: 1}),
		"nan-ish rate":      xProbe("mkv", func() worker.VideoStream { v := xH264(1920, 1080); v.FrameRate = -1; return v }()),
		"bad level":         xProbe("mkv", func() worker.VideoStream { v := xH264(1920, 1080); v.Level = -50; return v }()),
		"dv no profile":     xProbe("mkv", xHEVC(3840, 2160, "dolby_vision", "dvh1")),
		"unknown hdr":       xProbe("mkv", xHEVC(3840, 2160, "hdr20", "hvc1")),
		"upper case codec":  xProbe("mkv", func() worker.VideoStream { v := xH264(1920, 1080); v.Codec = "H264"; return v }()),
	}
	for name, probe := range cases {
		t.Run(name, func(t *testing.T) {
			plan, err := Decide(probe, caps, Options{Prefer: PreferHLS})
			if err != nil {
				return
			}
			master := string(MasterPlaylist(plan))
			if strings.Contains(master, "RESOLUTION=0x") || strings.Contains(master, "x0,") || strings.Contains(master, "RESOLUTION=-") {
				t.Errorf("master playlist carries an invalid RESOLUTION:\n%s", master)
			}
			if strings.Contains(master, "CHANNELS=\"-") || strings.Contains(master, "BANDWIDTH=-") || strings.Contains(master, "FRAME-RATE=-") {
				t.Errorf("master playlist carries a negative value:\n%s", master)
			}
			if strings.Contains(master, "CODECS=\"\"") || strings.Contains(master, "CODECS=\",") {
				t.Errorf("empty codec string:\n%s", master)
			}
		})
	}
}

// TestXDecisionZeroDimensionsRefused documents the expectation that a video
// stream with no picture size is not copied into an HLS master with
// RESOLUTION=0x0 (invalid for HLS players).
func TestXDecisionZeroDimensionsRefused(t *testing.T) {
	plan, err := Decide(xProbe("mkv", xH264(0, 0), xAudio(1, "aac", 2, true)), xProfiles()["appletv-4k"], Options{})
	if err != nil {
		return
	}
	if m := string(MasterPlaylist(plan)); strings.Contains(m, "RESOLUTION=0x0") {
		t.Fatalf("master playlist has RESOLUTION=0x0:\n%s", m)
	}
}

// TestXCodecStrings checks the RFC 6381 strings against known good values.
func TestXCodecStrings(t *testing.T) {
	type tc struct {
		name string
		v    worker.VideoStream
		dv   bool
		want string
		supp string
	}
	mk := func(codec, profile string, level, depth int, tag string) worker.VideoStream {
		return worker.VideoStream{Codec: codec, Profile: profile, Level: level, Width: 1920, Height: 1080, BitDepth: depth, CodecTag: tag, FrameRate: 24}
	}
	dv := func(p, l, c int) worker.VideoStream {
		v := mk("hevc", "Main 10", 150, 10, "dvh1")
		v.Width, v.Height, v.DVProfile, v.DVLevel, v.DVBLCompatID = 3840, 2160, p, l, c
		return v
	}
	// The probe's HEVC configuration, read from the stream, wins over
	// every assumption: the non-packed flag (B0), the High tier, flags
	// beyond the profile's and a level the probe's level field disagrees
	// with.
	withConfig := func(v worker.VideoStream, c worker.HEVCConfig) worker.VideoStream {
		v.HEVC = &c
		return v
	}
	b0 := worker.HEVCConfig{ProfileIDC: 2, Compatibility: 1 << 29, Constraints: 0xB0 << 40, LevelIDC: 153}
	high := worker.HEVCConfig{Tier: 1, ProfileIDC: 1, Compatibility: 1<<30 | 1<<29, Constraints: 0x90 << 40, LevelIDC: 120}
	dvB0 := dv(8, 9, 1)
	cases := []tc{
		{"hevc config b0", withConfig(mk("hevc", "Main 10", 150, 10, "hvc1"), b0), false, "hvc1.2.4.L153.B0", ""},
		{"hevc config high tier", withConfig(mk("hevc", "Main", 120, 8, "hev1"), high), false, "hvc1.1.6.H120.90", ""},
		{"hevc config rext", withConfig(mk("hevc", "Rext", 60, 8, "hvc1"),
			worker.HEVCConfig{ProfileIDC: 4, Compatibility: 1 << 27, Constraints: 0x9E08 << 32, LevelIDC: 60}), false, "hvc1.4.10.L60.9E.8", ""},
		{"dv 8.1 with config", withConfig(dvB0, b0), true, "hvc1.2.4.L153.B0", "dvh1.08.09/db1p"},
		{"avc high 4.0", mk("h264", "High", 40, 8, "avc1"), false, "avc1.640028", ""},
		{"avc main 3.1", mk("h264", "Main", 31, 8, "avc1"), false, "avc1.4D401F", ""},
		{"avc constrained baseline 3.0", mk("h264", "Constrained Baseline", 30, 8, "avc1"), false, "avc1.42E01E", ""},
		{"avc baseline 3.0", mk("h264", "Baseline", 30, 8, "avc1"), false, "avc1.42001E", ""},
		{"avc high 5.1", mk("h264", "High", 51, 8, "avc1"), false, "avc1.640033", ""},
		{"avc high 10 4.1", mk("h264", "High 10", 41, 10, "avc1"), false, "avc1.6E0029", ""},
		{"hevc main 4.0 (120)", mk("hevc", "Main", 120, 8, "hvc1"), false, "hvc1.1.6.L120.90", ""},
		{"hevc main10 5.1 (153)", mk("hevc", "Main 10", 153, 10, "hvc1"), false, "hvc1.2.4.L153.90", ""},
		{"hevc main10 5.0 (150)", mk("hevc", "Main 10", 150, 10, "hvc1"), false, "hvc1.2.4.L150.90", ""},
		{"dv profile 5 level 6", dv(5, 6, 0), true, "dvh1.05.06", ""},
		{"dv profile 8.1 level 9", dv(8, 9, 1), true, "hvc1.2.4.L150.90", "dvh1.08.09/db1p"},
		{"dv profile 8.4", dv(8, 6, 4), true, "hvc1.2.4.L150.90", "dvh1.08.06/db4h"},
		{"dv profile 8.2", dv(8, 6, 2), true, "hvc1.2.4.L150.90", "dvh1.08.06/db2g"},
		{"av1 main 8-bit 1080p", mk("av1", "Main", 8, 8, ""), false, "av01.0.08M.08", ""},
		{"av1 10-bit", mk("av1", "Main", 12, 10, ""), false, "av01.0.12M.10", ""},
		{"vp9 profile 0", mk("vp9", "Profile 0", 0, 8, ""), false, "vp09.00.40.08", ""},
	}
	for _, c := range cases {
		depth := c.v.BitDepth
		got, supp := videoCodecStrings(c.v, depth, c.dv)
		if got != c.want || supp != c.supp {
			t.Errorf("%s: CODECS %q SUPPLEMENTAL %q, want %q %q", c.name, got, supp, c.want, c.supp)
		}
	}
	audio := []struct{ codec, delivery, profile, want string }{
		{"aac", DeliveryCopy, "LC", "mp4a.40.2"},
		{"aac", DeliveryAAC, "", "mp4a.40.2"},
		{"aac", DeliveryCopy, "HE-AAC", "mp4a.40.5"},
		{"aac", DeliveryCopy, "HE-AACv2", "mp4a.40.29"},
		{"ac3", DeliveryCopy, "", "ac-3"},
		{"eac3", DeliveryEAC3, "", "ec-3"},
		{"alac", DeliveryCopy, "", "alac"},
		{"flac", DeliveryCopy, "", "fLaC"},
		{"mp3", DeliveryCopy, "", "mp4a.40.34"},
	}
	for _, a := range audio {
		if got := audioCodecString(a.codec, a.delivery, a.profile); got != a.want {
			t.Errorf("audio %s/%s/%s = %q, want %q", a.codec, a.delivery, a.profile, got, a.want)
		}
	}
}

// TestXDecideMaxChannelsDefault: max_audio_channels 0 means 2.
func TestXDecideMaxChannelsDefault(t *testing.T) {
	caps := xProfiles()["iphone"]
	caps.MaxAudioChannels = 0
	p, err := Decide(xProbe("mp4", xH264(1920, 1080), xAudio(1, "ac3", 6, true)), caps, Options{})
	if err != nil || p.Mode != ModeHLS {
		t.Fatalf("%v %v", p.Mode, err)
	}
	for _, a := range p.Audio {
		if a.Delivery != DeliveryAAC || a.OutChannels != 2 {
			t.Errorf("%+v", a)
		}
	}
}

// TestXDecideMP3NeverCopiedInHLS: AVFoundation will not load copied MP3
// in fMP4, so MP3 in HLS is converted even for a client that lists mp3,
// while direct play still hands it over as it is.
func TestXDecideMP3NeverCopiedInHLS(t *testing.T) {
	caps := xProfiles()["iphone"]
	if !slices.Contains(caps.AudioCodecs, "mp3") {
		t.Fatal("profile does not list mp3")
	}
	p, err := Decide(xProbe("avi", xH264(1920, 1080), xAudio(1, "mp3", 2, true)), caps, Options{})
	if err != nil || p.Mode != ModeHLS {
		t.Fatalf("%v %v", p.Mode, err)
	}
	if len(p.Audio) != 1 || p.Audio[0].Delivery != DeliveryAAC || p.Audio[0].OutCodec != "aac" {
		t.Errorf("mp3 in HLS: %+v", p.Audio)
	}
	p, err = Decide(xProbe("mp4", xH264(1920, 1080), xAudio(1, "mp3", 2, true)), caps, Options{})
	if err != nil || p.Mode != ModeDirect {
		t.Errorf("mp3 in mp4 direct: %v %v", p.Mode, err)
	}
}

// TestXDecideNoMutation: Decide must not alter the caller's capabilities.
func TestXDecideNoMutation(t *testing.T) {
	caps := xProfiles()["iphone"]
	caps.HDR = []string{"hdr10"}
	before, _ := json.Marshal(caps)
	if _, err := Decide(xProbe("mp4", xH264(1920, 1080), xAudio(1, "aac", 2, true)), caps, Options{}); err != nil {
		t.Fatal(err)
	}
	after, _ := json.Marshal(caps)
	if string(before) != string(after) {
		t.Fatalf("capabilities changed: %s -> %s", before, after)
	}
}

func FuzzXDecide(f *testing.F) {
	pr, _ := json.Marshal(xProbe("mp4", xH264(1920, 1080), xAudio(1, "aac", 2, true)))
	pk, _ := json.Marshal(xProfiles()["iphone"])
	f.Add(pk, pr, "auto", -1)
	f.Add([]byte(`{}`), []byte(`{}`), "", 0)
	f.Add([]byte(`{"video_codecs":["h264"],"max_audio_channels":-1}`), []byte(`{"video":[{}],"audio":[{}]}`), "hls", 0)
	f.Fuzz(func(t *testing.T, capsJSON, probeJSON []byte, prefer string, audio int) {
		var caps Capabilities
		if json.Unmarshal(capsJSON, &caps) != nil {
			return
		}
		var probe worker.ProbeResult
		if json.Unmarshal(probeJSON, &probe) != nil {
			return
		}
		var a *int
		if audio >= 0 {
			a = &audio
		}
		plan, err := Decide(&probe, caps, Options{AudioStream: a, Prefer: prefer})
		if err != nil {
			return
		}
		if plan.Mode != ModeDirect && plan.Mode != ModeHLS {
			t.Fatalf("mode %q", plan.Mode)
		}
		_ = MasterPlaylist(plan)
		plan.Subtitles = SubtitleTracks(&probe, nil)
		_ = MasterPlaylist(plan)
		if _, err := json.Marshal(plan); err != nil {
			t.Fatalf("plan not encodable: %v", err)
		}
	})
}

func FuzzXCapabilitiesAndSegments(f *testing.F) {
	f.Add([]byte(`{"video_codecs":["h264"],"audio_codecs":["aac"],"max_width":1,"max_height":1,"max_audio_channels":2}`), int64(1000), int64(0))
	f.Fuzz(func(t *testing.T, b []byte, a, c int64) {
		var caps Capabilities
		if json.Unmarshal(b, &caps) == nil {
			_ = caps.Validate()
			_ = caps.normalized()
		}
		if a < 0 {
			a = -a
		}
		if c < 0 {
			c = -c
		}
		if a < 0 || c < 0 {
			return
		}
		a, c = a%1_000_000_000, c%1_000_000_000
		_, _ = PlanSegments([]int64{0, a % 100_000, a, a + c}, c)
	})
}
