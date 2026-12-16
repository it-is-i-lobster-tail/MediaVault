package mediaworker

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

const testSRT = "1\r\n00:00:01,000 --> 00:00:02,500\r\nHello <b>there</b> & welcome\r\n\r\n" +
	"2\r\n00:00:04,000 --> 00:00:05,000\r\nSecond line\r\n\r\n"

func (e *env) subtitle(rel string, stream *int) resp {
	e.t.Helper()
	return e.jsonDo("POST", worker.PathSubtitle, worker.SubtitleRequest{Root: "films", Path: rel, Stream: stream})
}

func vttOf(t *testing.T, r resp) string {
	t.Helper()
	if r.Code != 200 {
		t.Fatalf("subtitle: %d %s", r.Code, r.Body)
	}
	var res worker.SubtitleResult
	if err := json.Unmarshal(r.Body, &res); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(res.VTT, "WEBVTT") {
		t.Errorf("not WebVTT: %.100q", res.VTT)
	}
	return res.VTT
}

func intp(n int) *int { return &n }

// Cue times are matched without the hours: ffmpeg writes "mm:ss.ttt"
// below one hour, which WebVTT allows.

func TestSubtitleFiles(t *testing.T) {
	e := newEnv(t, nil)
	e.write("a.srt", []byte(testSRT))
	vtt := vttOf(t, e.subtitle("a.srt", nil))
	for _, want := range []string{"00:01.000 --> 00:02.500", "Hello", "00:04.000 --> 00:05.000"} {
		if !strings.Contains(vtt, want) {
			t.Errorf("srt: %q missing from\n%s", want, vtt)
		}
	}
	// The JSON keeps '<', '>' and '&' as they are.
	if r := e.subtitle("a.srt", nil); strings.Contains(string(r.Body), `\u003c`) {
		t.Errorf("HTML-escaped JSON: %.200s", r.Body)
	}

	// Windows-1252 bytes (é = 0xE9) come out as UTF-8.
	e.write("latin.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nCaf\xe9 cr\xe8me\n\n"))
	if vtt := vttOf(t, e.subtitle("latin.srt", nil)); !strings.Contains(vtt, "Café crème") {
		t.Errorf("cp1252: %q", vtt)
	}
	// UTF-8 stays as it is (not re-decoded as Windows-1252).
	e.write("utf8.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nCafé ✓\n\n"))
	if vtt := vttOf(t, e.subtitle("utf8.srt", nil)); !strings.Contains(vtt, "Café ✓") {
		t.Errorf("utf8: %q", vtt)
	}
	e.write("b.vtt", []byte("WEBVTT\n\n00:00:03.000 --> 00:00:04.000\nfrom vtt\n"))
	if vtt := vttOf(t, e.subtitle("b.vtt", nil)); !strings.Contains(vtt, "00:03.000 --> 00:04.000") {
		t.Errorf("vtt: %q", vtt)
	}
	e.write("c.ass", []byte("[Script Info]\nScriptType: v4.00+\n\n[V4+ Styles]\nFormat: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding\nStyle: Default,Arial,20,&H00FFFFFF,&H000000FF,&H00000000,&H00000000,0,0,0,0,100,100,0,0,1,2,2,2,10,10,10,1\n\n[Events]\nFormat: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text\nDialogue: 0,0:00:02.00,0:00:03.00,Default,,0,0,0,,from ass\n"))
	if vtt := vttOf(t, e.subtitle("c.ass", nil)); !strings.Contains(vtt, "from ass") || !strings.Contains(vtt, "00:02.000 --> 00:03.000") {
		t.Errorf("ass: %q", vtt)
	}
	// Extension decides the demuxer; content cannot pick another one.
	e.write("evil.srt", []byte("#EXTM3U\n#EXTINF:1,\n../outside/secret.txt\n"))
	r := e.subtitle("evil.srt", nil)
	assertNoLeak(t, "playlist as srt", r.Body)
	e.write("evil.vtt", []byte("ffconcat version 1.0\nfile '../outside/secret.txt'\n"))
	assertNoLeak(t, "concat as vtt", e.subtitle("evil.vtt", nil).Body)

	wantCode(t, "txt", e.subtitle("notes.txt", nil), 404, worker.CodeNotFound)
	e.write("notes.txt", []byte(testSRT))
	wantCode(t, "txt", e.subtitle("notes.txt", nil), 422, worker.CodeUnsupported)
	e.write("noext", []byte(testSRT))
	wantCode(t, "no extension", e.subtitle("noext", nil), 422, worker.CodeUnsupported)

	// Too large an input file is refused before ffmpeg runs.
	big := filepath.Join(e.root, "big.srt")
	f, _ := os.Create(big)
	f.Truncate(maxSubtitleFileBytes + 1)
	f.Close()
	wantCode(t, "big file", e.subtitle("big.srt", nil), 422, worker.CodeUnsupported)

	// Path escapes.
	os.WriteFile(filepath.Join(e.outside, "secret.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\n"+canary+"\n\n"), 0o644)
	os.Symlink(filepath.Join(e.outside, "secret.srt"), filepath.Join(e.root, "link.srt"))
	for p, status := range map[string]int{"../outside/secret.srt": 400, e.outside + "/secret.srt": 400, "link.srt": 404, "x/../../outside/secret.srt": 400} {
		r := e.subtitle(p, nil)
		if r.Code != status {
			t.Errorf("path %q: %d %.200s, want %d", p, r.Code, r.Body, status)
		}
		assertNoLeak(t, "subtitle "+p, r.Body)
	}
	wantCode(t, "negative stream", e.subtitle("a.srt", intp(-1)), 400, worker.CodeBadRequest)
	e.assertScratchEmpty()
}

