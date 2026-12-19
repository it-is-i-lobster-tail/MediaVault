package mediaworker

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// xStallOnce is an ffmpeg whose first HLS run stalls (no output at all)
// and whose later runs are the real thing: a transient fault, such as a
// network share that hangs for a moment.
func xStallOnce(t *testing.T) func(*Config) {
	t.Helper()
	real, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	marker := filepath.Join(t.TempDir(), "stalled")
	p := fakeFFmpeg(t, t.TempDir(), `
case "$*" in *-segment_format*)
  if [ ! -e `+marker+` ]; then : > `+marker+`; sleep 30; exit 0; fi;;
esac
exec `+real+` "$@"
`)
	return func(c *Config) { c.FFmpegPath = p }
}

// TestXJobRecoversFromTransientFailure: one run that made no progress
// (HLSSegmentWait) fails the requests waiting on it. By contract (see
// worker.CodeJobNotFound) the failed job is then removed: later requests
// get job_not_found, and MediaVault re-creates the job with the same id,
// which must start a new run and succeed.
func TestXJobRecoversFromTransientFailure(t *testing.T) {
	needTools(t)
	needEncoders(t, "libx264", "aac", "ac3")
	mod := xStallOnce(t)
	e := newEnv(t, func(c *Config) { mod(c); c.HLSSegmentWait = 800 * time.Millisecond })
	e.genAV("clip.mkv", 12)
	kf := e.keyframes("clip.mkv", 0)
	fx := hlsFixture{rel: "clip.mkv", starts: planSegments(kf.TimesMS, 2000)}
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	first := e.segment(id, 1)
	if first.Code == 200 {
		t.Fatalf("the stalled first run produced a segment: the fault was not injected")
	}
	t.Logf("first request: %d %s", first.Code, first.Body)
	// The failed job is removed: its process, its scratch and its slot.
	eventually(t, 5*time.Second, "failed job removed", func() bool { _, err := e.srv.hls.get(id); return err != nil })
	xNoChildren(t, "failed job")
	eventually(t, 5*time.Second, "failed job's scratch removed", func() bool {
		ents, _ := os.ReadDir(e.scratch)
		return len(ents) == 0
	})
	wantCode(t, "segment after the failure", e.segment(id, 1), 404, worker.CodeJobNotFound)
	// MediaVault re-creates the job; the stall is over, so it works.
	wantCode(t, "re-create", e.createJob(id, fx.video()), 200, "")
	for _, n := range []int{1, 3, 2} {
		if r := e.segment(id, n); r.Code != 200 {
			t.Errorf("segment %d after re-creating: %d %.120s", n, r.Code, r.Body)
		}
	}
	e.do("DELETE", jobPath(id), "", nil)
	xNoChildren(t, "recover")
	e.assertScratchEmpty()
}

// TestXStaleScratchRemovedAtStart: a worker that was killed (OOM, node
// drain) leaves job and HLS directories in its scratch subdirectory, up to
// HLSScratchBytes each; the next worker removes them when it starts, and
// touches nothing outside its own subdirectory.
func TestXStaleScratchRemovedAtStart(t *testing.T) {
	needTools(t)
	base := t.TempDir()
	scratch := filepath.Join(base, "scratch")
	own := filepath.Join(scratch, scratchSubdir)
	for _, d := range []string{"hls-123456/run-1", "job-987654", "start-111"} {
		if err := os.MkdirAll(filepath.Join(own, d), 0o700); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(own, d, "seg-1.m4s"), make([]byte, 1<<20), 0o600)
	}
	os.WriteFile(filepath.Join(own, "loose.m4s"), []byte("x"), 0o600)
	// Someone else's files next to the worker's subdirectory.
	os.MkdirAll(filepath.Join(scratch, "hls-999"), 0o700)
	os.WriteFile(filepath.Join(scratch, "other.txt"), []byte("keep"), 0o600)
	root := filepath.Join(base, "root")
	os.MkdirAll(root, 0o755)
	srv, err := New(t.Context(), Config{Roots: map[string]string{"films": root}, ScratchDir: scratch, ScratchOnDisk: true})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	ents, _ := os.ReadDir(own)
	for _, en := range ents {
		t.Errorf("stale scratch entry %q from a previous worker still on disk after start", en.Name())
	}
	if fi, err := os.Stat(own); err != nil || fi.Mode().Perm() != 0o700 {
		t.Errorf("worker scratch subdirectory: %v %v", fi, err)
	}
	for _, keep := range []string{"hls-999", "other.txt"} {
		if _, err := os.Stat(filepath.Join(scratch, keep)); err != nil {
			t.Errorf("%s outside the worker's subdirectory was touched: %v", keep, err)
		}
	}
}
