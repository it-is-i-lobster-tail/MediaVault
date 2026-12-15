package playback

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

var update = flag.Bool("update", false, "rewrite golden files")

func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create)", err)
	}
	if string(got) != string(want) {
		t.Fatalf("%s differs:\n--- got\n%s\n--- want\n%s", name, got, want)
	}
}

func TestPlanSegments(t *testing.T) {
	cases := []struct {
		name   string
		kf     []int64
		dur    int64
		starts []int64
		target int64
	}{
		{"regular 2s gops", []int64{0, 2000, 4000, 6000, 8000, 10000, 12000, 14000}, 15000, []int64{0, 6000, 12000}, 6},
		{"first keyframe late", []int64{42, 2042, 6042, 12100}, 13000, []int64{0, 6042, 12100}, 7},
		{"long gops make long segments", []int64{0, 10000, 20000}, 25000, []int64{0, 10000, 20000}, 10},
		{"cut at first keyframe past target", []int64{0, 5000, 6500, 7000, 12400, 13000}, 14000, []int64{0, 6500, 13000}, 7},
		{"keyframes past the end ignored", []int64{0, 6000, 12000}, 12000, []int64{0, 6000}, 6},
		{"single keyframe", []int64{0}, 4000, []int64{0}, 4},
		{"unknown duration", []int64{0, 6000}, 0, []int64{0, 6000}, 6},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, err := PlanSegments(c.kf, c.dur)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(s.StartsMS, c.starts) {
				t.Fatalf("starts = %v, want %v", s.StartsMS, c.starts)
			}
			if s.TargetDuration() != c.target {
				t.Fatalf("target = %d, want %d", s.TargetDuration(), c.target)
			}
			var sum int64
			for n := range s.StartsMS {
				if d := s.SegmentDurationMs(n); d <= 0 {
					t.Fatalf("segment %d has duration %d", n, d)
				} else {
					sum += d
				}
			}
			if sum != s.DurationMs {
				t.Fatalf("durations sum to %d, want %d", sum, s.DurationMs)
			}
		})
	}
	if _, err := PlanSegments(nil, 1000); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("no keyframes: %v", err)
	}
	if _, err := PlanSegments([]int64{0, 5, 5}, 1000); err == nil {
		t.Fatal("unordered keyframes accepted")
	}
	if _, err := PlanSegments([]int64{-1, 5}, 1000); err == nil {
		t.Fatal("negative keyframe accepted")
	}
}

func TestMediaPlaylistGolden(t *testing.T) {
	s, err := PlanSegments([]int64{0, 2002, 4004, 6006, 8008, 10010, 12012, 14014, 16016, 24024}, 27527)
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "media.m3u8", MediaPlaylist(s))
	golden(t, "subtitle.m3u8", SubtitlePlaylist(5_400_250, "e3"))
}

// hlsPlan is a film with surround and stereo audio in two codecs and
// subtitles of every kind.
func hlsPlan(t *testing.T) Plan {
	t.Helper()
	probe := &worker.ProbeResult{
		Container: "mkv", DurationMS: 5_400_250,
		Video: []worker.VideoStream{h264()},
		Audio: []worker.AudioStream{
			{Index: 1, Codec: "dts", Channels: 6, Language: "eng", Title: `Surround "DTS"`, Default: true, BitRate: 1_509_000},
			{Index: 2, Codec: "aac", Profile: "LC", Channels: 2, Language: "eng", Title: "Stereo", BitRate: 160_000},
			{Index: 3, Codec: "ac3", Channels: 6, Language: "fra", BitRate: 448_000},
			{Index: 4, Codec: "aac", Profile: "LC", Channels: 2, Language: "und", BitRate: 128_000},
		},
		Subtitles: []worker.SubtitleStream{
			{Index: 5, Codec: "subrip", Text: true, Language: "eng"},
			{Index: 6, Codec: "subrip", Text: true, Language: "eng", SDH: true, Title: "English SDH"},
			{Index: 7, Codec: "hdmv_pgs_subtitle", Language: "eng"},
			{Index: 8, Codec: "ass", Text: true, Language: "fra", Forced: true, Title: "Forced\nlines"},
		},
	}
	p, err := Decide(probe, appleTV(), Options{AudioStream: ip(2)})
	if err != nil {
		t.Fatal(err)
	}
	p.Subtitles = SubtitleTracks(probe, []ExternalSubtitle{{ID: "0a0a0a0a-0000-4000-8000-000000000001", Format: "srt", Language: "de"}})
	return p
}

