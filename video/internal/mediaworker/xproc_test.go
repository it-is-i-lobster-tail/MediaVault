package mediaworker

import (
	"context"
	"net/http/httptest"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// xChildren lists the live (non-zombie) children of the test process, as
// "pid command". Every ffmpeg/ffprobe the worker starts is a direct child,
// so a child that survives a job is a leak.
func xChildren(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("/bin/ps", "-A", "-o", "pid=,ppid=,stat=,command=").Output()
	if err != nil {
		t.Skipf("ps: %v", err)
	}
	me := strconv.Itoa(os.Getpid())
	var res []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != me || strings.HasPrefix(f[2], "Z") {
			continue
		}
		// The whole command line: a test's fake ffmpeg is a shell script,
		// whose first word is the shell.
		if cmd := strings.Join(f[3:], " "); !strings.Contains(cmd, "ffmpeg") && !strings.Contains(cmd, "ffprobe") {
			continue
		}
		res = append(res, f[0]+" "+strings.Join(f[3:], " "))
	}
	return res
}

func xNoChildren(t *testing.T, what string) {
	t.Helper()
	var left []string
	eventually(t, 5*time.Second, what+": no ffmpeg/ffprobe child left", func() bool {
		left = xChildren(t)
		return len(left) == 0
	})
	if len(left) > 0 {
		t.Errorf("%s: surviving children: %.400v", what, left)
	}
}

// xBusyRun makes the job's ffmpeg run for a while: a long clip, a request
// that has the run started, then the test drops the job.
func xStartedJob(t *testing.T, mod func(*Config)) (*env, hlsFixture, string) {
	t.Helper()
	e, fx := newHLSEnv(t, 60, 2000, mod)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	wantCode(t, "segment 0", e.segment(id, 0), 200, "")
	return e, fx, id
}

// TestXNoChildAfterDelete: after DELETE no ffmpeg of the job is left, also
// when the run was in the middle of producing ahead.
func TestXNoChildAfterDelete(t *testing.T) {
	e, _, id := xStartedJob(t, nil)
	if len(xChildren(t)) == 0 {
		t.Log("run already finished before delete; nothing to kill")
	}
	wantCode(t, "delete", e.do("DELETE", jobPath(id), "", nil), 204, "")
	xNoChildren(t, "after delete")
	e.assertScratchEmpty()
}

func TestXNoChildAfterIdleExpiry(t *testing.T) {
	e, _, id := xStartedJob(t, func(c *Config) { c.HLSIdleTimeout = 400 * time.Millisecond })
	eventually(t, 10*time.Second, "idle removal", func() bool { _, err := e.srv.hls.get(id); return err != nil })
	xNoChildren(t, "after idle expiry")
	eventually(t, 5*time.Second, "scratch empty", func() bool {
		ents, _ := os.ReadDir(e.scratch)
		return len(ents) == 0
	})
	e.assertScratchEmpty()
}

func TestXNoChildAfterServerClose(t *testing.T) {
	e, _, _ := xStartedJob(t, nil)
	e.srv.Close()
	xNoChildren(t, "after Server.Close")
	e.assertScratchEmpty()
	e.srv.Close() // twice must not panic or hang
}

// TestXNoChildAfterCancelledRequests: requests cancelled while ffmpeg is
// producing (never started waiting, or waiting on a far segment) leave the
// job's own ffmpeg only; once the job is deleted nothing is left, and a
// cancelled create (its probe is an ffprobe) leaves nothing at once.
func TestXNoChildAfterCancelledRequests(t *testing.T) {
	e, fx := newHLSEnv(t, 60, 2000, nil)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.audio(worker.HLSAudioAAC)), 200, "")
	far := len(fx.starts) - 2
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(5+i*15)*time.Millisecond)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer cancel()
			req := httptest.NewRequest("GET", jobPath(id)+"/segments/"+strconv.Itoa(far), nil).WithContext(ctx)
			e.srv.ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	wg.Wait()
	// Cancelled creates at several points of their life.
	for i := 0; i < 8; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), time.Duration(i*10)*time.Millisecond)
		r := e.doCtx(ctx, "PUT", jobPath(testJobID(10+i)), "application/json", mustJSON(fx.video()))
		cancel()
		_ = r
	}
	e.srv.hls.mu.Lock()
	n := len(e.srv.hls.jobs)
	e.srv.hls.mu.Unlock()
	t.Logf("jobs after cancelled creates: %d", n)
	for i := 0; i < 8; i++ {
		e.do("DELETE", jobPath(testJobID(10+i)), "", nil)
	}
	e.do("DELETE", jobPath(id), "", nil)
	xNoChildren(t, "after cancelled requests and deletes")
	e.assertScratchEmpty()
}