// TestSubtitleOutputCap: WebVTT over MaxSubtitleBytes is unsupported.
func TestSubtitleOutputCap(t *testing.T) {
	e := newEnv(t, nil)
	var b strings.Builder
	line := strings.Repeat("x", 200)
	for i := 0; b.Len() < worker.MaxSubtitleBytes+(1<<20); i++ {
		s, ms := i/1000, i%1000
		fmt.Fprintf(&b, "%d\n00:%02d:%02d,%03d --> 00:%02d:%02d,%03d\n%s\n\n", i+1, s/60%60, s%60, ms, s/60%60, s%60, ms, line)
	}
	e.write("huge.srt", []byte(b.String()))
	wantCode(t, "huge output", e.subtitle("huge.srt", nil), 422, worker.CodeUnsupported)
	e.assertScratchEmpty()
}

func TestSubtitleEmbedded(t *testing.T) {
	needEncoders(t, "libx264", "srt", "ass", "mov_text", "webvtt")
	e := newEnv(t, nil)
	srt := e.write("in.srt", []byte(testSRT))
	video := []string{"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=8", "-i", srt}
	// MKV with SubRip and ASS, starting at 5 s: cue times come out on the
	// file's timeline shifted to start at 0.
	e.genFile("subs.mkv", append(append([]string{}, video...), "-map", "0:v", "-map", "1:s", "-map", "1:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:s:0", "srt", "-c:s:1", "ass", "-output_ts_offset", "5")...)
	e.genFile("subs.mp4", append(append([]string{}, video...), "-map", "0:v", "-map", "1:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:s", "mov_text")...)
	for _, c := range []struct {
		file   string
		stream int
	}{{"subs.mkv", 1}, {"subs.mkv", 2}, {"subs.mp4", 1}} {
		vtt := vttOf(t, e.subtitle(c.file, intp(c.stream)))
		if !strings.Contains(vtt, "00:01.000 --> 00:02.500") || !strings.Contains(vtt, "Second line") {
			t.Errorf("%s stream %d:\n%s", c.file, c.stream, vtt)
		}
	}
	wantCode(t, "video stream", e.subtitle("subs.mkv", intp(0)), 400, worker.CodeBadRequest)
	wantCode(t, "no such stream", e.subtitle("subs.mkv", intp(9)), 404, worker.CodeNotFound)
	e.genMKV("plain.mkv", "1")
	wantCode(t, "audio stream", e.subtitle("plain.mkv", intp(1)), 400, worker.CodeBadRequest)
	e.assertScratchEmpty()
}
