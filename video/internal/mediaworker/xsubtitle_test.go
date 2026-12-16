package mediaworker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func xvtt(t *testing.T, e *env, rel string, stream *int) (string, resp) {
	t.Helper()
	r := e.subtitle(rel, stream)
	if r.Code != 200 {
		return "", r
	}
	var res worker.SubtitleResult
	if err := json.Unmarshal(r.Body, &res); err != nil {
		t.Fatalf("%s: %v", rel, err)
	}
	return res.VTT, r
}

// xCues returns the cue blocks of a WebVTT document (blocks with "-->").
func xCues(vtt string) []string {
	var out []string
	for _, blk := range strings.Split(strings.ReplaceAll(vtt, "\r\n", "\n"), "\n\n") {
		if strings.Contains(blk, "-->") {
			out = append(out, blk)
		}
	}
	return out
}

func TestXSubtitleEncodings(t *testing.T) {
	e := newEnv(t, nil)
	srt := "1\n00:00:01,000 --> 00:00:02,000\nCafé ☕ 日本語\n\n"
	u16 := func(s string, le bool) []byte {
		var b bytes.Buffer
		if le {
			b.Write([]byte{0xFF, 0xFE})
		} else {
			b.Write([]byte{0xFE, 0xFF})
		}
		for _, c := range utf16.Encode([]rune(s)) {
			if le {
				b.Write([]byte{byte(c), byte(c >> 8)})
			} else {
				b.Write([]byte{byte(c >> 8), byte(c)})
			}
		}
		return b.Bytes()
	}
	cases := map[string][]byte{
		"utf8.srt":      []byte(srt),
		"bom8.srt":      append([]byte{0xEF, 0xBB, 0xBF}, srt...),
		"utf16le.srt":   u16(srt, true),
		"utf16be.srt":   u16(srt, false),
		"crlf.srt":      []byte(strings.ReplaceAll(srt, "\n", "\r\n")),
		"cr-only.srt":   []byte(strings.ReplaceAll(srt, "\n", "\r")),
		"nobreak.srt":   []byte("1\n00:00:01,000 --> 00:00:02,000\nCafé"),
		"upper.SRT":     []byte(srt),
		"mixed.Srt":     []byte(srt),
		"nul.srt":       []byte("1\n00:00:01,000 --> 00:00:02,000\nA\x00B\n\n"),
		"badutf8.srt":   []byte("1\n00:00:01,000 --> 00:00:02,000\nA\xff\xfeB \xc3\x28\n\n"),
		"bom-vtt.vtt":   append([]byte{0xEF, 0xBB, 0xBF}, "WEBVTT\n\n00:01.000 --> 00:02.000\nhi\n\n"...),
		"vtt.vtt":       []byte("WEBVTT\n\n00:01.000 --> 00:02.000\nCafé\n\n"),
		"emptyfile.srt": nil,
		"junk.srt":      bytes.Repeat([]byte{0x80, 0x01, 0xfe}, 5000),
		"nohdr.vtt":     []byte("00:01.000 --> 00:02.000\nhi\n\n"),
		"empty.vtt":     nil,
	}
	for name, data := range cases {
		e.write(name, data)
		vtt, r := xvtt(t, e, name, nil)
		if r.Code != 200 {
			switch r.Code {
			case 422:
				// A refusal of an unreadable file is a verdict, with a fixed message.
				if m := string(r.Body); strings.Contains(m, "/") || strings.Contains(m, name) {
					t.Errorf("%s: message %s", name, m)
				}
				t.Logf("%-14s refused: %d %s", name, r.Code, bytes.TrimSpace(r.Body))
			default:
				t.Errorf("%s: %d %.200s", name, r.Code, r.Body)
			}
			continue
		}
		if !strings.HasPrefix(vtt, "WEBVTT") || strings.Contains(vtt, "\x00") || strings.Contains(vtt, "\r") || strings.Contains(vtt, "\xef\xbb\xbf") {
			t.Errorf("%s: malformed output %q", name, vtt)
		}
		switch name {
		case "utf8.srt", "bom8.srt", "utf16le.srt", "utf16be.srt", "crlf.srt", "cr-only.srt", "upper.SRT", "mixed.Srt":
			if !strings.Contains(vtt, "Café ☕ 日本語") {
				t.Errorf("%s: text lost or mangled: %q", name, vtt)
			}
		case "bom-vtt.vtt", "vtt.vtt":
			if !strings.Contains(vtt, "hi") && !strings.Contains(vtt, "Café") {
				t.Errorf("%s: text lost: %q", name, vtt)
			}
		}
		t.Logf("%-14s ok: %d cue(s)", name, len(xCues(vtt)))
	}
	e.assertScratchEmpty()
}

