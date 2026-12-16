package playback

import (
	"fmt"
	"math/rand/v2"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// xCheckSegments asserts the invariants of a segment plan and of the media
// playlist rendered from it.
func xCheckSegments(t *testing.T, label string, kf []int64, dur int64) {
	t.Helper()
	seg, err := PlanSegments(kf, dur)
	if err != nil {
		t.Fatalf("%s: %v", label, err)
	}
	if len(seg.StartsMS) == 0 || seg.StartsMS[0] != 0 {
		t.Fatalf("%s: first start %v", label, seg.StartsMS)
	}
	keys := map[int64]bool{0: true}
	for _, k := range kf {
		keys[k] = true
	}
	var sum int64
	for n, s := range seg.StartsMS {
		if n > 0 && s <= seg.StartsMS[n-1] {
			t.Fatalf("%s: starts not strictly increasing at %d: %v", label, n, seg.StartsMS)
		}
		if !keys[s] {
			t.Fatalf("%s: segment %d starts at %d, which is not a keyframe", label, n, s)
		}
		d := seg.SegmentDurationMs(n)
		if d <= 0 {
			t.Fatalf("%s: segment %d has duration %d", label, n, d)
		}
		if n+1 < len(seg.StartsMS) && d < TargetSegmentMs {
			t.Fatalf("%s: inner segment %d is %d ms, shorter than the target", label, n, d)
		}
		sum += d
	}
	if dur > 0 && kf[0] < dur {
		// The plan must cover the whole duration when the duration is
		// known and holds at least one keyframe.
		last := seg.StartsMS[len(seg.StartsMS)-1]
		if dur > last && sum != dur {
			t.Fatalf("%s: segments sum to %d, duration is %d", label, sum, dur)
		}
	}
	// Cuts happen at the FIRST keyframe at or after previous + target.
	for n := 1; n < len(seg.StartsMS); n++ {
		prev, cut := seg.StartsMS[n-1], seg.StartsMS[n]
		for _, k := range kf {
			if k >= prev+TargetSegmentMs && k < cut {
				t.Fatalf("%s: segment %d cut at %d though keyframe %d came first", label, n, cut, k)
			}
		}
	}
	pl := string(MediaPlaylist(seg))
	td := regexp.MustCompile(`#EXT-X-TARGETDURATION:(\d+)`).FindStringSubmatch(pl)
	if td == nil {
		t.Fatalf("%s: no TARGETDURATION\n%s", label, pl)
	}
	target, _ := strconv.Atoi(td[1])
	infs := regexp.MustCompile(`#EXTINF:(\d+)\.(\d{3}),\n(\d+)\.m4s`).FindAllStringSubmatch(pl, -1)
	if len(infs) != seg.Len() {
		t.Fatalf("%s: %d EXTINF for %d segments", label, len(infs), seg.Len())
	}
	for i, m := range infs {
		whole, _ := strconv.Atoi(m[1])
		frac, _ := strconv.Atoi(m[2])
		ms := whole*1000 + frac
		if rounded := (ms + 500) / 1000; rounded > target {
			t.Fatalf("%s: EXTINF %s.%s rounds to %d, over TARGETDURATION %d", label, m[1], m[2], rounded, target)
		}
		if n, _ := strconv.Atoi(m[3]); n != i {
			t.Fatalf("%s: segment %d is named %s.m4s", label, i, m[3])
		}
	}
	if !strings.HasSuffix(pl, "#EXT-X-ENDLIST\n") || !strings.Contains(pl, "#EXT-X-PLAYLIST-TYPE:VOD") ||
		!strings.Contains(pl, "#EXT-X-INDEPENDENT-SEGMENTS") || !strings.Contains(pl, "#EXT-X-MAP:URI=\"init.mp4\"") ||
		!strings.Contains(pl, "#EXT-X-VERSION:7") {
		t.Fatalf("%s: playlist missing mandatory tags:\n%s", label, pl)
	}
}

func TestXSegmentPlanInvariants(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for i := 0; i < 3000; i++ {
		n := 1 + r.IntN(400)
		kf := make([]int64, 0, n)
		var at int64
		if r.IntN(3) == 0 {
			at = int64(r.IntN(3000)) // first keyframe a little after 0
		}
		for j := 0; j < n; j++ {
			kf = append(kf, at)
			switch r.IntN(4) {
			case 0:
				at += 1 + int64(r.IntN(500))
			case 1:
				at += 1000 + int64(r.IntN(3000))
			case 2:
				at += 5900 + int64(r.IntN(300)) // right around the target
			default:
				at += int64(r.IntN(30_000)) + 1 // long GOPs
			}
		}
		dur := at + int64(r.IntN(20_000)) + 1
		xCheckSegments(t, "random "+strconv.Itoa(i), kf, dur)
	}
}

func TestXSegmentPlanEdges(t *testing.T) {
	cases := []struct {
		name string
		kf   []int64
		dur  int64
	}{
		{"single keyframe long file", []int64{0}, 7_200_000},
		{"duration shorter than a segment", []int64{0, 1000, 2000}, 3000},
		{"exactly on target", []int64{0, 6000, 12000, 18000}, 24000},
		{"one ms short of target", []int64{0, 5999, 11998, 17997}, 24000},
		{"first keyframe late", []int64{2500, 8600, 14700}, 20000},
		{"keyframe at the duration", []int64{0, 6000, 12000}, 12000},
		{"keyframes past the duration", []int64{0, 6000, 12000, 99_000}, 12500},
		{"tiny last segment", []int64{0, 6000, 12000}, 12001},
		{"long gop", []int64{0, 40_000, 80_000}, 100_000},
	}
	for _, c := range cases {
		xCheckSegments(t, c.name, c.kf, c.dur)
	}
	for _, c := range []struct {
		name string
		kf   []int64
	}{{"empty", nil}, {"descending", []int64{0, 10, 5}}, {"duplicate", []int64{0, 5, 5}}, {"negative", []int64{-1, 5}}} {
		if _, err := PlanSegments(c.kf, 10_000); err == nil {
			t.Errorf("%s keyframes accepted", c.name)
		}
	}
	// Unknown (zero) duration still gives a positive last segment.
	seg, err := PlanSegments([]int64{0, 6000, 12000}, 0)
	if err != nil {
		t.Fatal(err)
	}
	for n := range seg.StartsMS {
		if seg.SegmentDurationMs(n) <= 0 {
			t.Fatalf("segment %d has duration %d", n, seg.SegmentDurationMs(n))
		}
	}
	// Negative duration must not produce a negative segment.
	if seg, err := PlanSegments([]int64{0, 6000}, -100); err == nil {
		for n := range seg.StartsMS {
			if seg.SegmentDurationMs(n) <= 0 {
				t.Fatalf("negative duration: segment %d has duration %d", n, seg.SegmentDurationMs(n))
			}
		}
	}
}

// xAttrs parses an HLS attribute list strictly: quoted strings may hold
// commas but never a double quote, CR or LF.
func xAttrs(t *testing.T, line string) (map[string]string, bool) {
	t.Helper()
	out := map[string]string{}
	rest := line
	for rest != "" {
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			return nil, false
		}
		name := rest[:eq]
		if !regexp.MustCompile(`^[A-Z0-9-]+$`).MatchString(name) {
			return nil, false
		}
		if _, dup := out[name]; dup {
			return nil, false
		}
		rest = rest[eq+1:]
		var val string
		if strings.HasPrefix(rest, "\"") {
			end := strings.IndexByte(rest[1:], '"')
			if end < 0 {
				return nil, false
			}
			val = rest[1 : 1+end]
			rest = rest[end+2:]
			out[name] = "\"" + val + "\""
		} else {
			end := strings.IndexByte(rest, ',')
			if end < 0 {
				end = len(rest)
			}
			val = rest[:end]
			rest = rest[end:]
			out[name] = val
		}
		if rest != "" {
			if rest[0] != ',' {
				return nil, false
			}
			rest = rest[1:]
		}
	}
	return out, true
}

