package ctl

import (
	"fmt"
	"strings"
	"testing"
)

const goodMaster = `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-INDEPENDENT-SEGMENTS
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="English 5.1",LANGUAGE="en",DEFAULT=YES,AUTOSELECT=YES,CHANNELS="6",URI="a1/media.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="aud",NAME="Français, stereo",LANGUAGE="fr",DEFAULT=NO,AUTOSELECT=YES,CHANNELS="2",URI="a2/media.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="English",LANGUAGE="en",FORCED=NO,URI="se2/media.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=900000,AVERAGE-BANDWIDTH=800000,CODECS="avc1.64001f,ac-3",RESOLUTION=1280x720,FRAME-RATE=24.000,VIDEO-RANGE=SDR,AUDIO="aud",SUBTITLES="subs"
v/media.m3u8
`

const goodMedia = "#EXTM3U\r\n#EXT-X-VERSION:7\r\n#EXT-X-TARGETDURATION:7\r\n#EXT-X-PLAYLIST-TYPE:VOD\r\n#EXT-X-INDEPENDENT-SEGMENTS\r\n" +
	"#EXT-X-MAP:URI=\"init.mp4\"\r\n#EXTINF:6.000,\r\n0.m4s\r\n#EXTINF:6.5,title\r\n1.m4s\r\n#EXTINF:1.25,\r\n2.m4s\r\n#EXT-X-ENDLIST\r\n"

func TestParseMaster(t *testing.T) {
	m, err := parseMaster([]byte("\xef\xbb\xbf" + goodMaster))
	if err != nil {
		t.Fatal(err)
	}
	if m.Version != 7 || len(m.Variants) != 1 || len(m.Media) != 3 {
		t.Fatalf("master = %+v", m)
	}
	v := m.Variants[0]
	if v.URI != "v/media.m3u8" || v.Attrs["CODECS"] != "avc1.64001f,ac-3" || v.Attrs["RESOLUTION"] != "1280x720" || v.Attrs["AUDIO"] != "aud" {
		t.Errorf("variant = %+v", v)
	}
	a := m.Media[1]
	if a.Type != "AUDIO" || a.Name != "Français, stereo" || a.Language != "fr" || a.Default || !a.Autoselect || a.URI != "a2/media.m3u8" {
		t.Errorf("audio = %+v", a)
	}
}

func TestParseMediaPlaylist(t *testing.T) {
	p, err := parseMediaPlaylist([]byte(goodMedia))
	if err != nil {
		t.Fatal(err)
	}
	if p.Version != 7 || p.TargetDuration != 7 || p.PlaylistType != "VOD" || !p.Independent || !p.EndList || p.MapURI != "init.mp4" {
		t.Errorf("playlist = %+v", p)
	}
	if len(p.Segments) != 3 || p.Segments[1].URI != "1.m4s" || p.Segments[1].Duration != 6.5 {
		t.Errorf("segments = %+v", p.Segments)
	}
	if d := p.Duration(); d != 13.75 {
		t.Errorf("duration = %v", d)
	}
	if probs := p.lint(true); len(probs) != 0 {
		t.Errorf("lint: %v", probs)
	}
}

func TestPlaylistLint(t *testing.T) {
	p, err := parseMediaPlaylist([]byte("#EXTM3U\n#EXT-X-VERSION:6\n#EXT-X-TARGETDURATION:6\n#EXTINF:7.6,\n0.m4s\n"))
	if err != nil {
		t.Fatal(err)
	}
	probs := strings.Join(p.lint(true), "\n")
	for _, want := range []string{"want VOD", "want 7", "ENDLIST", "EXT-X-MAP", "INDEPENDENT", "over the target duration"} {
		if !strings.Contains(probs, want) {
			t.Errorf("lint misses %q:\n%s", want, probs)
		}
	}
	empty, _ := parseMediaPlaylist([]byte("#EXTM3U\n#EXT-X-ENDLIST\n"))
	if !strings.Contains(strings.Join(empty.lint(false), ";"), "no segments") {
		t.Error("an empty playlist passes lint")
	}
}

