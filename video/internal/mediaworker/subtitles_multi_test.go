package mediaworker

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// genSubsMKV writes a clip with a video stream (0), a SubRip stream (1),
// an ASS stream (2) and a second SubRip stream (3), starting at 5 s.
func (e *env) genSubsMKV(rel string) {
	e.t.Helper()
	srt := e.write("in.srt", []byte(testSRT))
	other := e.write("other.srt", []byte("1\n00:00:03,000 --> 00:00:04,000\nOther track\n\n"))
	e.genFile(rel, "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=8", "-i", srt, "-i", other,
		"-map", "0:v", "-map", "1:s", "-map", "1:s", "-map", "2:s",
		"-c:v", "libx264", "-preset", "ultrafast", "-c:s:0", "srt", "-c:s:1", "ass", "-c:s:2", "srt", "-output_ts_offset", "5")
}

func (e *env) subtitles(rel string, streams ...int) resp {
	e.t.Helper()
	return e.jsonDo("POST", worker.PathSubtitles, worker.SubtitlesRequest{Root: "films", Path: rel, Streams: streams})
}

// TestSubtitlesSeveralStreams: one call converts every requested stream,
// in request order, each exactly as a single-stream call does.
func TestSubtitlesSeveralStreams(t *testing.T) {
	needEncoders(t, "libx264", "srt", "ass")
	e := newEnv(t, nil)
	e.genSubsMKV("subs.mkv")
	r := e.subtitles("subs.mkv", 3, 1, 2)
	if r.Code != 200 {
		t.Fatalf("subtitles: %d %s", r.Code, r.Body)
	}
	var res worker.SubtitlesResult
	if err := json.Unmarshal(r.Body, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Subtitles) != 3 {
		t.Fatalf("%d tracks", len(res.Subtitles))
	}
	for i, st := range []int{3, 1, 2} {
		tr := res.Subtitles[i]
		if tr.Stream != st {
			t.Errorf("track %d is stream %d, want %d", i, tr.Stream, st)
		}
		if one := vttOf(t, e.subtitle("subs.mkv", intp(st))); tr.VTT != one {
			t.Errorf("stream %d differs from the single-stream call:\n%s\n---\n%s", st, tr.VTT, one)
		}
	}
	if !strings.Contains(res.Subtitles[0].VTT, "00:03.000 --> 00:04.000") || !strings.Contains(res.Subtitles[0].VTT, "Other track") {
		t.Errorf("stream 3:\n%s", res.Subtitles[0].VTT)
	}
	if !strings.Contains(res.Subtitles[1].VTT, "00:01.000 --> 00:02.500") {
		t.Errorf("stream 1:\n%s", res.Subtitles[1].VTT)
	}
	if strings.Contains(string(r.Body), `\u003c`) {
		t.Errorf("WebVTT was HTML-escaped in the JSON reply: %s", r.Body)
	}
	e.assertScratchEmpty()
}

func TestSubtitlesValidation(t *testing.T) {
	needEncoders(t, "libx264", "srt", "ass")
	e := newEnv(t, nil)
	e.genSubsMKV("subs.mkv")
	many := make([]int, worker.MaxSubtitleStreams+1)
	for i := range many {
		many[i] = i
	}
	wantCode(t, "no streams", e.subtitles("subs.mkv"), 400, worker.CodeBadRequest)
	wantCode(t, "too many streams", e.subtitles("subs.mkv", many...), 400, worker.CodeBadRequest)
	wantCode(t, "a stream twice", e.subtitles("subs.mkv", 1, 2, 1), 400, worker.CodeBadRequest)
	wantCode(t, "negative stream", e.subtitles("subs.mkv", -1), 400, worker.CodeBadRequest)
	wantCode(t, "a video stream among them", e.subtitles("subs.mkv", 1, 0), 400, worker.CodeBadRequest)
	wantCode(t, "a missing stream among them", e.subtitles("subs.mkv", 1, 9), 404, worker.CodeNotFound)
	wantCode(t, "no such file", e.subtitles("nope.mkv", 1), 404, worker.CodeNotFound)
	wantCode(t, "escaping path", e.subtitles("../outside/secret.txt", 1), 400, "")
	wantCode(t, "unknown field", e.do("POST", worker.PathSubtitles, "application/json", []byte(`{"root":"films","path":"subs.mkv","streams":[1],"x":1}`)), 400, worker.CodeBadRequest)
	r := e.do("GET", worker.PathSubtitles, "", nil)
	wantCode(t, "GET", r, 405, worker.CodeMethodNotAllowed)
	if r.Header.Get("Allow") != "POST" {
		t.Errorf("Allow %q", r.Header.Get("Allow"))
	}
	e.assertScratchEmpty()
}

// TestSubtitleTimeLimits: an embedded stream gets the long (keyframe) time
// limit, since ffmpeg reads the whole container for it; a standalone file
// keeps the short one.
func TestSubtitleTimeLimits(t *testing.T) {
	needEncoders(t, "libx264", "srt", "ass")
	e := newEnv(t, func(c *Config) { c.SubtitleTimeout = time.Millisecond; c.KeyframesTimeout = time.Minute })
	e.genSubsMKV("subs.mkv")
	e.write("a.srt", []byte(testSRT))
	wantCode(t, "standalone file under a 1 ms limit", e.subtitle("a.srt", nil), 504, worker.CodeTimeout)
	wantCode(t, "embedded stream", e.subtitle("subs.mkv", intp(1)), 200, "")
	wantCode(t, "several embedded streams", e.subtitles("subs.mkv", 1, 2), 200, "")

	e2 := newEnv(t, func(c *Config) { c.SubtitleTimeout = time.Minute; c.KeyframesTimeout = time.Millisecond })
	e2.genSubsMKV("subs.mkv")
	wantCode(t, "embedded stream under a 1 ms keyframe limit", e2.subtitle("subs.mkv", intp(1)), 504, worker.CodeTimeout)
	wantCode(t, "several streams under a 1 ms keyframe limit", e2.subtitles("subs.mkv", 1), 504, worker.CodeTimeout)
}
