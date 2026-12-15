package mediaworker

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// hlsFixture is a clip with its keyframe plan.
type hlsFixture struct {
	rel    string
	starts []int64
}

// newHLSEnv builds a worker and a clip of secs seconds planned at
// targetMS segments.
func newHLSEnv(t *testing.T, secs int, targetMS int64, mod func(*Config)) (*env, hlsFixture) {
	t.Helper()
	needEncoders(t, "libx264", "aac", "ac3")
	e := newEnv(t, mod)
	e.genAV("clip.mkv", secs)
	kf := e.keyframes("clip.mkv", 0)
	return e, hlsFixture{rel: "clip.mkv", starts: planSegments(kf.TimesMS, targetMS)}
}

func (f hlsFixture) video() worker.HLSJobRequest {
	return worker.HLSJobRequest{Root: "films", Path: f.rel, Kind: worker.HLSKindVideo, Stream: 0, SegmentStartsMS: f.starts}
}

func (f hlsFixture) audio(mode string) worker.HLSJobRequest {
	return worker.HLSJobRequest{Root: "films", Path: f.rel, Kind: worker.HLSKindAudio, Stream: 1,
		Audio: &worker.HLSAudio{Mode: mode}, SegmentStartsMS: f.starts}
}

func wantCode(t *testing.T, what string, r resp, status int, code string) {
	t.Helper()
	if r.Code != status || (code != "" && r.errCode() != code) {
		t.Errorf("%s: %d %q (%.200s), want %d %q", what, r.Code, r.errCode(), r.Body, status, code)
	}
}

// hlsDirs lists the HLS job directories in the scratch dir.
func (e *env) hlsDirs() []string {
	e.t.Helper()
	m, _ := filepath.Glob(filepath.Join(e.scratch, "hls-*"))
	return m
}

func TestHLSJobLifecycle(t *testing.T) {
	e, fx := newHLSEnv(t, 20, 6000, nil)
	id := testJobID(1)
	req := fx.video()

	// Create is idempotent for an equal request.
	for i := 0; i < 2; i++ {
		r := e.createJob(id, req)
		wantCode(t, "create", r, 200, "")
		if !bytes.Contains(r.Body, []byte(`"segments":`+strconv.Itoa(len(fx.starts)))) {
			t.Errorf("create body %s", r.Body)
		}
	}
	if n := len(e.hlsDirs()); n != 1 {
		t.Errorf("%d job dirs after two creates of one job", n)
	}
	// A different request under the same id conflicts.
	other := req
	other.SegmentStartsMS = fx.starts[:len(fx.starts)-1]
	wantCode(t, "create different plan", e.createJob(id, other), 409, worker.CodeConflict)
	other = fx.audio(worker.HLSAudioCopy)
	wantCode(t, "create different kind", e.createJob(id, other), 409, worker.CodeConflict)

	// Lazily started: no ffmpeg before the first request.
	j, err := e.srv.hls.get(id)
	if err != nil {
		t.Fatal(err)
	}
	j.mu.Lock()
	started := j.run != nil
	j.mu.Unlock()
	if started {
		t.Error("job started ffmpeg before any request")
	}

	wantCode(t, "init", e.initSeg(id), 200, "")
	r := e.segment(id, 1)
	wantCode(t, "segment 1", r, 200, "")
	if r.Header.Get("Content-Type") != "video/mp4" || r.Header.Get("Content-Length") != strconv.Itoa(len(r.Body)) {
		t.Errorf("segment headers %v", r.Header)
	}

	// Bad segment numbers.
	wantCode(t, "segment past the end", e.segment(id, len(fx.starts)), 404, worker.CodeNotFound)
	for _, n := range []string{"-1", "01", "1e3", "x", "+1", "99999999999999999999"} {
		wantCode(t, "segment "+n, e.do("GET", jobPath(id)+"/segments/"+n, "", nil), 400, worker.CodeBadRequest)
	}
	// Bad and unknown ids.
	for _, bad := range []string{"nope", strings.ToUpper(id) + "0", "00000000-0000-4000-8000-00000000000g", "..%2f..%2fetc"} {
		wantCode(t, "id "+bad, e.do("GET", jobPath(bad)+"/init.mp4", "", nil), 400, worker.CodeBadRequest)
		wantCode(t, "put id "+bad, e.createJob(bad, req), 400, worker.CodeBadRequest)
		wantCode(t, "delete id "+bad, e.do("DELETE", jobPath(bad), "", nil), 400, worker.CodeBadRequest)
	}
	unknown := testJobID(99)
	wantCode(t, "unknown init", e.initSeg(unknown), 404, worker.CodeJobNotFound)
	wantCode(t, "unknown segment", e.segment(unknown, 0), 404, worker.CodeJobNotFound)

	// Delete is idempotent and removes everything.
	wantCode(t, "delete", e.do("DELETE", jobPath(id), "", nil), 204, "")
	wantCode(t, "delete again", e.do("DELETE", jobPath(id), "", nil), 204, "")
	wantCode(t, "delete unknown", e.do("DELETE", jobPath(unknown), "", nil), 204, "")
	wantCode(t, "segment after delete", e.segment(id, 0), 404, worker.CodeJobNotFound)
	wantCode(t, "init after delete", e.initSeg(id), 404, worker.CodeJobNotFound)
	e.assertScratchEmpty()

	// Re-creating after a delete starts afresh, even with another plan.
	wantCode(t, "re-create", e.createJob(id, other), 200, "")
	wantCode(t, "re-created segment", e.segment(id, 0), 200, "")
}

