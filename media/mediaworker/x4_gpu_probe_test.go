package mediaworker

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// Phase 4 tests that try to break the start-up probe and the re-check
// rules, with wrappers around the fake GPU ffmpeg of nvenc_jobs_test.go.

// x4Wrap writes an ffmpeg that runs pre (a shell case body over "$*", with
// $state set) and otherwise delegates to f's fake.
func x4Wrap(t *testing.T, f *fakeGPU, pre string) string {
	t.Helper()
	return fakeBin(t, t.TempDir(), "ffmpeg-x4", "state="+f.state+"\ncase \"$*\" in\n"+pre+"\nesac\nexec "+f.bin+" \"$@\"\n")
}

// x4New starts a worker over the wrapper without failing the test on a
// start-up error.
func x4New(t *testing.T, bin, mode string, mod func(*Config)) (*Server, string, error) {
	t.Helper()
	needTools(t)
	root := t.TempDir()
	cfg := Config{Roots: map[string]string{"films": root}, ScratchDir: t.TempDir(), ScratchOnDisk: true, FFmpegPath: bin, HWAccel: mode,
		DRIDir: t.TempDir(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	if mod != nil {
		mod(&cfg)
	}
	// A fake ffmpeg stands in for a Linux one, whatever runs the tests.
	if cfg.FFmpegPath != "" && cfg.goos == "" {
		cfg.goos = "linux"
	}
	srv, err := New(context.Background(), cfg)
	if err == nil {
		t.Cleanup(func() { srv.Close() })
	}
	return srv, root, err
}

func TestX4ProbeVariants(t *testing.T) {
	needTools(t)
	type variant struct {
		name  string
		pre   string
		off   bool // a gpu-off state file
		nvenc bool // offered in auto mode
		nvdec bool
		check int // functional checks run at start-up
	}
	hw := func(body string) string {
		return `"-hide_banner -hwaccels") ` + body + `; exit 0;;`
	}
	variants := []variant{
		{name: "everything", nvenc: true, nvdec: true, check: 1},
		{name: "h264_nvenc not listed", pre: `"-hide_banner -encoders") ` + "FAKE" + ` "$@" | grep -v h264_nvenc; exit 0;;`},
		{name: "h264_nvenc only in a description", pre: `"-hide_banner -encoders") ` + "FAKE" + ` "$@" | grep -v h264_nvenc; echo " V..... h264_wrap  runs h264_nvenc inside"; exit 0;;`},
		{name: "listed but the encode fails", off: true, check: 1},
		{name: "color filter missing", pre: `"-hide_banner -filters") ` + "FAKE" + ` "$@" | awk '$2 != "color"'; exit 0;;`},
		{name: "hwaccels fails", pre: hw(`echo boom >&2; exit 1`), nvenc: true, check: 1},
		{name: "hwaccels garbage", pre: hw(`printf '\001\002 \000 junk\n   \n\n\377\376 x y z\n'`), nvenc: true, check: 1},
		{name: "hwaccels lists no cuda", pre: hw(`printf 'Hardware acceleration methods:\nvdpau\nvaapi\n'`), nvenc: true, check: 1},
		{name: "cuda only mentioned", pre: hw(`printf 'Hardware acceleration methods:\nvdpau uses cuda\n'`), nvenc: true, check: 1},
		{name: "scale_cuda missing", pre: `"-hide_banner -filters") ` + "FAKE" + ` "$@" | grep -v scale_cuda; exit 0;;`, nvenc: true, check: 1},
	}
	for _, v := range variants {
		for _, mode := range []string{HWAccelAuto, HWAccelNVIDIA, HWAccelNone} {
			t.Run(v.name+"/"+mode, func(t *testing.T) {
				f := newFakeGPU(t)
				f.set("gpu-off", v.off)
				bin := x4Wrap(t, f, strings.ReplaceAll(v.pre, "FAKE", f.bin)+"\n"+`"-hide_banner -hwaccels") echo hwaccels >> $state/log;;`)
				srv, root, err := x4New(t, bin, mode, nil)
				switch {
				case mode == HWAccelNone:
					if err != nil {
						t.Fatal(err)
					}
					if srv.NVENC() || f.count("check") != 0 || f.count("hwaccels") != 0 {
						t.Errorf("mode none looked: nvenc %v, log %v", srv.NVENC(), f.log())
					}
					return
				case mode == HWAccelNVIDIA && !v.nvenc:
					var ge *GPUError
					if !errors.As(err, &ge) {
						t.Fatalf("err %v, want a GPUError", err)
					}
					return
				}
				if err != nil {
					t.Fatalf("start-up: %v", err)
				}
				if srv.NVENC() != v.nvenc {
					t.Errorf("NVENC %v, want %v", srv.NVENC(), v.nvenc)
				}
				if got := srv.gpu.decodes(worker.HLSEncoderNVENC) && v.nvenc; got != v.nvdec {
					t.Errorf("nvdec %v, want %v", srv.gpu.decodes(worker.HLSEncoderNVENC), v.nvdec)
				}
				if n := f.count("check"); n != v.check {
					t.Errorf("%d checks at start-up, want %d", n, v.check)
				}
				if h := srv.gpu.freeSlots(); (h > 0) != v.nvenc {
					t.Errorf("free slots %d with NVENC %v", h, v.nvenc)
				}
				if !v.nvenc {
					return
				}
				// An NVENC job runs, on the path the listings allow.
				e := &env{t: t, srv: srv, root: root}
				starts := e.tcClip("c.mkv", 12, "160x90", 2000)
				wantCode(t, "create", e.createJob(testJobID(1), nvencRequest("c.mkv", starts, 160, 90, 200_000)), 200, "")
				wantCode(t, "segment", e.segment(testJobID(1), 0), 200, "")
				switch {
				case v.nvdec && (f.count("cuda") != 1 || f.count("hybrid") != 0):
					t.Errorf("log %v, want the GPU path", f.log())
				case !v.nvdec && (f.count("cuda") != 0 || f.count("hybrid") != 1):
					t.Errorf("log %v, want the hybrid path", f.log())
				}
			})
		}
	}
}

// TestX4ProbeHugeListing: a listing that overflows the output cap must not
// stop an auto worker from starting.
func TestX4ProbeHugeListing(t *testing.T) {
	f := newFakeGPU(t)
	bin := x4Wrap(t, f, `"-hide_banner -hwaccels") yes cuda | head -c 9000000; exit 0;;`)
	srv, _, err := x4New(t, bin, HWAccelAuto, nil)
	if err != nil {
		t.Fatalf("auto start-up: %v", err)
	}
	if srv.NVENC() != (srv.gpu.freeSlots() > 0) {
		t.Errorf("NVENC %v with %d free slots", srv.NVENC(), srv.gpu.freeSlots())
	}
}

// TestX4CheckHangsAtStartup: a check that outlives its limit is killed, the
// worker goes on without a GPU (auto) or fails to start (nvidia), and no
// child is left.
func TestX4CheckHangsAtStartup(t *testing.T) {
	needTools(t)
	f := newFakeGPU(t)
	bin := x4Wrap(t, f, `*h264_nvenc*"-f null -") echo check >> $state/log; trap '' TERM; sleep 60;;`)
	t.Run("modes", func(t *testing.T) {
		t.Run("auto", func(t *testing.T) {
			t.Parallel()
			start := time.Now()
			srv, _, err := x4New(t, bin, HWAccelAuto, nil)
			d := time.Since(start)
			if err != nil || srv.NVENC() {
				t.Fatalf("err %v, NVENC %v", err, srv != nil && srv.NVENC())
			}
			if d < gpuCheckTimeout-time.Second || d > gpuCheckTimeout+8*time.Second {
				t.Errorf("start-up took %v with a %v limit", d, gpuCheckTimeout)
			}
		})
		t.Run("nvidia", func(t *testing.T) {
			t.Parallel()
			_, _, err := x4New(t, bin, HWAccelNVIDIA, nil)
			var ge *GPUError
			if !errors.As(err, &ge) {
				t.Fatalf("err %v, want a GPUError", err)
			}
		})
	})
	xNoChildren(t, "after hanging start-up checks")
}

// TestX4CheckHangsLater: a re-check that hangs holds one GPU slot, never a
// second check, does not block health, and Close cancels it promptly and
// returns the slot.
func TestX4CheckHangsLater(t *testing.T) {
	needTools(t)
	f := newFakeGPU(t)
	bin := x4Wrap(t, f, `*h264_nvenc*"-f null -") [ -e $state/check-hang ] && { echo hang >> $state/log; sleep 60; exit 1; };;`)
	srv, _, err := x4New(t, bin, HWAccelAuto, func(c *Config) { c.MaxGPUTranscodes = 2 })
	if err != nil || !srv.NVENC() {
		t.Fatalf("err %v", err)
	}
	g := srv.gpu
	g.mu.Lock()
	g.recheckAfterFailure, g.recheckOnHealth = 0, 0
	g.mu.Unlock()
	f.set("check-hang", true)
	g.runFailed()
	eventually(t, 5*time.Second, "the hanging check to start", func() bool { return f.count("hang") == 1 })
	for range 20 {
		g.runFailed()
		g.healthRequested()
	}
	start := time.Now()
	if free := g.freeSlots(); free != 1 || !g.usable() {
		t.Errorf("during the check: usable %v, %d free slots (want 1: the check holds one)", g.usable(), free)
	}
	if time.Since(start) > time.Second {
		t.Error("health state blocked behind a hanging check")
	}
	time.Sleep(100 * time.Millisecond)
	if n := f.count("hang"); n != 1 {
		t.Errorf("%d checks started while one hung", n)
	}
	start = time.Now()
	srv.Close()
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("Close took %v", d)
	}
	if n := srv.hls.gpuTranscodes.Load(); n != 0 {
		t.Errorf("%d GPU slots held after Close", n)
	}
	if !srv.gpu.ok.Load() {
		t.Error("a cancelled check turned the GPU off")
	}
	xNoChildren(t, "after Close")
}

// TestX4RecheckConstants: the documented rates.
func TestX4RecheckConstants(t *testing.T) {
	if gpuRecheckAfterFailure != 30*time.Second || gpuRecheckOnHealth != 60*time.Second || gpuCheckTimeout != 10*time.Second {
		t.Errorf("limits %v %v %v", gpuRecheckAfterFailure, gpuRecheckOnHealth, gpuCheckTimeout)
	}
	f := newFakeGPU(t)
	e := newEnv(t, f.config(HWAccelAuto))
	if e.srv.gpu.recheckAfterFailure != 30*time.Second || e.srv.gpu.recheckOnHealth != 60*time.Second {
		t.Errorf("worker uses %v and %v", e.srv.gpu.recheckAfterFailure, e.srv.gpu.recheckOnHealth)
	}
}

// TestX4RecheckTimeline: each trigger keeps to its own gap, the GPU turns
// off and on again.
func TestX4RecheckTimeline(t *testing.T) {
	f := newFakeGPU(t)
	e := newEnv(t, f.config(HWAccelAuto))
	g := e.srv.gpu
	g.mu.Lock()
	g.recheckAfterFailure, g.recheckOnHealth = 300*time.Millisecond, 1500*time.Millisecond
	g.mu.Unlock()
	checks := func(want int, what string) {
		t.Helper()
		time.Sleep(150 * time.Millisecond)
		if n := f.count("check"); n != want {
			t.Fatalf("%s: %d checks, want %d", what, n, want)
		}
	}
	f.set("gpu-off", true)
	g.runFailed() // within the gap of the start-up check
	checks(1, "failure right after start-up")
	time.Sleep(300 * time.Millisecond)
	g.runFailed()
	eventually(t, 5*time.Second, "off", func() bool { return !g.usable() })
	checks(2, "failure after the gap")
	for range 10 {
		g.runFailed()
	}
	checks(2, "failures within the gap")
	f.set("gpu-off", false)
	for range 5 {
		e.health() // too soon for a health-triggered check
	}
	checks(2, "health within its gap of the last check")
	time.Sleep(1500 * time.Millisecond)
	e.health()
	eventually(t, 5*time.Second, "back on", func() bool { return g.usable() })
	checks(3, "health after its gap")
	for range 5 {
		e.health() // on: never a check
	}
	checks(3, "health while on")
	// A failed run while the GPU is fine re-checks (after the gap) and
	// keeps it on.
	time.Sleep(300 * time.Millisecond)
	g.runFailed()
	eventually(t, 5*time.Second, "a fourth check", func() bool { return f.count("check") == 4 })
	time.Sleep(100 * time.Millisecond)
	if !g.usable() {
		t.Error("a passing check turned the GPU off")
	}
}

// TestX4RecheckHammer: many failing runs and health requests at once, with
// a check that takes a while and a GPU that comes and goes: checks never
// overlap, nothing races, slots stay within their caps and are all back at
// the end.
func TestX4RecheckHammer(t *testing.T) {
	f := newFakeGPU(t)
	bin := x4Wrap(t, f, `
*h264_nvenc*"-f null -")
  echo check >> $state/log
  mkdir $state/inflight 2>/dev/null || echo overlap >> $state/log
  sleep 0.15
  rmdir $state/inflight 2>/dev/null
  [ -e $state/gpu-off ] && { echo "no device" >&2; exit 1; }
  exit 0;;
*h264_nvenc*) if [ -e $state/run-fail ]; then echo "run-fail" >> $state/log; echo boom >&2; exit 1; fi;;`)
	const gpuCap, swCap = 3, 2
	e := newEnv(t, func(c *Config) {
		c.FFmpegPath, c.HWAccel = bin, HWAccelAuto
		c.MaxGPUTranscodes, c.MaxTranscodes = gpuCap, swCap
	})
	g := e.srv.gpu
	g.mu.Lock()
	g.recheckAfterFailure, g.recheckOnHealth = 0, 0
	g.mu.Unlock()
	starts := e.tcClip("c.mkv", 12, "160x90", 2000)
	f.set("run-fail", true)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	var bad atomic.Value
	flag := func(s string) { bad.CompareAndSwap(nil, s) }
	sample := func() {
		if h := e.health(); h.Video.NVENCFreeSlots < 0 || h.Video.NVENCFreeSlots > gpuCap || (!h.Video.NVENC && h.Video.NVENCFreeSlots != 0) {
			flag("health " + strings.TrimSpace(string(rune('0'+h.Video.NVENCFreeSlots))))
		}
		if n := e.srv.hls.gpuTranscodes.Load(); n < 0 || n > gpuCap {
			flag("GPU slots out of range")
		}
		if n := e.srv.hls.transcodes.Load(); n < 0 || n > swCap {
			flag("software slots out of range")
		}
	}
	for i := range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				sample()
				g.runFailed()
				_ = i
			}
		}()
	}
	for i := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; ; k++ {
				select {
				case <-stop:
					return
				default:
				}
				id := testJobID(100 + i*1000 + k)
				e.createJob(id, nvencRequest("c.mkv", starts, 160, 90, 200_000))
				e.segment(id, 0)
				e.do("DELETE", jobPath(id), "", nil)
			}
		}()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for k := 0; ; k++ {
			select {
			case <-stop:
				return
			default:
			}
			f.set("gpu-off", k%2 == 0)
			time.Sleep(120 * time.Millisecond)
		}
	}()
	time.Sleep(3 * time.Second)
	close(stop)
	wg.Wait()
	if s, _ := bad.Load().(string); s != "" {
		t.Error(s)
	}
	f.set("gpu-off", false)
	eventually(t, 10*time.Second, "checks to end", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return !g.checking
	})
	eventually(t, 10*time.Second, "every GPU slot back", func() bool { return e.srv.hls.gpuTranscodes.Load() == 0 })
	if n := e.srv.hls.transcodes.Load(); n != 0 {
		t.Errorf("%d software slots held", n)
	}
	if f.count("overlap") != 0 {
		t.Errorf("%d overlapping checks", f.count("overlap"))
	}
	if f.count("check") < 3 || f.count("run-fail") == 0 {
		t.Errorf("the hammer did not hammer: %d checks, %d failed runs", f.count("check"), f.count("run-fail"))
	}
	xNoChildren(t, "after the hammer")
	// A last check settles it.
	g.runFailed()
	eventually(t, 10*time.Second, "NVENC on", func() bool { return e.health().Video.NVENC })
	eventually(t, 10*time.Second, "every GPU slot back", func() bool { return e.srv.hls.gpuTranscodes.Load() == 0 })
	if h := e.health(); h.Video.NVENCFreeSlots != gpuCap {
		t.Errorf("health %+v", h.Video)
	}
}