// TestXCreateRacesClose: a create whose probe is still running when the
// server closes must not leave a job (scratch dir, open file, an ffmpeg
// started later) behind in a manager that has stopped.
func TestXCreateRacesClose(t *testing.T) {
	needTools(t)
	needEncoders(t, "libx264", "aac", "ac3")
	slow := t.TempDir()
	real, _ := exec.LookPath("ffprobe")
	probe := fakeBin(t, slow, "ffprobe-slow", `
case "$*" in
  *-version*) exec `+real+` "$@";;
esac
sleep 1
exec `+real+` "$@"
`)
	e := newEnv(t, func(c *Config) { c.FFprobePath = probe })
	e.genAV("clip.mkv", 8)
	kf := e.keyframes("clip.mkv", 0)
	fx := hlsFixture{rel: "clip.mkv", starts: planSegments(kf.TimesMS, 2000)}
	done := make(chan resp, 1)
	go func() { done <- e.createJob(testJobID(1), fx.video()) }()
	time.Sleep(300 * time.Millisecond)
	e.srv.Close()
	r := <-done
	t.Logf("create across Close: %d %.100s", r.Code, r.Body)
	e.srv.hls.mu.Lock()
	n := len(e.srv.hls.jobs)
	e.srv.hls.mu.Unlock()
	if n != 0 {
		t.Errorf("%d job(s) registered after Close finished", n)
	}
	e.assertScratchEmpty()
}

// TestXConcurrentFarSeeks: players fetch the start and the end of a
// stream at once, repeatedly. Every request must be served within a bound,
// not starve because the other end keeps restarting the run.
func TestXConcurrentFarSeeks(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	e, fx := newHLSEnv(t, 60, 2000, func(c *Config) { c.HLSSegmentWait = 20 * time.Second })
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	last := len(fx.starts) - 1
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad []string
	start := time.Now()
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 6; i++ {
				n := []int{0, last, last / 2, 1, last - 1, 2}[(g+i)%6]
				t0 := time.Now()
				r := e.segment(id, n)
				if r.Code != 200 || len(r.Body) == 0 {
					mu.Lock()
					bad = append(bad, "seg "+strconv.Itoa(n)+": "+strconv.Itoa(r.Code)+" "+string(r.Body[:min(len(r.Body), 80)]))
					mu.Unlock()
				}
				if d := time.Since(t0); d > 15*time.Second {
					mu.Lock()
					bad = append(bad, "seg "+strconv.Itoa(n)+" took "+d.String())
					mu.Unlock()
				}
			}
		}(g)
	}
	wg.Wait()
	t.Logf("36 mixed far requests took %v", time.Since(start))
	for _, b := range bad {
		t.Error(b)
	}
	e.do("DELETE", jobPath(id), "", nil)
	xNoChildren(t, "after far seeks")
	e.assertScratchEmpty()
}