func TestMasterPlaylistGolden(t *testing.T) {
	golden(t, "master.m3u8", MasterPlaylist(hlsPlan(t)))

	// One audio codec, no subtitles, Dolby Vision 8.1 with its
	// supplemental codec.
	p, err := Decide(probeOf("mkv", []worker.VideoStream{dv(8, 1)}, aac2(1)), appleTV(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "master_dv.m3u8", MasterPlaylist(p))

	// No audio at all.
	p, err = Decide(probeOf("mkv", []worker.VideoStream{h264()}), appleTV(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	golden(t, "master_noaudio.m3u8", MasterPlaylist(p))
}

func TestMasterPlaylistRules(t *testing.T) {
	m := string(MasterPlaylist(hlsPlan(t)))
	lines := strings.Split(m, "\n")
	// One audio group, one variant, and the selected stream is the
	// group's only default.
	if n := strings.Count(m, "#EXT-X-STREAM-INF:"); n != 1 {
		t.Fatalf("%d variants, want 1", n)
	}
	if !strings.Contains(m, `GROUP-ID="audio",NAME="Stereo",LANGUAGE="eng",DEFAULT=YES`) {
		t.Fatal("selected audio is not the group's default")
	}
	defaults := 0
	for _, l := range lines {
		if strings.HasPrefix(l, "#EXT-X-MEDIA:TYPE=AUDIO") {
			if !strings.Contains(l, `GROUP-ID="audio"`) {
				t.Fatalf("audio outside the one group: %s", l)
			}
			if strings.Contains(l, "DEFAULT=YES") {
				defaults++
			}
		}
	}
	if defaults != 1 {
		t.Fatalf("%d audio defaults", defaults)
	}
	// CODECS: the video, then each distinct audio codec once.
	if !strings.Contains(m, `CODECS="avc1.640028,fLaC,mp4a.40.2,ac-3"`) {
		t.Fatalf("CODECS: %s", m)
	}
	if strings.Contains(m, "Surround \"DTS\"") || strings.Contains(m, "Forced\n") {
		t.Fatal("unsafe characters reached a quoted string")
	}
	if strings.Contains(m, "se7/") {
		t.Fatal("bitmap subtitle listed")
	}
	if strings.Contains(m, `LANGUAGE="und"`) {
		t.Fatal("und language emitted")
	}
}

// TestMasterPlaylistAtmos: a copied E-AC-3 JOC track is signalled as
// 16/JOC; TrueHD Atmos decoded to FLAC keeps only its bed and says so.
func TestMasterPlaylistAtmos(t *testing.T) {
	joc := aud(1, "eac3", 6)
	joc.Profile, joc.Atmos = "Dolby Digital Plus + Dolby Atmos", true
	truehd := aud(2, "truehd", 8)
	truehd.Profile, truehd.Atmos = "Dolby TrueHD + Dolby Atmos", true
	plain := aud(3, "eac3", 6)
	p, err := Decide(probeOf("mkv", []worker.VideoStream{h264()}, joc, truehd, plain), appleTV(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	if !p.Audio[0].Atmos || p.Audio[1].Atmos || p.Audio[2].Atmos {
		t.Fatalf("atmos flags: %v %v %v", p.Audio[0].Atmos, p.Audio[1].Atmos, p.Audio[2].Atmos)
	}
	if p.Audio[1].Delivery != DeliveryFLAC || p.Audio[1].OutChannels != 8 {
		t.Fatalf("truehd atmos delivered as %s/%d, want flac/8", p.Audio[1].Delivery, p.Audio[1].OutChannels)
	}
	m := string(MasterPlaylist(p))
	for _, want := range []string{
		`CHANNELS="16/JOC",URI="a1/media.m3u8"`,
		`CHANNELS="8",URI="a2/media.m3u8"`,
		`CHANNELS="6",URI="a3/media.m3u8"`,
		`CODECS="avc1.640028,ec-3,fLaC"`,
	} {
		if !strings.Contains(m, want) {
			t.Errorf("missing %s in\n%s", want, m)
		}
	}
	// An Atmos track converted for a client without E-AC-3 is not Atmos,
	// nor one switched to a converting mode after the worker refused to
	// copy it.
	c := appleTV()
	c.AudioCodecs = []string{"aac"}
	p, err = Decide(probeOf("mkv", []worker.VideoStream{h264()}, joc), c, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Audio[0].Atmos {
		t.Fatal("atmos kept through aac")
	}
	p, err = Decide(probeOf("mkv", []worker.VideoStream{h264()}, joc), appleTV(), Options{})
	if err != nil {
		t.Fatal(err)
	}
	convertAudio(&p.Audio[0], appleTV())
	if p.Audio[0].Atmos || p.Audio[0].Delivery != DeliveryEAC3 {
		t.Fatalf("after the switch: %s atmos=%v", p.Audio[0].Delivery, p.Audio[0].Atmos)
	}
}

// TestMasterPlaylistMPEG4: MPEG-4 Part 2 video is transcoded for a client
// that does not list it, and for one that does when it has B-frames or the
// probe does not say (AVFoundation fails on it, CoreMedia -8969); without
// B-frames it is copied to HLS and its variant has no CODECS (AVFoundation
// refuses one naming mp4v); direct play of an MP4 needs only the codec.
func TestMasterPlaylistMPEG4(t *testing.T) {
	xvid := worker.VideoStream{Index: 0, Codec: "mpeg4", Profile: "Advanced Simple Profile", Width: 720, Height: 400,
		FrameRate: 25, BitDepth: 8, HDR: "sdr", CodecTag: "XVID", BitRate: 1_000_000, Default: true, BFrames: new(false)}
	c := appleTV()
	if p, err := Decide(probeOf("avi", []worker.VideoStream{xvid}, aud(1, "mp3", 2)), c, Options{}); err != nil || p.Video.Delivery != DeliveryTranscode {
		t.Fatalf("mpeg4 for a client that does not list it: %s %v, want a transcode", p.Video.Delivery, err)
	}
	c.VideoCodecs = append(c.VideoCodecs, "mpeg4")
	for _, bf := range []*bool{nil, new(true)} {
		withB := xvid
		withB.BFrames = bf
		if p, err := Decide(probeOf("avi", []worker.VideoStream{withB}, aud(1, "mp3", 2)), c, Options{}); err != nil || p.Video.Delivery != DeliveryTranscode {
			t.Fatalf("mpeg4 with b_frames %v: %s %v, want a transcode", bf, p.Video.Delivery, err)
		}
		if _, err := Decide(probeOf("mp4", []worker.VideoStream{withB}, aac2(1)), c, Options{Prefer: PreferDirect}); err == nil {
			t.Fatalf("mpeg4 with b_frames %v played directly", bf)
		}
	}
	p, err := Decide(probeOf("avi", []worker.VideoStream{xvid}, aud(1, "mp3", 2)), c, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if p.Mode != ModeHLS || p.Video.Codecs != "mp4v.20.240" {
		t.Fatalf("mode %s codecs %q", p.Mode, p.Video.Codecs)
	}
	m := string(MasterPlaylist(p))
	if strings.Contains(m, "CODECS=") || !strings.Contains(m, "#EXT-X-STREAM-INF:BANDWIDTH=") || !strings.Contains(m, `AUDIO="audio"`) {
		t.Fatalf("variant:\n%s", m)
	}
	sp := xvid
	sp.Profile, sp.CodecTag = "Simple Profile", "mp4v"
	if p, err = Decide(probeOf("mp4", []worker.VideoStream{sp}, aac2(1)), c, Options{}); err != nil || p.Mode != ModeDirect || p.Video.Codecs != "mp4v.20.1" {
		t.Fatalf("direct: %+v %v", p.Video, err)
	}
}
