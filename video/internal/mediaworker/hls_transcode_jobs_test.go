package mediaworker

import (
	"context"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// The job model of transcoding jobs: bounded lookahead with the encoder
// stopped once it is full, the transcode cap, and the bit rate.

// tcClip writes an H.264 clip of secs seconds at size and returns its
// uniform plan at stepMS.
func (e *env) tcClip(rel string, secs int, size string, stepMS int64, extra ...string) []int64 {
	e.t.Helper()
	d := itoa(secs)
	args := []string{"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=25:duration=" + d}
	args = append(args, extra...)
	args = append(args, "-c:v", "libx264", "-preset", "ultrafast", "-g", "250")
	e.genFile(rel, args...)
	return uniformPlan(int64(secs)*1000, stepMS)
}

// storedRange is the lowest and highest segment job id keeps (-1, -1 for
// none).
func (e *env) storedRange(id string) (lo, hi int) {
	e.t.Helper()
	j := e.srv.hls.liveJob(id)
	if j == nil {
		e.t.Fatalf("job %s gone", id)
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	lo, hi = -1, -1
	for i := range j.segs {
		if lo < 0 || i < lo {
			lo = i
		}
		hi = max(hi, i)
	}
	return lo, hi
}

// TestHLSTranscodeLookaheadStops: a transcoding run stops once it has
// produced hlsTranscodeLookahead segments past the last request, so no
// ffmpeg is left running shortly after a request, whatever the general
// lookahead; a request near the end of what is ready starts the next run
// ahead of the player; a far request starts one there.
func TestHLSTranscodeLookaheadStops(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil) // general lookahead: the default 48
	starts := e.tcClip("long.mkv", 80, "160x90", 2000)
	if len(starts) != 40 {
		t.Fatalf("plan %v", starts)
	}
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, transcodeRequest("long.mkv", starts, 160, 90, 200_000, false)), 200, "")
	settle := func(what string, lastReq int) {
		t.Helper()
		xNoChildren(t, what)
		_, hi := e.storedRange(id)
		if hi > lastReq+hlsTranscodeLookahead {
			t.Errorf("%s: produced up to segment %d, last request %d, lookahead %d", what, hi, lastReq, hlsTranscodeLookahead)
		}
	}
	wantCode(t, "segment 0", e.segment(id, 0), 200, "")
	eventually(t, 30*time.Second, "lookahead produced", func() bool { _, hi := e.storedRange(id); return hi >= hlsTranscodeLookahead })
	settle("after segment 0", 0)

	// Served from what is ready: no run while enough lies ahead...
	wantCode(t, "segment 3", e.segment(id, 3), 200, "")
	settle("after segment 3", 3)
	// ...and the next run once fewer than hlsTranscodeRefill do.
	wantCode(t, "segment 4", e.segment(id, 4), 200, "")
	eventually(t, 30*time.Second, "refill produced", func() bool { _, hi := e.storedRange(id); return hi >= 4+hlsTranscodeLookahead })
	settle("after segment 4", 4)
	j := e.srv.hls.liveJob(id)
	j.mu.Lock()
	misses := j.misses
	j.mu.Unlock()
	for n := 5; n <= 12; n++ {
		wantCode(t, "in order", e.segment(id, n), 200, "")
		time.Sleep(300 * time.Millisecond) // a player at several times real time
	}
	j.mu.Lock()
	if j.misses != misses {
		t.Errorf("%d in-order requests waited for a run", j.misses-misses)
	}
	j.mu.Unlock()
	settle("after segment 12", 12)

	// A far request.
	wantCode(t, "segment 30", e.segment(id, 30), 200, "")
	settle("after segment 30", 30)
	if lo, _ := e.storedRange(id); lo < 30-hlsKeepBehind {
		t.Errorf("segments from %d kept after a far seek", lo)
	}
	wantCode(t, "delete", e.do("DELETE", jobPath(id), "", nil), 204, "")
	eventually(t, 5*time.Second, "slots released", func() bool { return e.srv.hls.transcodes.Load() == 0 })
}

// TestHLSTranscodeIdleRemoval: a transcoding job nobody asks for is
// removed like any job, its encoder with it.
func TestHLSTranscodeIdleRemoval(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, func(c *Config) { c.HLSIdleTimeout = 500 * time.Millisecond })
	starts := e.tcClip("c.mkv", 30, "160x90", 2000)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)), 200, "")
	wantCode(t, "segment 0", e.segment(id, 0), 200, "")
	eventually(t, 10*time.Second, "idle job removed", func() bool { return len(e.hlsDirs()) == 0 })
	xNoChildren(t, "idle removal")
	wantCode(t, "after idle removal", e.segment(id, 1), 404, worker.CodeJobNotFound)
	if n := e.srv.hls.transcodes.Load(); n != 0 {
		t.Errorf("%d transcode slots held after the job went", n)
	}
}