func TestHLSMethodsAndRoutes(t *testing.T) {
	e := newEnv(t, nil)
	id := testJobID(1)
	for _, c := range []struct{ method, path, allow string }{
		{"POST", jobPath(id), "GET, HEAD, PUT, DELETE"},
		{"PATCH", jobPath(id), "GET, HEAD, PUT, DELETE"},
		{"PUT", jobPath(id) + "/init.mp4", "GET, HEAD"},
		{"DELETE", jobPath(id) + "/segments/0", "GET, HEAD"},
		{"GET", worker.PathKeyframes, "POST"},
		{"PUT", worker.PathSubtitle, "POST"},
	} {
		r := e.do(c.method, c.path, "", nil)
		if r.Code != 405 || r.Header.Get("Allow") != c.allow || r.errCode() != worker.CodeMethodNotAllowed {
			t.Errorf("%s %s: %d Allow %q %s", c.method, c.path, r.Code, r.Header.Get("Allow"), r.Body)
		}
	}
	// GET on a job is its status: an unknown one is job_not_found.
	wantCode(t, "status of an unknown job", e.do("GET", jobPath(id), "", nil), 404, worker.CodeJobNotFound)
	for _, p := range []string{worker.PathHLSJobs, worker.PathHLSJobs + "/", jobPath(id) + "/segments", jobPath(id) + "/other"} {
		wantCode(t, "GET "+p, e.do("GET", p, "", nil), 404, worker.CodeNotFound)
	}
}

