package mediaworker

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// Phase 4 fix round: the re-check gaps, the backoff on a host whose check
// never passed, the pool size in health, the thread caps and the memory of
// NVDEC refusals.

// recordHandler keeps every log record at or above its level.
type recordHandler struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.recs = append(h.recs, r)
	return nil
}

func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

// count is the number of records at level with msg containing sub.
func (h *recordHandler) count(level slog.Level, sub string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	n := 0
	for _, r := range h.recs {
		if r.Level == level && strings.Contains(r.Message, sub) {
			n++
		}
	}
	return n
}

// TestX4RecheckGapsSeparate: a check triggered by a failed run does not
// postpone the health-triggered one (each keeps its own gap), and there
// are still never two at once.
func TestX4RecheckGapsSeparate(t *testing.T) {
	f := newFakeGPU(t)
	e := newEnv(t, f.config(HWAccelAuto))
	g := e.srv.gpu
	g.mu.Lock()
	g.recheckAfterFailure, g.recheckOnHealth = 0, 400*time.Millisecond
	g.mu.Unlock()
	time.Sleep(500 * time.Millisecond) // both gaps of the start-up check are over
	f.set("gpu-off", true)
	g.runFailed()
	eventually(t, 5*time.Second, "the failure's check to turn the GPU off", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return !g.usable() && !g.checking
	})
	if n := f.count("check"); n != 2 {
		t.Fatalf("%d checks, want 2", n)
	}
	// The failure's check started just now; the health trigger's last
	// check is the start-up one, more than its gap ago.
	g.healthRequested()
	eventually(t, 5*time.Second, "the health-triggered check", func() bool { return f.count("check") == 3 })
	// Within the health gap now, though the failure gap (0) is over.
	eventually(t, 5*time.Second, "the check to end", func() bool {
		g.mu.Lock()
		defer g.mu.Unlock()
		return !g.checking
	})
	g.healthRequested()
	time.Sleep(150 * time.Millisecond)
	if n := f.count("check"); n != 3 {
		t.Errorf("%d checks: a health request within its own gap ran one", n)
	}
	g.runFailed()
	eventually(t, 5*time.Second, "a failure's check right after a health check", func() bool { return f.count("check") == 4 })
}

// TestX4HealthBackoffNeverPassed: on a host where the encode check has
// never passed, health requests re-run it at gaps that double up to the
// cap, and its failures log at debug only; where it has passed before,
// the gap stays fixed.
func TestX4HealthBackoffNeverPassed(t *testing.T) {
	const base, ceiling = 100 * time.Millisecond, 400 * time.Millisecond
	hammer := func(e *env, d time.Duration) {
		end := time.Now().Add(d)
		for time.Now().Before(end) {
			e.health()
			time.Sleep(10 * time.Millisecond)
		}
	}
	t.Run("never passed", func(t *testing.T) {
		f := newFakeGPU(t)
		f.set("gpu-off", true)
		rec := &recordHandler{}
		e := newEnv(t, func(c *Config) {
			f.config(HWAccelAuto)(c)
			c.Logger = slog.New(rec)
		})
		g := e.srv.gpu
		if g.usable() || f.count("check") != 1 {
			t.Fatalf("start-up: usable %v, log %v", g.usable(), f.log())
		}
		g.mu.Lock()
		g.recheckOnHealth, g.recheckOnHealthMax = base, ceiling
		g.mu.Unlock()
		// Checks at about 0.1, 0.3, 0.7, 1.1, 1.5 s: 5 in 1.7 s, where a
		// fixed 100 ms gap gives about 15.
		hammer(e, 1700*time.Millisecond)
		n := f.count("check") - 1
		if n < 3 || n > 7 {
			t.Errorf("%d health-triggered checks in 1.7 s, want about 5", n)
		}
		g.mu.Lock()
		gap := g.healthGapLocked()
		g.mu.Unlock()
		if gap != ceiling {
			t.Errorf("gap %v after %d failures, want the cap %v", gap, n, ceiling)
		}
		if c := rec.count(slog.LevelInfo, "still failing") + rec.count(slog.LevelWarn, "still failing"); c != 0 {
			t.Errorf("%d info or warn lines for a check that never passed", c)
		}
		if c := rec.count(slog.LevelDebug, "still failing"); c != n {
			t.Errorf("%d debug lines for %d failed checks", c, n)
		}
		// A pass ends the backoff.
		f.set("gpu-off", false)
		hammer(e, 600*time.Millisecond)
		eventually(t, 5*time.Second, "the GPU on", g.usable)
		g.mu.Lock()
		gap = g.healthGapLocked()
		g.mu.Unlock()
		if gap != base {
			t.Errorf("gap %v after a pass, want %v", gap, base)
		}
	})
	t.Run("passed before", func(t *testing.T) {
		f := newFakeGPU(t)
		e := newEnv(t, f.config(HWAccelAuto))
		g := e.srv.gpu
		g.mu.Lock()
		g.recheckAfterFailure, g.recheckOnHealth, g.recheckOnHealthMax = 0, base, ceiling
		g.mu.Unlock()
		f.set("gpu-off", true)
		g.runFailed()
		eventually(t, 5*time.Second, "off", func() bool { return !g.usable() })
		before := f.count("check")
		hammer(e, 1700*time.Millisecond)
		if n := f.count("check") - before; n < 10 {
			t.Errorf("%d health-triggered checks in 1.7 s with a fixed 100 ms gap", n)
		}
	})
}