// TestXScratchBounded: a job that is requested sequentially never keeps
// more than lookahead+keepBehind segment files, and a seek-heavy session
// does not grow the scratch dir without bound.
func TestXScratchBounded(t *testing.T) {
	e, fx := newHLSEnv(t, 60, 2000, func(c *Config) { c.HLSLookahead = 4 })
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
	j, _ := e.srv.hls.get(id)
	maxFiles := 0
	for round := 0; round < 3; round++ {
		for n := 0; n < len(fx.starts); n += 3 {
			wantCode(t, "segment", e.segment(id, n), 200, "")
			time.Sleep(30 * time.Millisecond)
			j.mu.Lock()
			maxFiles = max(maxFiles, len(j.segs))
			j.mu.Unlock()
		}
	}
	// Disk is what counts: files in the job dir, including the run dir.
	var files int
	var walk func(d string)
	walk = func(d string) {
		ents, _ := os.ReadDir(d)
		for _, en := range ents {
			if en.IsDir() {
				walk(d + "/" + en.Name())
			} else {
				files++
			}
		}
	}
	walk(j.dir)
	bound := hlsKeepBehind + 4 + hlsAhead + 1 + 8
	t.Logf("max stored %d, files on disk now %d, bound %d", maxFiles, files, bound)
	if maxFiles > bound || files > bound+4 {
		t.Errorf("job keeps %d segments (%d files) with lookahead 4; bound %d", maxFiles, files, bound)
	}
}

func mustJSON(v any) []byte {
	b, err := jsonMarshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// xHangingRun is an ffmpeg whose HLS runs (and only those) sleep for a
// minute without producing a file, so a live child exists to be killed.
func xHangingRun(t *testing.T) func(*Config) {
	t.Helper()
	real, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("no ffmpeg")
	}
	p := fakeFFmpeg(t, t.TempDir(), `
case "$*" in *-segment_format*) sleep 60; exit 0;; esac
exec `+real+` "$@"
`)
	return func(c *Config) { c.FFmpegPath = p }
}

// TestXLiveChildKilled shows xChildren is not vacuous and that a run that
// is alive and silent is killed by delete, idle expiry, close, and by the
// job's own no-progress timeout, with no scratch left.
func TestXLiveChildKilled(t *testing.T) {
	needTools(t)
	needEncoders(t, "libx264", "aac", "ac3")
	for _, how := range []string{"delete", "idle", "close", "cancelled waiter", "no progress"} {
		t.Run(how, func(t *testing.T) {
			mod := xHangingRun(t)
			e := newEnv(t, func(c *Config) {
				mod(c)
				c.HLSSegmentWait = 30 * time.Second
				switch how {
				case "idle":
					c.HLSIdleTimeout = 600 * time.Millisecond
				case "no progress":
					c.HLSSegmentWait = 700 * time.Millisecond
				}
			})
			e.genAV("clip.mkv", 8)
			kf := e.keyframes("clip.mkv", 0)
			fx := hlsFixture{rel: "clip.mkv", starts: planSegments(kf.TimesMS, 2000)}
			// The create probe's ffmpeg (not a segment run) is the real one.
			id := testJobID(1)
			wantCode(t, "create", e.createJob(id, fx.video()), 200, "")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			waiter := make(chan resp, 1)
			go func() { waiter <- e.doCtx(ctx, "GET", jobPath(id)+"/segments/1", "", nil) }()
			eventually(t, 10*time.Second, "the hanging run to be live", func() bool { return len(xChildren(t)) > 0 })
			if len(xChildren(t)) == 0 {
				return
			}
			switch how {
			case "delete":
				e.do("DELETE", jobPath(id), "", nil)
			case "close":
				e.srv.Close()
			case "cancelled waiter":
				cancel()
				<-waiter
				// The job (and its run) outlive the request until deleted.
				e.do("DELETE", jobPath(id), "", nil)
			case "idle":
				// the waiter keeps the job active; cancel it so idle can apply
				cancel()
				<-waiter
			case "no progress":
				r := <-waiter
				if r.Code != 504 && r.Code != 422 {
					t.Errorf("no-progress waiter: %d %.100s", r.Code, r.Body)
				}
				e.do("DELETE", jobPath(id), "", nil)
			}
			xNoChildren(t, how)
			eventually(t, 5*time.Second, "scratch empty", func() bool {
				ents, _ := os.ReadDir(e.scratch)
				return len(ents) == 0
			})
			e.assertScratchEmpty()
		})
	}
}