// hangingTranscodes is an ffmpeg whose transcoding runs (and only those)
// sleep without producing a file: each holds a transcode slot until it is
// stopped.
func hangingTranscodes(t *testing.T) func(*Config) {
	t.Helper()
	p := fakeFFmpeg(t, t.TempDir(), `
case "$*" in *libx264*) sleep 60; exit 0;; esac
exec `+realFFmpeg(t)+` "$@"
`)
	return func(c *Config) { c.FFmpegPath = p }
}

func realFFmpeg(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	return p
}

// runOf returns job id's current run and whether it holds a slot and is
// producing.
func (e *env) runOf(id string) (r *hlsRun, live bool) {
	e.t.Helper()
	j := e.srv.hls.liveJob(id)
	if j == nil {
		return nil, false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.run, j.run != nil && j.run.slot && !j.run.ended
}

// TestHLSTranscodeCap: at MaxTranscodes running encoders, a request that
// needs another is answered busy at once, unless a run of its own group
// that nobody waits on can be stopped for it (a player switching
// variants); a waited-on run is never stopped.
func TestHLSTranscodeCap(t *testing.T) {
	needEncoders(t, "libx264")
	mod := hangingTranscodes(t)
	e := newEnv(t, func(c *Config) { mod(c); c.MaxTranscodes = 2 })
	starts := e.tcClip("c.mkv", 30, "320x180", 6000)
	groupA, groupB, groupC := testJobID(901), testJobID(902), testJobID(903)
	job := func(id, group string, w, h int) {
		t.Helper()
		req := transcodeRequest("c.mkv", starts, w, h, 400_000, false)
		req.Group = group
		wantCode(t, "create "+id, e.createJob(id, req), 200, "")
	}
	a0, a1, b0, b1, c0 := testJobID(1), testJobID(2), testJobID(3), testJobID(4), testJobID(5)
	job(a0, groupA, 320, 180)
	job(a1, groupA, 160, 90)
	job(b0, groupB, 320, 180)
	job(b1, groupB, 160, 90)
	job(c0, groupC, 320, 180)

	// start has a request start a run on id and gives up waiting for it;
	// the run goes on, holding its slot, with nobody waiting.
	start := func(id string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		// A request whose caller went away gets no answer.
		e.doCtx(ctx, "GET", jobPath(id)+"/segments/1", "", nil)
		if _, live := e.runOf(id); !live {
			t.Fatalf("%s: no live run", id)
		}
	}
	start(a0)
	start(b0)
	if n := e.srv.hls.transcodes.Load(); n != 2 {
		t.Fatalf("%d slots taken, want 2", n)
	}
	if n := len(xChildren(t)); n != 2 {
		t.Errorf("%d ffmpeg children, want 2", n)
	}

	// Another group: busy, at once, and nobody's run is touched.
	t0 := time.Now()
	r := e.segment(c0, 0)
	wantCode(t, "third group at the cap", r, 503, worker.CodeBusy)
	if !strings.Contains(string(r.Body), "transcode limit") || r.Header.Get("Retry-After") == "" {
		t.Errorf("busy answer %s %v", r.Body, r.Header)
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Errorf("busy answer took %v", d)
	}
	wantCode(t, "init of the third group at the cap", e.initSeg(c0), 503, worker.CodeBusy)
	for _, id := range []string{a0, b0} {
		if _, live := e.runOf(id); !live {
			t.Errorf("%s stopped for another group", id)
		}
	}

	// Group A switches variant: a0's run, which nobody waits on, makes
	// room.
	a0run, _ := e.runOf(a0)
	start(a1)
	select {
	case <-a0run.done:
	case <-time.After(5 * time.Second):
		t.Error("a0's run not stopped for a1")
	}
	if _, live := e.runOf(b0); !live {
		t.Error("b0 stopped for group A")
	}
	if n := e.srv.hls.transcodes.Load(); n != 2 {
		t.Errorf("%d slots taken after the switch, want 2", n)
	}
	eventually(t, 5*time.Second, "two ffmpeg children", func() bool { return len(xChildren(t)) == 2 })

	// A run somebody waits on is not stopped: with b0 waited on, b1 is
	// busy.
	ctx, cancel := context.WithCancel(context.Background())
	waiter := make(chan resp, 1)
	go func() { waiter <- e.doCtx(ctx, "GET", jobPath(b0)+"/segments/1", "", nil) }()
	eventually(t, 5*time.Second, "b0 waited on", func() bool {
		j := e.srv.hls.liveJob(b0)
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.active > 0
	})
	wantCode(t, "variant switch while the other variant is waited on", e.segment(b1, 0), 503, worker.CodeBusy)
	if _, live := e.runOf(b0); !live {
		t.Error("a waited-on run was stopped")
	}
	cancel()
	<-waiter

	for _, id := range []string{a0, a1, b0, b1, c0} {
		e.do("DELETE", jobPath(id), "", nil)
	}
	xNoChildren(t, "after delete")
	if n := e.srv.hls.transcodes.Load(); n != 0 {
		t.Errorf("%d slots held after every job went", n)
	}
	e.assertScratchEmpty()
}

// TestHLSTranscodeVariantSwitch: with one transcode slot, a player that
// fetches from one variant, then switches to another and back, is served
// every time with real encoders.
func TestHLSTranscodeVariantSwitch(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, func(c *Config) { c.MaxTranscodes = 1 })
	starts := e.tcClip("c.mkv", 60, "320x180", 2000)
	group := testJobID(900)
	hi, lo := testJobID(1), testJobID(2)
	for _, c := range []struct {
		id   string
		w, h int
	}{{hi, 320, 180}, {lo, 160, 90}} {
		req := transcodeRequest("c.mkv", starts, c.w, c.h, 300_000, false)
		req.Group = group
		wantCode(t, "create", e.createJob(c.id, req), 200, "")
	}
	for i, step := range []struct {
		id string
		n  int
	}{{hi, 0}, {hi, 1}, {lo, 2}, {lo, 3}, {hi, 4}, {lo, 5}, {hi, 20}} {
		wantCode(t, "step "+itoa(i), e.segment(step.id, step.n), 200, "")
	}
	for _, id := range []string{hi, lo} {
		e.do("DELETE", jobPath(id), "", nil)
	}
	xNoChildren(t, "after delete")
	if n := e.srv.hls.transcodes.Load(); n != 0 {
		t.Errorf("%d slots held after every job went", n)
	}
}