func xHLSPlan() Plan {
	mkAudio := func(idx int, codec, out string, ch int, sel bool, title, lang string) AudioPlan {
		a := AudioPlan{Stream: idx, Codec: codec, Channels: ch, Language: lang, Title: title, Selected: sel, Default: sel,
			Delivery: DeliveryCopy, OutCodec: out, OutChannels: ch, BitRate: 192_000}
		a.Codecs = audioCodecString(out, a.Delivery, "")
		return a
	}
	return Plan{
		Mode: ModeHLS, Container: "mkv", DurationMs: 600_000, SelectedAudio: 1,
		Video: VideoPlan{Stream: 0, Codec: "h264", Width: 1920, Height: 1080, FrameRate: 24, BitDepth: 8, HDR: "sdr", VideoRange: "SDR",
			BitRate: 8_000_000, Codecs: "avc1.640028"},
		Audio: []AudioPlan{mkAudio(1, "aac", "aac", 2, true, "Main", "eng"), mkAudio(2, "ac3", "ac3", 6, false, "Surround", "eng"), mkAudio(3, "eac3", "eac3", 6, false, "", "fra")},
	}
}

var xEvil = []string{
	"a\"b", "x\nEXT", "x\r\n#EXT-X-ENDLIST", "x\n#EXT-X-STREAM-INF:BANDWIDTH=1\nhttp://evil/", `","DEFAULT=YES,URI="http://evil/x.m3u8`,
	"comma, comma", " #EXT-X-ENDLIST", "\u0085#EXT-X-ENDLIST", "\x00nul", "\\\"", "'", "tab\there", strings.Repeat("é", 500), "   ", "\"", "\"\"\"",
	"#EXT-X-DISCONTINUITY", "=,=,", "\x1b[31mred", "\xef\xbb\xbfbom", "\u200bzw",
}

