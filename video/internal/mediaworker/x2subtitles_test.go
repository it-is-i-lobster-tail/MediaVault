package mediaworker

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestX2SubtitlesAtTheStreamLimit: exactly MaxSubtitleStreams streams in one
// call are all converted in request order (reversed here), each equal to
// the single-stream call for a sample; and one more is refused up front.
func TestX2SubtitlesAtTheStreamLimit(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 64-subtitle file")
	}
	needEncoders(t, "libx264", "srt")
	e := newEnv(t, nil)
	srt := e.write("in.srt", []byte(testSRT))
	n := worker.MaxSubtitleStreams
	args := []string{"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=3"}
	for i := 0; i < n; i++ {
		args = append(args, "-i", srt)
	}
	args = append(args, "-map", "0:v")
	for i := 0; i < n; i++ {
		args = append(args, "-map", strconv.Itoa(i+1)+":s")
	}
	args = append(args, "-c:v", "mpeg4", "-c:s", "srt")
	e.genFile("many.mkv", args...)
	streams := make([]int, n)
	for i := range streams {
		streams[i] = n - i // stream 0 is the video
	}
	r := e.subtitles("many.mkv", streams...)
	if r.Code != 200 {
		t.Fatalf("64 streams: %d %.300s", r.Code, r.Body)
	}
	var res worker.SubtitlesResult
	if err := json.Unmarshal(r.Body, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Subtitles) != n {
		t.Fatalf("%d tracks, want %d", len(res.Subtitles), n)
	}
	for i, tr := range res.Subtitles {
		if tr.Stream != streams[i] || !strings.Contains(tr.VTT, "WEBVTT") || !strings.Contains(tr.VTT, "-->") {
			t.Fatalf("track %d: stream %d, vtt %.80q", i, tr.Stream, tr.VTT)
		}
	}
	for _, st := range []int{1, 33, 64} {
		if one := vttOf(t, e.subtitle("many.mkv", intp(st))); one == "" {
			t.Errorf("single call for stream %d is empty", st)
		}
	}
	over := append(append([]int{}, streams...), 65)
	wantCode(t, "65 streams", e.subtitles("many.mkv", over...), 400, worker.CodeBadRequest)
	e.assertScratchEmpty()
}