// TestHLSTranscodeBitRate: over a long enough clip of hard-to-compress
// content the average rate is near the target, and no segment holds more
// than the VBV model allows (MaxRate for its duration plus a full buffer
// of 2 x BitRate), with some slack for container overhead.
func TestHLSTranscodeBitRate(t *testing.T) {
	needEncoders(t, "libx264")
	if testing.Short() {
		t.Skip("-short")
	}
	e := newEnv(t, nil)
	const secs = 48
	starts := e.tcClip("noise.mkv", secs, "640x360", 6000, "-vf", "noise=alls=24:allf=t")
	const target = 1_000_000
	req := transcodeRequest("noise.mkv", starts, 640, 360, target, false)
	id := testJobID(1)
	order := []int{3}
	f := e.fetchTranscode(id, req, order)
	var total int64
	for n, seg := range f.segs {
		end := int64(secs * 1000)
		if n+1 < len(starts) {
			end = starts[n+1]
		}
		durS := float64(end-starts[n]) / 1000
		bits := float64(len(seg) * 8)
		total += int64(len(seg))
		limit := (float64(req.Video.MaxRate)*durS + float64(2*target)) * 1.1
		t.Logf("segment %d: %.0f kb/s", n, bits/durS/1000)
		if bits > limit {
			t.Errorf("segment %d: %.0f bits in %.1f s, VBV allows %.0f", n, bits, durS, limit/1.1)
		}
	}
	avg := float64(total*8) / secs
	t.Logf("average %.0f kb/s, target %d", avg/1000, target/1000)
	if math.Abs(avg-target)/target > 0.2 {
		t.Errorf("average %.0f b/s, target %d", avg, target)
	}
	e.do("DELETE", jobPath(id), "", nil)
}

// TestHLSTranscodeScratchFiles: a transcoding run writes only inside its
// job's directory, which goes with the job.
func TestHLSTranscodeScratchFiles(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	starts := e.tcClip("c.mkv", 12, "160x90", 6000)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)), 200, "")
	wantCode(t, "segment", e.segment(id, 1), 200, "")
	ents, _ := os.ReadDir(e.scratch)
	for _, en := range ents {
		if !strings.HasPrefix(en.Name(), "hls-") {
			t.Errorf("unexpected scratch entry %s", filepath.Join(e.scratch, en.Name()))
		}
	}
	e.do("DELETE", jobPath(id), "", nil)
	e.assertScratchEmpty()
}