// TestXMasterPlaylistInjection puts hostile text into every field a media
// file can control and checks the master stays a well formed playlist.
func TestXMasterPlaylistInjection(t *testing.T) {
	for _, ev := range xEvil {
		for _, field := range []string{"audio title", "audio lang", "sub title", "sub lang"} {
			p := xHLSPlan()
			p.Subtitles = []SubtitlePlan{
				{Key: "e3", Language: "eng", Title: "Plain", Format: "subrip", Deliverable: true},
				{Key: "e4", Language: "fra", Title: "Other", Format: "subrip", Deliverable: true, Forced: true, SDH: true},
			}
			switch field {
			case "audio title":
				p.Audio[0].Title, p.Audio[1].Title = ev, ev
			case "audio lang":
				p.Audio[0].Language, p.Audio[1].Language = ev, ev
			case "sub title":
				p.Subtitles[0].Title, p.Subtitles[1].Title = ev, ev
			case "sub lang":
				p.Subtitles[0].Language, p.Subtitles[1].Language = ev, ev
			}
			master := string(MasterPlaylist(p))
			label := field + " " + strconv.Quote(ev)
			lines := strings.Split(strings.TrimSuffix(master, "\n"), "\n")
			if strings.ContainsAny(master, "\r\x00") {
				t.Errorf("%s: CR or NUL in master", label)
			}
			var media, inf, uris int
			for i, l := range lines {
				switch {
				case l == "#EXTM3U" && i == 0, l == "#EXT-X-VERSION:7", l == "#EXT-X-INDEPENDENT-SEGMENTS":
				case strings.HasPrefix(l, "#EXT-X-MEDIA:"):
					media++
					attrs, ok := xAttrs(t, strings.TrimPrefix(l, "#EXT-X-MEDIA:"))
					if !ok {
						t.Errorf("%s: unparsable EXT-X-MEDIA line %q", label, l)
						continue
					}
					for k := range attrs {
						switch k {
						case "TYPE", "GROUP-ID", "NAME", "LANGUAGE", "DEFAULT", "AUTOSELECT", "FORCED", "CHARACTERISTICS", "CHANNELS", "URI":
						default:
							t.Errorf("%s: injected attribute %s in %q", label, k, l)
						}
					}
					if u := attrs["URI"]; !regexp.MustCompile(`^"(a\d+|se\d+)/media\.m3u8"$`).MatchString(u) {
						t.Errorf("%s: URI %s", label, u)
					}
					if attrs["NAME"] == `""` {
						t.Errorf("%s: empty NAME in %q", label, l)
					}
				case strings.HasPrefix(l, "#EXT-X-STREAM-INF:"):
					inf++
					attrs, ok := xAttrs(t, strings.TrimPrefix(l, "#EXT-X-STREAM-INF:"))
					if !ok {
						t.Errorf("%s: unparsable STREAM-INF %q", label, l)
					}
					_ = attrs
				case l == "v/media.m3u8":
					uris++
				default:
					t.Errorf("%s: unexpected line %q", label, l)
				}
			}
			if media != 5 || inf != 1 || uris != 1 {
				t.Errorf("%s: %d media, %d stream-inf, %d uris", label, media, inf, uris)
			}
		}
	}
}