func TestHLSCreateValidation(t *testing.T) {
	e, fx := newHLSEnv(t, 14, 6000, nil)
	e.genMKV("mpeg4.mkv", "2") // mpeg4 video copies into HLS, mp2 audio does not
	id := testJobID(1)
	audio := func(mode string, ch, br int) worker.HLSJobRequest {
		r := fx.audio(mode)
		r.Audio.Channels, r.Audio.BitRate = ch, br
		return r
	}
	mod := func(f func(*worker.HLSJobRequest)) worker.HLSJobRequest {
		r := fx.video()
		r.SegmentStartsMS = append([]int64{}, fx.starts...)
		f(&r)
		return r
	}
	tooMany := make([]int64, worker.MaxHLSSegments+1)
	for i := range tooMany {
		tooMany[i] = int64(i)
	}
	bad := map[string]worker.HLSJobRequest{
		"kind":             mod(func(r *worker.HLSJobRequest) { r.Kind = "subtitle" }),
		"video with audio": mod(func(r *worker.HLSJobRequest) { r.Audio = &worker.HLSAudio{Mode: "copy"} }),
		"audio without":    mod(func(r *worker.HLSJobRequest) { r.Kind = worker.HLSKindAudio }),
		"mode":             audio("opus", 0, 0),
		"copy channels":    audio(worker.HLSAudioCopy, 2, 0),
		"aac channels":     audio(worker.HLSAudioAAC, 9, 0),
		"eac3 channels":    audio(worker.HLSAudioEAC3, 8, 0),
		"flac channels":    audio(worker.HLSAudioFLAC, 9, 0),
		"flac bit rate":    audio(worker.HLSAudioFLAC, 8, 1_000_000),
		"aac bit rate":     audio(worker.HLSAudioAAC, 2, 10_000_000),
		"negative":         audio(worker.HLSAudioAAC, -2, 0),
		"tag on audio":     func() worker.HLSJobRequest { r := fx.audio(worker.HLSAudioCopy); r.TagHVC1 = true; return r }(),
		"empty plan":       mod(func(r *worker.HLSJobRequest) { r.SegmentStartsMS = nil }),
		"plan not at 0":    mod(func(r *worker.HLSJobRequest) { r.SegmentStartsMS[0] = 5 }),
		"plan decreasing":  mod(func(r *worker.HLSJobRequest) { r.SegmentStartsMS[1] = 0 }),
		"plan too long":    mod(func(r *worker.HLSJobRequest) { r.SegmentStartsMS = tooMany }),
		"plan past end":    mod(func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 60_000} }),
		"plan absurd":      mod(func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 1 << 60} }),
		"negative stream":  mod(func(r *worker.HLSJobRequest) { r.Stream = -1 }),
		"video on audio":   mod(func(r *worker.HLSJobRequest) { r.Stream = 1 }),
		"audio on video":   func() worker.HLSJobRequest { r := fx.audio(worker.HLSAudioCopy); r.Stream = 0; return r }(),
	}
	for name, req := range bad {
		r := e.createJob(id, req)
		if name == "plan too long" {
			// Over the request size cap or the count check: refused either way.
			if r.Code != 400 {
				t.Errorf("%s: %d %.200s", name, r.Code, r.Body)
			}
			continue
		}
		wantCode(t, name, r, 400, worker.CodeBadRequest)
	}
	wantCode(t, "unknown field", e.do("PUT", jobPath(id), "application/json", []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0],"x":1}`)), 400, worker.CodeBadRequest)
	wantCode(t, "trailing data", e.do("PUT", jobPath(id), "application/json", []byte(`{"root":"films","path":"clip.mkv","kind":"video","stream":0,"segment_starts_ms":[0]} {}`)), 400, worker.CodeBadRequest)
	wantCode(t, "no such stream", e.createJob(id, mod(func(r *worker.HLSJobRequest) { r.Stream = 9 })), 404, worker.CodeNotFound)
	wantCode(t, "mp2 copy", e.createJob(id, worker.HLSJobRequest{Root: "films", Path: "mpeg4.mkv", Kind: "audio", Stream: 1,
		Audio: &worker.HLSAudio{Mode: "copy"}, SegmentStartsMS: []int64{0}}), 422, worker.CodeUnsupported)
	// The same mp2 converts.
	wantCode(t, "mp2 to aac", e.createJob(id, worker.HLSJobRequest{Root: "films", Path: "mpeg4.mkv", Kind: "audio", Stream: 1,
		Audio: &worker.HLSAudio{Mode: "aac"}, SegmentStartsMS: []int64{0}}), 200, "")
	if n := len(e.hlsDirs()); n != 1 {
		t.Errorf("%d job dirs after refused creates, want 1", n)
	}
	// MPEG-4 Part 2 video is copied.
	wantCode(t, "mpeg4 video", e.createJob(testJobID(99), worker.HLSJobRequest{Root: "films", Path: "mpeg4.mkv", Kind: "video", SegmentStartsMS: []int64{0}}), 200, "")
}

// TestHLSPathEscapes: a job's file is resolved like every other request's.
func TestHLSPathEscapes(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, nil)
	if err := os.Symlink(filepath.Join(e.outside, "secret.txt"), filepath.Join(e.root, "link.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(e.outside, filepath.Join(e.root, "out")); err != nil {
		t.Fatal(err)
	}
	cases := map[string]int{
		"../outside/secret.txt":    400,
		"/etc/passwd":              400,
		e.outside + "/secret.txt":  400,
		"a/../../outside/x.mkv":    400,
		"link.mkv":                 404,
		"out/secret.txt":           404,
		"missing.mkv":              404,
		"clip.mkv\x00../../passwd": 400,
	}
	for p, status := range cases {
		req := fx.video()
		req.Path = p
		r := e.createJob(testJobID(1), req)
		if r.Code != status {
			t.Errorf("path %q: %d %.200s, want %d", p, r.Code, r.Body, status)
		}
		assertNoLeak(t, "create "+p, r.Body)
	}
	req := fx.video()
	req.Root = "nope"
	wantCode(t, "unknown root", e.createJob(testJobID(1), req), 404, worker.CodeNotFound)
	if n := len(e.hlsDirs()); n != 0 {
		t.Errorf("%d job dirs after refused creates", n)
	}
}

func TestHLSConcurrentCap(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) { c.MaxHLSJobs = 2 })
	wantCode(t, "job 1", e.createJob(testJobID(1), fx.video()), 200, "")
	wantCode(t, "job 2", e.createJob(testJobID(2), fx.audio(worker.HLSAudioCopy)), 200, "")
	r := e.createJob(testJobID(3), fx.video())
	wantCode(t, "job 3 over the cap", r, 503, worker.CodeBusy)
	if r.Header.Get("Retry-After") == "" {
		t.Error("busy without Retry-After")
	}
	// An existing job is still confirmed at the cap.
	wantCode(t, "job 1 again", e.createJob(testJobID(1), fx.video()), 200, "")
	wantCode(t, "delete job 1", e.do("DELETE", jobPath(testJobID(1)), "", nil), 204, "")
	wantCode(t, "job 3 after a delete", e.createJob(testJobID(3), fx.video()), 200, "")
}

func TestHLSIdleRemoval(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) { c.HLSIdleTimeout = 300 * time.Millisecond })
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	wantCode(t, "segment", e.segment(id, 0), 200, "")
	eventually(t, 5*time.Second, "idle job removal", func() bool {
		_, err := e.srv.hls.get(id)
		return err != nil
	})
	wantCode(t, "segment after idle", e.segment(id, 0), 404, worker.CodeJobNotFound)
	e.assertScratchEmpty()
}

// TestHLSIdleWhileWaiting: a request blocked on a segment keeps the job
// alive past the idle timeout.
func TestHLSIdleWhileWaiting(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, func(c *Config) { c.HLSIdleTimeout = 50 * time.Millisecond })
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	j, _ := e.srv.hls.get(id)
	j.mu.Lock()
	j.active++ // as if a request were waiting
	j.mu.Unlock()
	time.Sleep(300 * time.Millisecond)
	if _, err := e.srv.hls.get(id); err != nil {
		t.Fatal("job removed while a request was active")
	}
	j.mu.Lock()
	j.active--
	j.mu.Unlock()
}

// TestHLSLookaheadAndWindow: production stops HLSLookahead segments past
// the last request, and runs restart where they are needed, also across
// the end of a run's window of cut times.
func TestHLSLookaheadAndWindow(t *testing.T) {
	e, fx := newHLSEnv(t, 40, 2000, func(c *Config) { c.HLSLookahead = 3 })
	e.srv.hlsWindow = 5
	if len(fx.starts) < 18 {
		t.Fatalf("plan too short: %v", fx.starts)
	}
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	wantCode(t, "segment 0", e.segment(id, 0), 200, "")
	j, _ := e.srv.hls.get(id)
	eventually(t, 10*time.Second, "the run to stop at the lookahead", func() bool {
		j.mu.Lock()
		defer j.mu.Unlock()
		return j.run != nil && j.run.ended
	})
	j.mu.Lock()
	var have []int
	for i := range j.segs {
		have = append(have, i)
	}
	j.mu.Unlock()
	for _, i := range have {
		if i > 3 {
			t.Errorf("segment %d produced past the lookahead (have %v)", i, have)
		}
	}
	// Walk the whole plan: each request is served, whatever run has to
	// produce it.
	ir := e.initSeg(id)
	for n := range fx.starts {
		r := e.segment(id, n)
		if r.Code != 200 {
			t.Fatalf("segment %d: %d %s", n, r.Code, r.Body)
		}
		if n > 0 {
			got, _ := firstSampleMS(t, ir.Body, r.Body)
			if d := got - float64(fx.starts[n]); d < -1 || d > 1000.0/24 {
				t.Errorf("segment %d starts at %.3f, planned %d", n, got, fx.starts[n])
			}
		}
	}
	// Old segments are dropped as the player moves on.
	j.mu.Lock()
	for i := range j.segs {
		if i < len(fx.starts)-1-hlsKeepBehind {
			t.Errorf("segment %d kept far behind the last request", i)
		}
	}
	j.mu.Unlock()
}

// TestHLSSeekRestart: a far request restarts the run at that segment; a
// near one waits for the running one.
func TestHLSSeekRestart(t *testing.T) {
	e, fx := newHLSEnv(t, 40, 2000, nil)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.audio(worker.HLSAudioAAC)), 200, "")
	wantCode(t, "segment 0", e.segment(id, 0), 200, "")
	j, _ := e.srv.hls.get(id)
	far := len(fx.starts) - 3
	j.mu.Lock()
	covered := j.coversLocked(far)
	j.mu.Unlock()
	if covered {
		t.Fatalf("segment %d counted as near segment 0", far)
	}
	wantCode(t, "far segment", e.segment(id, far), 200, "")
	j.mu.Lock()
	start := j.run.start
	j.mu.Unlock()
	if start != far {
		t.Errorf("run restarted at %d, want %d", start, far)
	}
	// Back to the start: segment 1 was produced before the seek but is
	// now far behind the last request and dropped, so this restarts too.
	wantCode(t, "back", e.segment(id, 1), 200, "")
	j.mu.Lock()
	start = j.run.start
	j.mu.Unlock()
	if start != 1 {
		t.Errorf("run restarted at %d, want 1", start)
	}
}

// TestHLSNotAKeyframe: a video plan whose start is not a keyframe is a
// cuemarkd bug; the worker says so instead of serving misaligned segments.
func TestHLSNotAKeyframe(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, nil)
	req := fx.video()
	req.SegmentStartsMS = []int64{0, 1000, 6000}
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, req), 200, "")
	wantCode(t, "segment 1", e.segment(id, 1), 422, worker.CodeFailed)
	// A failed job is removed (see worker.CodeJobNotFound); a re-create
	// fails the same way.
	wantCode(t, "segment 2", e.segment(id, 2), 404, worker.CodeJobNotFound)
	wantCode(t, "re-create", e.createJob(id, req), 200, "")
	wantCode(t, "segment 1 again", e.segment(id, 1), 422, worker.CodeFailed)
	e.do("DELETE", jobPath(id), "", nil)
	eventually(t, 5*time.Second, "failed jobs' scratch removed", func() bool {
		ents, _ := os.ReadDir(e.scratch)
		return len(ents) == 0
	})
}

// TestHLSConcurrentRequests drives one job from several goroutines, the
// way a player fetches ahead, under the race detector.
func TestHLSConcurrentRequests(t *testing.T) {
	e, fx := newHLSEnv(t, 30, 2000, nil)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	var wg sync.WaitGroup
	errs := make(chan string, len(fx.starts))
	for n := 0; n < 6; n++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if r := e.segment(id, n); r.Code != 200 {
				errs <- strconv.Itoa(n) + ": " + string(r.Body)
			}
		}(n)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
}

// TestHLSCancelledRequest: a request that gives up while waiting gets no
// answer and leaves the job usable.
func TestHLSCancelledRequest(t *testing.T) {
	e, fx := newHLSEnv(t, 8, 6000, nil)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequest("GET", jobPath(id)+"/segments/0", nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	if rec.Body.Len() != 0 {
		t.Errorf("cancelled request got a body: %s", rec.Body)
	}
	wantCode(t, "segment after cancel", e.segment(id, 0), 200, "")
}

// TestHLSCloseStopsJobs: closing the server stops every job's ffmpeg and
// removes its files.
func TestHLSCloseStopsJobs(t *testing.T) {
	e, fx := newHLSEnv(t, 20, 2000, nil)
	for i := 1; i <= 3; i++ {
		id := testJobID(i)
		wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
		wantCode(t, "segment", e.segment(id, 0), 200, "")
	}
	e.srv.Close()
	e.assertScratchEmpty()
	wantCode(t, "after close", e.segment(testJobID(1), 0), 404, worker.CodeJobNotFound)
}