// xASS converts an ASS file whose single dialogue line carries text.
func xASS(t *testing.T, e *env, name, text string) string {
	t.Helper()
	ass := "[Script Info]\nScriptType: v4.00+\nPlayResX: 384\nPlayResY: 288\n\n" +
		"[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\n" +
		"Style: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,2,10,10,10,1\n\n" +
		"[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\n" +
		"Dialogue: 0,0:00:01.00,0:00:02.00,Default,,0,0,0,," + text + "\n" +
		"Dialogue: 0,0:00:03.00,0:00:04.00,Default,,0,0,0,,second cue\n"
	e.write(name, []byte(ass))
	vtt, r := xvtt(t, e, name, nil)
	if r.Code != 200 {
		t.Fatalf("%s: %d %s", name, r.Code, r.Body)
	}
	t.Logf("%s:\n%s", name, vtt)
	return vtt
}

// TestXSubtitleASSOverrideTags: override tags are consumed, not printed.
func TestXSubtitleASSOverrideTags(t *testing.T) {
	e := newEnv(t, nil)
	vtt := xASS(t, e, "tags.ass", `{\an8\pos(10,10)\i1}Top{\i0} line\Nsecond {\b1}bold{\b0}{\fad(100,100)\t(\fs40)}{\fnComic Sans MS\c&HFF0000&}x{\k20}y`)
	for _, bad := range []string{`\an8`, `{\`, `\pos`, `\k20`, `\fad`, "Comic"} {
		if strings.Contains(vtt, bad) {
			t.Errorf("override tag text %q leaked into the cue:\n%s", bad, vtt)
		}
	}
}

// TestXSubtitleASSDrawingCommands: a vector drawing ({\p1}) has no text
// form; its path commands must not be shown as caption text.
func TestXSubtitleASSDrawingCommands(t *testing.T) {
	e := newEnv(t, nil)
	vtt := xASS(t, e, "draw.ass", `{\p1}m 0 0 l 100 0 100 100 0 100{\p0}`)
	if strings.Contains(vtt, "m 0 0 l 100") {
		t.Errorf("drawing commands shown as caption text:\n%s", vtt)
	}
}

// TestXSubtitleASSLiteralTextIsEscaped: in ASS, "<", "&" and "-->" in the
// text are plain characters. In the WebVTT payload "<" and "&" start
// markup and character references, and a line containing "-->" ends the
// cue in a parser; source text must be escaped (&lt; &amp; &gt;).
//
// By design <b>, <i>, <u> and their closing tags stay markup: ffmpeg
// writes {\b1} as <b>, and its output cannot tell that from a literal
// "<b>" in the text, so "<b>not bold" is allowed through as bold.
func TestXSubtitleASSLiteralTextIsEscaped(t *testing.T) {
	e := newEnv(t, nil)
	vtt := xASS(t, e, "lit.ass", `5 < 6 & <b>not bold</b> and a --> arrow, <c.evil>x</c> <00:00:09.000>`)
	for _, bad := range []string{"& <b>", "--> arrow", "<c.evil>", "<00:00:09.000>"} {
		if strings.Contains(vtt, bad) {
			t.Errorf("literal source text %q reached the payload unescaped:\n%s", bad, vtt)
		}
	}
}

// TestXSubtitleASSBlankLineKeepsOneCue: "\N\N" in ASS is two line breaks
// inside one cue. A blank line in a WebVTT payload ends the cue, so the
// rest of the text becomes a block of its own, which parsers drop (and
// text that begins with NOTE or WEBVTT is read as a header or a comment).
func TestXSubtitleASSBlankLineKeepsOneCue(t *testing.T) {
	e := newEnv(t, nil)
	vtt := xASS(t, e, "blank.ass", `para one\N\Npara two\N\NNOTE a comment look-alike`)
	blocks := strings.Split(strings.TrimSpace(strings.ReplaceAll(vtt, "\r\n", "\n")), "\n\n")
	for i, b := range blocks[1:] {
		if !strings.Contains(b, "-->") {
			t.Errorf("block %d is source text promoted to a block of its own: %q", i+1, b)
		}
	}
}

// TestXSubtitleBomb: a very large subtitle file, and one with a huge
// number of tiny cues, is bounded in time and size, and gives the fixed
// refusal rather than a truncated or giant answer.
func TestXSubtitleBomb(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	e := newEnv(t, func(c *Config) { c.SubtitleTimeout = 60 * time.Second })
	var b bytes.Buffer
	for i := 0; i < 200_000; i++ {
		ms := i * 2
		fmt.Fprintf(&b, "%d\n00:%02d:%02d,%03d --> 00:%02d:%02d,%03d\nline %d with some words to make it longer\n\n",
			i+1, (ms/60000)%60, (ms/1000)%60, ms%1000, (ms/60000)%60, (ms/1000)%60, (ms+1)%1000, i)
	}
	e.write("bomb.srt", b.Bytes())
	t0 := time.Now()
	r := e.subtitle("bomb.srt", nil)
	t.Logf("200k cues (%d bytes): %d in %v, body %d bytes", b.Len(), r.Code, time.Since(t0), len(r.Body))
	switch r.Code {
	case 200:
		var res worker.SubtitleResult
		_ = json.Unmarshal(r.Body, &res)
		if len(res.VTT) > worker.MaxSubtitleBytes {
			t.Errorf("vtt %d bytes > MaxSubtitleBytes", len(res.VTT))
		}
	case 422:
		if r.errCode() != worker.CodeUnsupported {
			t.Errorf("code %s", r.errCode())
		}
	default:
		t.Errorf("%d %.200s", r.Code, r.Body)
	}
	// Over the file cap: refused before any child starts.
	e.write("huge.srt", append([]byte("1\n00:00:01,000 --> 00:00:02,000\nx\n\n"), bytes.Repeat([]byte("a"), maxSubtitleFileBytes+10)...))
	t0 = time.Now()
	r = e.subtitle("huge.srt", nil)
	if r.Code != 422 || r.errCode() != worker.CodeUnsupported {
		t.Errorf("file over the cap: %d %.100s", r.Code, r.Body)
	}
	if d := time.Since(t0); d > 5*time.Second {
		t.Errorf("file over the cap took %v to refuse", d)
	}
	e.assertScratchEmpty()
	xNoChildren(t, "subtitle bombs")
}

// TestXSubtitleWrongKinds: a subtitle request on a video or audio stream,
// with absurd or missing streams, and on paths that are not subtitle files.
func TestXSubtitleWrongKinds(t *testing.T) {
	needEncoders(t, "libx264", "aac", "ac3", "mov_text")
	e := newEnv(t, nil)
	e.genAV("av.mkv", 4)
	e.write("s.srt", []byte(testSRT))
	e.genFile("withsub.mp4", "-i", filepath.Join(e.root, "av.mkv"), "-i", filepath.Join(e.root, "s.srt"),
		"-map", "0:v", "-map", "0:a:0", "-map", "1:s", "-c:v", "copy", "-c:a", "copy", "-c:s", "mov_text")
	for _, c := range []struct {
		name   string
		stream *int
		status int
	}{
		{"video stream", intp(0), 400},
		{"audio stream", intp(1), 400},
		{"subtitle stream", intp(2), 200},
		{"no such stream", intp(3), 404},
		{"huge stream", intp(99999), 404},
		{"over range", intp(100_001), 400},
		{"negative", intp(-1), 400},
	} {
		r := e.subtitle("withsub.mp4", c.stream)
		if r.Code != c.status {
			t.Errorf("%s: %d %.150s, want %d", c.name, r.Code, r.Body, c.status)
		}
	}
	os.MkdirAll(filepath.Join(e.root, "dir.srt"), 0o755)
	e.write("noext", []byte(testSRT))
	for _, rel := range []string{"av.mkv", "withsub.mp4", "nonexistent.srt", "dir.srt", "noext", "x.srt.mkv"} {
		r := e.subtitle(rel, nil)
		if r.Code/100 == 2 {
			t.Errorf("%s: accepted: %.100s", rel, r.Body)
		}
		assertNoLeak(t, rel, r.Body)
	}
	if err := os.Symlink(filepath.Join(e.outside, "secret.txt"), filepath.Join(e.root, "link.srt")); err != nil {
		t.Fatal(err)
	}
	r := e.subtitle("link.srt", nil)
	if r.Code != 404 {
		t.Errorf("symlink out: %d %.100s", r.Code, r.Body)
	}
	assertNoLeak(t, "link.srt", r.Body)
	e.write("secret.srt", []byte("THE-SECRET-TEXT-1234\n"))
	r = e.subtitle("secret.srt", nil)
	if bytes.Contains(r.Body, []byte("THE-SECRET-TEXT")) && r.Code != 200 {
		t.Errorf("a refusal echoes file text: %.200s", r.Body)
	}
	e.assertScratchEmpty()
}

// TestXSubtitleBitmapStream: a bitmap subtitle stream (reported by ffprobe
// as dvd_subtitle / hdmv_pgs_subtitle / dvb_subtitle) is refused as
// unsupported and never handed to the text converter. The stream is faked
// at the ffprobe boundary because no encoder here makes bitmap subtitles
// from text.
func TestXSubtitleBitmapStream(t *testing.T) {
	needTools(t)
	for _, codec := range []string{"dvd_subtitle", "hdmv_pgs_subtitle", "dvb_subtitle", "xsub", "eia_608", "unknown_text_thing"} {
		dir := t.TempDir()
		ffp := fakeFFprobe(t, dir, `cat <<'JSON'
{"streams":[{"index":0,"codec_type":"video","codec_name":"h264","width":160,"height":90},
 {"index":1,"codec_type":"subtitle","codec_name":"`+codec+`"}],
 "format":{"format_name":"matroska,webm","duration":"10.0","start_time":"0.000000"}}
JSON
`)
		ffm := fakeFFmpeg(t, dir, `echo "WEBVTT" > sub.vtt; exit 0`)
		e := newEnv(t, func(c *Config) { c.FFprobePath, c.FFmpegPath = ffp, ffm })
		e.write("b.mkv", []byte("not really a video"))
		r := e.subtitle("b.mkv", intp(1))
		if r.Code != 422 || r.errCode() != worker.CodeUnsupported {
			t.Errorf("%s: %d %.150s, want 422 unsupported", codec, r.Code, r.Body)
		}
	}
}

// TestXSubtitleEmbeddedTimeline: cue times in an embedded subtitle are on
// the protocol timeline, i.e. shifted by the container's start time.
func TestXSubtitleEmbeddedTimeline(t *testing.T) {
	needEncoders(t, "libx264", "aac", "ac3", "mov_text")
	e := newEnv(t, nil)
	e.write("s.srt", []byte("1\n00:00:06,000 --> 00:00:07,500\nsix\n\n"))
	for _, c := range []struct{ ext, codec string }{{"mkv", "srt"}, {"mp4", "mov_text"}} {
		e.genFile("off."+c.ext,
			"-itsoffset", "5", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=12",
			"-itsoffset", "5", "-i", filepath.Join(e.root, "s.srt"),
			"-map", "0:v", "-map", "1:s", "-c:v", "libx264", "-c:s", c.codec)
		pr := e.probe("films", "off."+c.ext)
		t.Logf("%s probe: %.160s", c.ext, pr.Body)
		vtt, r := xvtt(t, e, "off."+c.ext, intp(1))
		if r.Code != 200 {
			t.Errorf("%s: %d %.150s", c.ext, r.Code, r.Body)
			continue
		}
		// Both inputs are shifted by 5 s, so the cue sits at 11 s in file
		// time. Matroska keeps the 5 s start; whether MP4 does depends on
		// the ffmpeg that wrote it (6.1 writes the video from 0, later
		// versions with a 5 s edit), so the expected cue time is measured:
		// the cue's file time less the container's start.
		startS, cueS := xFileStartAndLastCue(t, filepath.Join(e.root, "off."+c.ext))
		if c.ext == "mkv" && math.Abs(startS-5) > 0.05 {
			t.Fatalf("mkv fixture starts at %.3f s, want 5 (the shift under test)", startS)
		}
		at := time.Duration(math.Round((cueS-startS)*1000)) * time.Millisecond
		cue := func(d time.Duration) string {
			return fmt.Sprintf("%02d:%02d.%03d", int(d.Minutes()), int(d.Seconds())%60, d.Milliseconds()%1000)
		}
		want := cue(at) + " --> " + cue(at+1500*time.Millisecond)
		if !strings.Contains(vtt, want) && !strings.Contains(vtt, "00:"+cue(at)+" --> 00:"+cue(at+1500*time.Millisecond)) {
			t.Errorf("%s: cue not at %s on the protocol timeline (file start %.3f s, cue %.3f s):\n%s", c.ext, cue(at), startS, cueS, vtt)
		}
	}
}

// xFileStartAndLastCue reads, with ffprobe, a file's start time and the
// presentation time of its subtitle stream's last packet (the cue), in
// seconds.
func xFileStartAndLastCue(t *testing.T, file string) (start, cue float64) {
	t.Helper()
	out := strings.TrimSpace(string(mustOutput(t, "ffprobe", "-v", "error", "-show_entries", "format=start_time", "-of", "csv=p=0", file)))
	start, err := strconv.ParseFloat(out, 64)
	if err != nil {
		t.Fatalf("start time %q", out)
	}
	pts := strings.Fields(string(mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "s", "-show_entries", "packet=pts_time", "-of", "csv=p=0", file)))
	if len(pts) == 0 {
		t.Fatal("no subtitle packets")
	}
	if cue, err = strconv.ParseFloat(strings.TrimSuffix(pts[len(pts)-1], ","), 64); err != nil {
		t.Fatalf("cue time %q", pts[len(pts)-1])
	}
	return start, cue
}

// TestXSubtitleLongLinePinsAWorkerSlot: ffmpeg's SubRip reader is
// quadratic in the length of a line (about 16 s for 1 MiB, over a minute
// for 2 MiB), and the file cap is 32 MiB, so one sidecar file can hold a
// job slot until SubtitleTimeout (5 min by default). A file the worker
// cannot convert in a reasonable time should be refused up front (a line
// cap) rather than burn a slot.
func TestXSubtitleLongLinePinsAWorkerSlot(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	e := newEnv(t, func(c *Config) { c.SubtitleTimeout = 8 * time.Second })
	e.write("longline.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\n"+strings.Repeat("x", 1<<20)+"\n\n"))
	t0 := time.Now()
	r := e.subtitle("longline.srt", nil)
	t.Logf("1 MiB single line: %d after %v", r.Code, time.Since(t0))
	if r.Code == 504 {
		t.Errorf("a 1 MiB subtitle line held a job slot until the time limit (%v): %s", time.Since(t0), r.Body)
	}
	e.assertScratchEmpty()
	xNoChildren(t, "long line")
}