// TestXMasterPlaylistGroups: one audio group and one STREAM-INF whose
// CODECS lists the video and every distinct audio codec; NAMEs are unique
// and there is one DEFAULT, the selected track.
func TestXMasterPlaylistGroups(t *testing.T) {
	p := xHLSPlan()
	// Two tracks with the same title and language.
	p.Audio = append(p.Audio, AudioPlan{Stream: 5, Codec: "aac", Channels: 2, Language: "eng", Title: "Main", Delivery: DeliveryCopy, OutCodec: "aac", OutChannels: 2, Codecs: "mp4a.40.2", BitRate: 128_000})
	p.Audio = append(p.Audio, AudioPlan{Stream: 6, Codec: "aac", Channels: 2, Language: "eng", Title: "Main", Delivery: DeliveryCopy, OutCodec: "aac", OutChannels: 2, Codecs: "mp4a.40.2", BitRate: 128_000})
	master := string(MasterPlaylist(p))
	groups := map[string][]map[string]string{}
	var variants []map[string]string
	for _, l := range strings.Split(master, "\n") {
		if rest, ok := strings.CutPrefix(l, "#EXT-X-MEDIA:"); ok {
			a, ok := xAttrs(t, rest)
			if !ok {
				t.Fatalf("bad line %q", l)
			}
			if a["TYPE"] == "AUDIO" {
				groups[a["GROUP-ID"]] = append(groups[a["GROUP-ID"]], a)
			}
		}
		if rest, ok := strings.CutPrefix(l, "#EXT-X-STREAM-INF:"); ok {
			a, _ := xAttrs(t, rest)
			variants = append(variants, a)
		}
	}
	if len(variants) != 1 || len(groups) != 1 {
		t.Fatalf("%d variants, %d audio groups, want one of each:\n%s", len(variants), len(groups), master)
	}
	v := variants[0]
	tracks := groups[v["AUDIO"]]
	if len(tracks) != len(p.Audio) {
		t.Fatalf("variant's group %s has %d tracks, want %d", v["AUDIO"], len(tracks), len(p.Audio))
	}
	codecs := strings.Split(strings.Trim(v["CODECS"], `"`), ",")
	if codecs[0] != "avc1.640028" {
		t.Errorf("CODECS does not start with the video: %s", v["CODECS"])
	}
	want := map[string]bool{}
	for _, a := range p.Audio {
		want[a.Codecs] = true
	}
	got := map[string]bool{}
	for _, c := range codecs[1:] {
		if got[c] {
			t.Errorf("CODECS repeats %s", c)
		}
		got[c] = true
	}
	if len(got) != len(want) {
		t.Errorf("CODECS audio %v, want %v", got, want)
	}
	for c := range want {
		if !got[c] {
			t.Errorf("CODECS lacks %s", c)
		}
	}
	names := map[string]bool{}
	defaults := 0
	for _, a := range tracks {
		if names[a["NAME"]] {
			t.Errorf("duplicate NAME %s", a["NAME"])
		}
		names[a["NAME"]] = true
		if a["DEFAULT"] == "YES" {
			defaults++
			if a["URI"] != fmt.Sprintf(`"a%d/media.m3u8"`, p.SelectedAudio) {
				t.Errorf("default is %s, not the selected stream %d", a["URI"], p.SelectedAudio)
			}
		}
	}
	if defaults != 1 {
		t.Errorf("%d defaults", defaults)
	}
}

// TestXMasterPlaylistNoAudioNoSubs: a plan with neither renders one variant.
func TestXMasterPlaylistNoAudioNoSubs(t *testing.T) {
	p := xHLSPlan()
	p.Audio, p.SelectedAudio = nil, -1
	m := string(MasterPlaylist(p))
	if strings.Count(m, "#EXT-X-STREAM-INF") != 1 || strings.Contains(m, "AUDIO=") || strings.Contains(m, "SUBTITLES=") || strings.Contains(m, "#EXT-X-MEDIA") {
		t.Fatalf("%s", m)
	}
}

// TestXSubtitleTrackKeys: keys are what the URL grammar accepts.
func TestXSubtitleTrackKeys(t *testing.T) {
	probe := &worker.ProbeResult{Subtitles: []worker.SubtitleStream{
		{Index: 7, Codec: "SubRip", Text: true}, {Index: 8, Codec: "hdmv_pgs_subtitle"}, {Index: 9, Codec: "dvd_subtitle", Text: true}, {Index: 10, Codec: "subrip", Text: false},
	}}
	tr := SubtitleTracks(probe, []ExternalSubtitle{{ID: "0a0a0a0a-0000-4000-8000-000000000001", Format: "SRT"}, {ID: "id", Format: "sub"}})
	want := map[string]bool{"e7": true, "e8": false, "e9": false, "e10": false, "x0a0a0a0a-0000-4000-8000-000000000001": true, "xid": false}
	for _, s := range tr {
		if d, ok := want[s.Key]; !ok || d != s.Deliverable {
			t.Errorf("%s: deliverable %v", s.Key, s.Deliverable)
		}
		if !safeName(s.Key) {
			t.Errorf("key %q would not be served", s.Key)
		}
	}
}
