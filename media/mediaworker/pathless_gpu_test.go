package mediaworker

import (
	"bytes"
	"context"
	"log/slog"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The GPU check encodes in a scratch directory of its own. When that
// directory cannot be made, the error quotes its path; none of the lines
// that carry the check's failure (the start-up reason in auto mode, and
// the re-check's warning, info and debug lines) may name it (MED-105).
func TestGPUCheckFailureLogsNoPath(t *testing.T) {
	needTools(t)
	parent := t.TempDir()
	// Never made: MkdirTemp inside it fails whoever runs the test.
	scratch := filepath.Join(parent, "scratchdir-marker", "inner-marker")
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	var logs bytes.Buffer
	s := &Server{
		cfg: Config{
			HWAccel: HWAccelAuto, goos: "linux", FFmpegPath: ffmpeg, ScratchDir: scratch,
			MaxGPUTranscodes: 1, DRIDir: t.TempDir(),
		},
		log: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
	}
	s.hls = &hlsManager{s: s}
	g := newGPU(s)
	defer g.cancel()
	s.gpu = g
	have := map[string]map[string]bool{
		"encoders": {"h264_nvenc": true},
		"filters":  {"color": true},
	}
	if err := g.start(context.Background(), t.TempDir(), have); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "no GPU transcoding") {
		t.Fatalf("the start-up failure was not reached; log: %q", logs.String())
	}
	// A re-check with no earlier pass logs at debug, after a pass at info,
	// and while the GPU was on at warn.
	recheck := func(passed, ok bool) {
		t.Helper()
		g.passed.Store(passed)
		g.ok.Store(ok)
		g.recheckAfterFailure = 0
		g.recheck(false)
		g.wg.Wait()
	}
	recheck(false, false)
	recheck(true, false)
	recheck(true, true)
	out := logs.String()
	for _, want := range []string{"level=DEBUG msg=\"GPU encoder check still failing\"", "level=INFO msg=\"GPU encoder check still failing\"", "level=WARN msg=\"GPU encoder check failed; GPU transcoding off\""} {
		if !strings.Contains(out, want) {
			t.Errorf("the line %s was not reached; log: %q", want, out)
		}
	}
	for _, leak := range []string{parent, "scratchdir-marker", "inner-marker", "gpu-"} {
		if strings.Contains(out, leak) {
			t.Errorf("log names %q: %q", leak, out)
		}
	}
}