func TestHostilePlaylists(t *testing.T) {
	long := strings.Repeat("a", maxPlaylistLine+1)
	huge := "#EXTM3U\n" + strings.Repeat("#EXTINF:1,\n0.m4s\n", maxPlaylist/16)
	masters := map[string]string{
		"empty":                 "",
		"no header":             "#EXT-X-VERSION:7\nv/media.m3u8\n",
		"header not first":      "\n#EXTM3U\n",
		"oversized line":        "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"" + long + "\"\nv.m3u8\n",
		"oversized playlist":    huge,
		"uri without inf":       "#EXTM3U\nv/media.m3u8\n",
		"inf without uri":       "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n",
		"two infs":              "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\n#EXT-X-STREAM-INF:BANDWIDTH=2\nv.m3u8\n",
		"unterminated quote":    "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,CODECS=\"avc1\nv.m3u8\n",
		"lower-case attribute":  "#EXTM3U\n#EXT-X-STREAM-INF:bandwidth=1\nv.m3u8\n",
		"attribute without =":   "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH\nv.m3u8\n",
		"repeated attribute":    "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,BANDWIDTH=2\nv.m3u8\n",
		"junk after quote":      "#EXTM3U\n#EXT-X-STREAM-INF:CODECS=\"a\"x,BANDWIDTH=1\nv.m3u8\n",
		"media playlist tag":    "#EXTM3U\n#EXTINF:6,\n0.m4s\n",
		"no variants":           "#EXTM3U\n#EXT-X-VERSION:7\n",
		"bad media attributes":  "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO,=x\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv.m3u8\n",
		"empty attribute name":  "#EXTM3U\n#EXT-X-STREAM-INF:,BANDWIDTH=1\nv.m3u8\n",
		"control in name":       "#EXTM3U\n#EXT-X-STREAM-INF:BAND\x01WIDTH=1\nv.m3u8\n",
		"target duration":       "#EXTM3U\n#EXT-X-TARGETDURATION:6\n",
		"trailing comma, empty": "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1,\nv.m3u8\n",
	}
	for name, in := range masters {
		if m, err := parseMaster([]byte(in)); err == nil {
			t.Errorf("master %s: accepted: %+v", name, m)
		}
	}
	medias := map[string]string{
		"no header":          "#EXTINF:6,\n0.m4s\n",
		"oversized line":     "#EXTM3U\n#EXTINF:6,\n" + long + "\n",
		"oversized playlist": huge + "#EXT-X-ENDLIST\n",
		"negative duration":  "#EXTM3U\n#EXTINF:-1,\n0.m4s\n",
		"NaN duration":       "#EXTM3U\n#EXTINF:NaN,\n0.m4s\n",
		"Inf duration":       "#EXTM3U\n#EXTINF:+Inf,\n0.m4s\n",
		"text duration":      "#EXTM3U\n#EXTINF:six,\n0.m4s\n",
		"uri without extinf": "#EXTM3U\n0.m4s\n",
		"extinf twice":       "#EXTM3U\n#EXTINF:1,\n#EXTINF:1,\n0.m4s\n",
		"extinf at the end":  "#EXTM3U\n#EXTINF:1,\n",
		"map after segment":  "#EXTM3U\n#EXTINF:1,\n0.m4s\n#EXT-X-MAP:URI=\"init.mp4\"\n",
		"map twice":          "#EXTM3U\n#EXT-X-MAP:URI=\"a\"\n#EXT-X-MAP:URI=\"b\"\n",
		"bad map":            "#EXTM3U\n#EXT-X-MAP:URI=\"a\n",
		"bad target":         "#EXTM3U\n#EXT-X-TARGETDURATION:x\n",
		"variant tag":        "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv.m3u8\n",
		"media tag":          "#EXTM3U\n#EXT-X-MEDIA:TYPE=AUDIO\n",
	}
	for name, in := range medias {
		if p, err := parseMediaPlaylist([]byte(in)); err == nil {
			t.Errorf("media %s: accepted: %+v", name, p)
		}
	}
}

// FuzzPlaylists: the readers never panic, and whatever they accept has a
// URI on every entry.
func FuzzPlaylists(f *testing.F) {
	f.Add([]byte(goodMaster))
	f.Add([]byte(goodMedia))
	f.Add([]byte("#EXTM3U\n#EXT-X-STREAM-INF:A=\"\n"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if m, err := parseMaster(b); err == nil {
			for _, v := range m.Variants {
				if v.URI == "" {
					t.Fatal("variant without URI")
				}
			}
		}
		if p, err := parseMediaPlaylist(b); err == nil {
			for _, s := range p.Segments {
				if s.URI == "" || s.Duration < 0 {
					t.Fatalf("segment %+v", s)
				}
			}
		}
	})
}

func TestSegmentPicks(t *testing.T) {
	for n, want := range map[int]string{0: "[]", 1: "[0]", 3: "[0 1 2]", 4: "[0 2 3]", 101: "[0 50 100]"} {
		if got := fmt.Sprint(segmentPicks(n)); got != want {
			t.Errorf("segmentPicks(%d) = %s, want %s", n, got, want)
		}
	}
}

func TestIsWebVTTAndBoxType(t *testing.T) {
	for in, want := range map[string]bool{"WEBVTT\n\n": true, "\xef\xbb\xbfWEBVTT": true, "WEBVTT - x\n": true, "WEBVTTX": false, "1\n00:00": false, "": false} {
		if isWebVTT([]byte(in)) != want {
			t.Errorf("isWebVTT(%q) != %v", in, want)
		}
	}
	if boxType([]byte("\x00\x00\x00\x18ftypiso6")) != "ftyp" || boxType([]byte("abc")) != "" {
		t.Error("boxType")
	}
}