// TestX4HealthPoolSize: health names the GPU pool's size while NVENC is
// on, and 0 while it is off.
func TestX4HealthPoolSize(t *testing.T) {
	f := newFakeGPU(t)
	e := newEnv(t, func(c *Config) {
		f.config(HWAccelAuto)(c)
		c.MaxGPUTranscodes = 2
	})
	if h := e.health().Video; !h.NVENC || h.NVENCSlots != 2 || h.NVENCFreeSlots != 2 {
		t.Errorf("on: %+v", h)
	}
	g := e.srv.gpu
	g.mu.Lock()
	g.recheckAfterFailure = 0
	g.mu.Unlock()
	f.set("gpu-off", true)
	g.runFailed()
	eventually(t, 5*time.Second, "off", func() bool { return !g.usable() })
	if h := e.health().Video; h.NVENC || h.NVENCSlots != 0 || h.NVENCFreeSlots != 0 {
		t.Errorf("off: %+v", h)
	}
}

// TestX4TranscodeThreads: a software-only worker divides the CPUs by its
// software pool, as before NVENC; with NVENC on, by both pools.
func TestX4TranscodeThreads(t *testing.T) {
	for _, c := range []struct {
		cpus, sw, gpu int
		nvenc         bool
		want          int
	}{
		{16, 2, 3, false, 4}, {16, 2, 3, true, 3}, {8, 2, 3, false, 4}, {8, 2, 3, true, 1},
		{4, 2, 3, true, 1}, {1, 1, 1, true, 1}, {64, 4, 16, true, 3}, {64, 4, 16, false, 4},
	} {
		if got := transcodeThreadCap(c.cpus, c.sw, c.gpu, c.nvenc); got != c.want {
			t.Errorf("%d CPUs, pools %d+%d, nvenc %v: %d threads, want %d", c.cpus, c.sw, c.gpu, c.nvenc, got, c.want)
		}
	}
	f := newFakeGPU(t)
	on := newEnv(t, f.config(HWAccelAuto))
	off := newEnv(t, nil)
	if on.srv.runThreads() != on.srv.nvencThreads || off.srv.runThreads() != off.srv.transcodeThreads {
		t.Errorf("runThreads %d (nvenc %d), software-only %d (%d)", on.srv.runThreads(), on.srv.nvencThreads, off.srv.runThreads(), off.srv.transcodeThreads)
	}
}

// TestX4NVDECRefusalsBounded: the memory of NVDEC refusals holds at most
// nvdecRefusedMax sources and keeps the newest.
func TestX4NVDECRefusalsBounded(t *testing.T) {
	m := &hlsManager{}
	for i := range nvdecRefusedMax + 50 {
		k := nvdecKey{codec: "hevc", pixFmt: "yuv420p10le", width: 2 * (i + 1), height: 2}
		m.rememberNVDECRefusal(k)
		if !m.refusedByNVDEC(k) {
			t.Fatalf("entry %d not remembered", i)
		}
		if len(m.nvdecRefused) > nvdecRefusedMax {
			t.Fatalf("%d entries", len(m.nvdecRefused))
		}
	}
	if m.refusedByNVDEC(nvdecKey{codec: "h264", pixFmt: "yuv420p10le", width: 2, height: 2}) {
		t.Error("a source never refused reads as refused")
	}
}

// TestX4EmptyGPUEnvReachesChildren: an operator's empty
// CUDA_VISIBLE_DEVICES ("hide every GPU") is passed to GPU children as
// set and empty.
func TestX4EmptyGPUEnvReachesChildren(t *testing.T) {
	f := newFakeGPU(t)
	newEnv(t, func(c *Config) {
		f.config(HWAccelAuto)(c)
		c.GPUEnv = []string{"CUDA_VISIBLE_DEVICES="}
	})
	if l := f.log(); len(l) != 1 || l[0] != "check/env=" {
		t.Errorf("log %v, want the check with an empty CUDA_VISIBLE_DEVICES", l)
	}
}

// TestX4StderrDropsAddresses: logged child stderr keeps ffmpeg's context
// names but not its heap addresses (a worker without a GPU logs one such
// line at start-up).
func TestX4StderrDropsAddresses(t *testing.T) {
	got := sanitizeStderr("[h264_nvenc @ 0xb3d7f0f8a730] Cannot load libcuda.so.1\n[out#0/null @ 0xB3D7F0F89850] Nothing was written")
	want := "[h264_nvenc] Cannot load libcuda.so.1 [out#0/null] Nothing was written"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
