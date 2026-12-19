package mediaworker

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// NVENC jobs without a GPU: a fake ffmpeg that lists the NVIDIA pieces,
// answers the functional check as its state directory says, and runs an
// NVENC transcode as the real ffmpeg with libx264 in place of h264_nvenc
// (and the software scaler in place of scale_cuda), so that jobs produce
// real segments. Each NVENC run logs its path ("cuda" or "hybrid") and
// each check logs "check env=<CUDA_VISIBLE_DEVICES>".
//
// State files: gpu-off makes the check fail; nvdec-fail makes every
// -hwaccel cuda run fail before writing anything; hang makes every
// transcoding run (either encoder) sleep, holding its slot.

type fakeGPU struct {
	t     *testing.T
	state string
	bin   string
}

func newFakeGPU(t *testing.T) *fakeGPU {
	t.Helper()
	real := realFFmpeg(t)
	f := &fakeGPU{t: t, state: t.TempDir()}
	f.bin = fakeBin(t, t.TempDir(), "ffmpeg-gpu", `
real=`+real+`
state=`+f.state+`
case "$*" in
  "-hide_banner -encoders") "$real" "$@"; echo " V....D h264_nvenc           NVIDIA NVENC H.264 encoder (codec h264)"; exit 0;;
  "-hide_banner -filters") "$real" "$@"; echo " ... scale_cuda        V->V       GPU accelerated video resizer"; exit 0;;
  "-hide_banner -hwaccels") echo "Hardware acceleration methods:"; echo cuda; exit 0;;
  *-version*|*-decoders*|*-protocols*|*-muxers*|*-demuxers*|*startup-check*) exec "$real" "$@";;
esac
case "$*" in
  *h264_nvenc*"-f null -")
    echo "check env=${CUDA_VISIBLE_DEVICES-unset}" >> "$state/log"
    [ -e "$state/gpu-off" ] && { echo "no CUDA-capable device" >&2; exit 1; }
    exit 0;;
  *h264_nvenc*) ;;
  *libx264*) [ -e "$state/hang" ] && { sleep 60; exit 0; }; exec "$real" "$@";;
  *) exec "$real" "$@";;
esac
case "$*" in
  *"-hwaccel cuda"*)
    echo "cuda env=${CUDA_VISIBLE_DEVICES-unset}" >> "$state/log"
    [ -e "$state/nvdec-fail" ] && { echo "nvdec: no decoder" >&2; exit 1; };;
  *) echo "hybrid env=${CUDA_VISIBLE_DEVICES-unset}" >> "$state/log";;
esac
[ -e "$state/hang" ] && { sleep 60; exit 0; }
skip=0
for a in "$@"; do
  shift
  if [ $skip = 1 ]; then skip=0; continue; fi
  case "$a" in
    -hwaccel|-hwaccel_output_format|-tune|-rc|-g|-bf|-b_ref_mode|-no-scenecut|-rc-lookahead|-aud|-a53cc) skip=1; continue;;
    h264_nvenc) set -- "$@" libx264 -x264-params keyint=infinite:scenecut=0:8x8dct=1; continue;;
    p[1-7]) a=ultrafast;;
    *scale_cuda=*) a=$(printf '%s' "$a" | sed 's/scale_cuda=\([0-9]*\):\([0-9]*\):interp_algo=bicubic:format=nv12:passthrough=0/scale=\1:\2:flags=bicubic:out_range=tv,format=yuv420p/');;
  esac
  set -- "$@" "$a"
done
exec "$real" "$@"
`)
	return f
}

// set creates or removes a state file.
func (f *fakeGPU) set(name string, on bool) {
	f.t.Helper()
	p := filepath.Join(f.state, name)
	if on {
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			f.t.Fatal(err)
		}
		return
	}
	os.Remove(p)
}

// log returns the lines logged so far.
func (f *fakeGPU) log() []string {
	b, _ := os.ReadFile(filepath.Join(f.state, "log"))
	return strings.Fields(strings.ReplaceAll(string(b), " env=", "/env="))
}

// count is how many logged lines start with prefix.
func (f *fakeGPU) count(prefix string) int {
	n := 0
	for _, l := range f.log() {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// config points a worker at the fake in mode.
func (f *fakeGPU) config(mode string) func(*Config) {
	return func(c *Config) { c.FFmpegPath, c.HWAccel = f.bin, mode }
}

// health is the worker's health answer.
func (e *env) health() worker.HealthInfo {
	e.t.Helper()
	r := e.do("GET", worker.PathHealth, "", nil)
	var h worker.HealthInfo
	if r.Code != 200 || json.Unmarshal(r.Body, &h) != nil {
		e.t.Fatalf("health: %d %s", r.Code, r.Body)
	}
	return h
}

// nvencRequest is transcodeRequest with the NVENC encoder.
func nvencRequest(rel string, starts []int64, w, h, rate int) worker.HLSJobRequest {
	req := transcodeRequest(rel, starts, w, h, rate, false)
	req.Video.Encoder = worker.HLSEncoderNVENC
	return req
}

// TestGPUModes: none never looks for a GPU; auto offers one when the
// check passes and goes on without it when it fails; nvidia refuses to
// start without one, naming the cause.
func TestGPUModes(t *testing.T) {
	needTools(t)
	t.Run("none", func(t *testing.T) {
		f := newFakeGPU(t)
		e := newEnv(t, f.config(HWAccelNone))
		if h := e.health(); h.Video.NVENC || h.Video.NVENCFreeSlots != 0 {
			t.Errorf("health %+v", h.Video)
		}
		if n := f.count("check"); n != 0 {
			t.Errorf("%d checks in mode none", n)
		}
	})
	t.Run("default is none", func(t *testing.T) {
		f := newFakeGPU(t)
		e := newEnv(t, f.config(""))
		if h := e.health(); h.Video.NVENC || f.count("check") != 0 {
			t.Errorf("health %+v, log %v", h.Video, f.log())
		}
	})
	t.Run("auto with a GPU", func(t *testing.T) {
		f := newFakeGPU(t)
		e := newEnv(t, func(c *Config) { f.config(HWAccelAuto)(c); c.MaxGPUTranscodes = 5 })
		if h := e.health(); !h.Video.NVENC || h.Video.NVENCFreeSlots != 5 {
			t.Errorf("health %+v", h.Video)
		}
		if !e.srv.NVENC() || !e.srv.gpu.decodes(worker.HLSEncoderNVENC) {
			t.Errorf("NVENC %v, GPU decode %v", e.srv.NVENC(), e.srv.gpu.decodes(worker.HLSEncoderNVENC))
		}
		if n := f.count("check"); n != 1 {
			t.Errorf("%d checks at start-up, want 1", n)
		}
	})
	t.Run("auto without a working GPU", func(t *testing.T) {
		f := newFakeGPU(t)
		f.set("gpu-off", true)
		e := newEnv(t, f.config(HWAccelAuto))
		if h := e.health(); h.Video.NVENC || h.Video.NVENCFreeSlots != 0 {
			t.Errorf("health %+v", h.Video)
		}
		starts := e.tcClip("c.mkv", 12, "160x90", 2000)
		wantCode(t, "nvenc create without a GPU", e.createJob(testJobID(1), nvencRequest("c.mkv", starts, 160, 90, 200_000)), 422, worker.CodeUnsupported)
		wantCode(t, "software create", e.createJob(testJobID(2), transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)), 200, "")
	})
	t.Run("auto with ffmpeg lacking nvenc", func(t *testing.T) {
		// The real ffmpeg, its listing filtered: no check is run at all.
		f := newFakeGPU(t)
		bin := fakeBin(t, t.TempDir(), "ffmpeg-nonvenc", `
case "$*" in
  "-hide_banner -encoders") `+f.bin+` "$@" | grep -v nvenc; exit 0;;
esac
exec `+f.bin+` "$@"
`)
		e := newEnv(t, func(c *Config) { c.FFmpegPath, c.HWAccel = bin, HWAccelAuto })
		if h := e.health(); h.Video.NVENC || f.count("check") != 0 {
			t.Errorf("health %+v, log %v", h.Video, f.log())
		}
	})
	t.Run("nvidia without a working GPU", func(t *testing.T) {
		f := newFakeGPU(t)
		f.set("gpu-off", true)
		_, err := New(context.Background(), Config{Roots: map[string]string{"films": t.TempDir()}, ScratchDir: t.TempDir(), ScratchOnDisk: true,
			FFmpegPath: f.bin, HWAccel: HWAccelNVIDIA, DRIDir: t.TempDir()})
		var ge *GPUError
		if !errors.As(err, &ge) || !strings.Contains(err.Error(), "does not work") {
			t.Errorf("err %v, want a GPUError", err)
		}
	})
	t.Run("nvidia with a GPU", func(t *testing.T) {
		f := newFakeGPU(t)
		e := newEnv(t, f.config(HWAccelNVIDIA))
		if h := e.health(); !h.Video.NVENC || h.Video.NVENCFreeSlots != defaultMaxGPUTranscodes {
			t.Errorf("health %+v", h.Video)
		}
	})
	t.Run("invalid settings", func(t *testing.T) {
		for _, c := range []Config{
			{HWAccel: "cuda"},
			{HWAccel: "intel"},
			{HWAccel: HWAccelVAAPI, VAAPIDevice: "/dev/dri/card0"},
			{HWAccel: HWAccelVAAPI, VAAPIDevice: "/dev/sda"},
			{HWAccel: HWAccelVAAPI, VAAPIDevice: "/dev/dri/renderD128/../../sda"},
			{HWAccel: HWAccelAuto, GPUEnv: []string{"LIBVA_DRIVER_NAME"}},
			{HWAccel: HWAccelAuto, NVENCPreset: "slow"},
			{HWAccel: HWAccelAuto, MaxGPUTranscodes: 17},
			{HWAccel: HWAccelAuto, GPUEnv: []string{"LD_PRELOAD=/x.so"}},
			{HWAccel: HWAccelAuto, GPUEnv: []string{"CUDA_VISIBLE_DEVICES"}},
			{HWAccel: HWAccelAuto, GPUEnv: []string{"CUDA_VISIBLE_DEVICES=0\n1"}},
		} {
			c.Roots, c.ScratchDir, c.ScratchOnDisk = map[string]string{"films": t.TempDir()}, t.TempDir(), true
			if _, err := New(context.Background(), c); err == nil {
				t.Errorf("%+v accepted", c)
			}
		}
	})
}

// TestNVENCJobValidation: the encoder is allowlisted; nvenc is refused as
// unsupported without a GPU; an empty encoder is software spelled out, the
// same job.
func TestNVENCJobValidation(t *testing.T) {
	e := newEnv(t, nil) // HWAccel none
	starts := e.tcClip("c.mkv", 12, "160x90", 2000)
	bad := transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)
	bad.Video.Encoder = "x264"
	wantCode(t, "unknown encoder", e.createJob(testJobID(1), bad), 400, worker.CodeBadRequest)
	bad.Video.Encoder = "NVENC"
	wantCode(t, "encoder spelled otherwise", e.createJob(testJobID(1), bad), 400, worker.CodeBadRequest)
	cp := transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)
	cp.Video = &worker.HLSVideo{Mode: worker.HLSVideoCopy, Encoder: worker.HLSEncoderNVENC}
	wantCode(t, "encoder on a copy job", e.createJob(testJobID(1), cp), 400, worker.CodeBadRequest)
	wantCode(t, "nvenc without a GPU", e.createJob(testJobID(1), nvencRequest("c.mkv", starts, 160, 90, 200_000)), 422, worker.CodeUnsupported)

	sw := transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)
	wantCode(t, "software, encoder empty", e.createJob(testJobID(2), sw), 200, "")
	sw.Video.Encoder = worker.HLSEncoderSoftware
	wantCode(t, "software spelled out: the same job", e.createJob(testJobID(2), sw), 200, "")
	e.do("DELETE", jobPath(testJobID(2)), "", nil)
}

// TestGPUPoolSeparation: NVENC runs take GPU slots only and software runs
// software slots only; each pool full answers busy on its own (naming the
// GPU limit for NVENC), a run is never stopped to give its slot to the
// other pool, even within a group, and health counts the GPU slots.
func TestGPUPoolSeparation(t *testing.T) {
	f := newFakeGPU(t)
	e := newEnv(t, func(c *Config) { f.config(HWAccelAuto)(c); c.MaxTranscodes, c.MaxGPUTranscodes = 1, 1 })
	starts := e.tcClip("c.mkv", 30, "160x90", 6000)
	f.set("hang", true)
	gA, gB := testJobID(901), testJobID(902)
	create := func(id, group string, nvenc bool) {
		t.Helper()
		req := transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)
		if nvenc {
			req = nvencRequest("c.mkv", starts, 160, 90, 200_000)
		}
		req.Group = group
		wantCode(t, "create "+id, e.createJob(id, req), 200, "")
	}
	swA, gpuB, swB, gpuA2, swC := testJobID(1), testJobID(2), testJobID(3), testJobID(4), testJobID(5)
	create(swA, gA, false)
	create(gpuB, gB, true)
	create(swB, gB, false)
	create(gpuA2, gA, true)
	create(swC, testJobID(903), false)

	if h := e.health(); !h.Video.NVENC || h.Video.NVENCFreeSlots != 1 {
		t.Fatalf("health before any run %+v", h.Video)
	}
	e.startAndLeave(swA)
	if sw, g := e.srv.hls.transcodes.Load(), e.srv.hls.gpuTranscodes.Load(); sw != 1 || g != 0 {
		t.Fatalf("after a software run: %d software and %d GPU slots taken", sw, g)
	}
	// The software pool is full; an NVENC run still starts.
	e.startAndLeave(gpuB)
	if sw, g := e.srv.hls.transcodes.Load(), e.srv.hls.gpuTranscodes.Load(); sw != 1 || g != 1 {
		t.Fatalf("after an NVENC run: %d software and %d GPU slots taken", sw, g)
	}
	if h := e.health(); h.Video.NVENCFreeSlots != 0 {
		t.Errorf("health with the GPU pool full %+v", h.Video)
	}
	// Both full. Another group's software job: busy, the software limit.
	r := e.segment(swC, 0)
	wantCode(t, "software at the cap", r, 503, worker.CodeBusy)
	if strings.Contains(string(r.Body), "GPU") {
		t.Errorf("software busy answer names the GPU: %s", r.Body)
	}
	// gB's software job may not take gpuB's GPU slot, though gpuB is idle
	// and of its own group; gA's NVENC job may not take swA's.
	wantCode(t, "software job beside an idle NVENC run of its group", e.segment(swB, 0), 503, worker.CodeBusy)
	r = e.segment(gpuA2, 0)
	wantCode(t, "NVENC job beside an idle software run of its group", r, 503, worker.CodeBusy)
	if !strings.Contains(string(r.Body), "GPU transcode limit") {
		t.Errorf("NVENC busy answer %s", r.Body)
	}
	wantCode(t, "NVENC init at the GPU cap", e.initSeg(gpuA2), 503, worker.CodeBusy)
	for _, id := range []string{swA, gpuB} {
		if _, live := e.runOf(id); !live {
			t.Errorf("%s stopped for the other pool", id)
		}
	}
	for _, id := range []string{swA, gpuB, swB, gpuA2, swC} {
		e.do("DELETE", jobPath(id), "", nil)
	}
	xNoChildren(t, "after delete")
	if sw, g := e.srv.hls.transcodes.Load(), e.srv.hls.gpuTranscodes.Load(); sw != 0 || g != 0 {
		t.Errorf("%d software and %d GPU slots held after every job went", sw, g)
	}
	if h := e.health(); h.Video.NVENCFreeSlots != 1 {
		t.Errorf("health after %+v", h.Video)
	}
	e.assertScratchEmpty()
}

// TestNVENCGroupSwitchWithinGPUPool: inside the GPU pool the phase 3 rule
// holds: a player switching variants takes the GPU slot of its own idle
// earlier variant.
func TestNVENCGroupSwitchWithinGPUPool(t *testing.T) {
	f := newFakeGPU(t)
	e := newEnv(t, func(c *Config) { f.config(HWAccelAuto)(c); c.MaxGPUTranscodes = 1 })
	starts := e.tcClip("c.mkv", 30, "160x90", 6000)
	f.set("hang", true)
	g := testJobID(900)
	hi, lo := testJobID(1), testJobID(2)
	for _, id := range []string{hi, lo} {
		req := nvencRequest("c.mkv", starts, 160, 90, 200_000)
		req.Group = g
		wantCode(t, "create", e.createJob(id, req), 200, "")
	}
	e.startAndLeave(hi)
	hiRun, _ := e.runOf(hi)
	e.startAndLeave(lo)
	select {
	case <-hiRun.done:
	case <-time.After(5 * time.Second):
		t.Error("the idle variant's run was not stopped")
	}
	if n := e.srv.hls.gpuTranscodes.Load(); n != 1 {
		t.Errorf("%d GPU slots taken, want 1", n)
	}
	for _, id := range []string{hi, lo} {
		e.do("DELETE", jobPath(id), "", nil)
	}
	xNoChildren(t, "after delete")
}

// TestNVENCHybridRetryAndRecheck: a GPU-path run that fails before its
// first segment is retried at once on the hybrid path, which the job then
// keeps; the failure re-runs the check, which (the GPU gone) turns NVENC
// off: health says so and new NVENC jobs are unsupported, while software
// jobs go on. A health request re-runs the check while it is off, and once
// it passes NVENC is offered again. The extra environment reaches the GPU
// children, and only them.
func TestNVENCHybridRetryAndRecheck(t *testing.T) {
	f := newFakeGPU(t)
	e := newEnv(t, func(c *Config) {
		f.config(HWAccelAuto)(c)
		c.GPUEnv = []string{"CUDA_VISIBLE_DEVICES=1"}
	})
	e.srv.gpu.mu.Lock()
	e.srv.gpu.recheckAfterFailure, e.srv.gpu.recheckOnHealth = 0, 0
	e.srv.gpu.mu.Unlock()
	starts := e.tcClip("c.mkv", 60, "160x90", 2000)
	id := testJobID(1)
	wantCode(t, "create", e.createJob(id, nvencRequest("c.mkv", starts, 160, 90, 200_000)), 200, "")
	j := e.srv.hls.liveJob(id)
	if !j.spec.transcode.hwDecode {
		t.Fatal("an 8-bit H.264 source does not take the GPU path")
	}

	// The GPU path works: segments come from it.
	wantCode(t, "segment 0 on the GPU path", e.segment(id, 0), 200, "")
	e.waitRunsPaused(id)
	if f.count("cuda") != 1 || f.count("hybrid") != 0 {
		t.Fatalf("log %v, want one GPU-path run", f.log())
	}

	// Now NVDEC fails and the GPU goes away: the run at segment 20 fails
	// on the GPU path, is retried on the hybrid path and serves the
	// segment.
	f.set("nvdec-fail", true)
	f.set("gpu-off", true)
	checks := f.count("check")
	wantCode(t, "segment 20 after a GPU-path failure", e.segment(id, 20), 200, "")
	if f.count("cuda") != 2 || f.count("hybrid") != 1 {
		t.Errorf("log %v, want a failed GPU-path run then a hybrid one", f.log())
	}
	j.mu.Lock()
	noNVDEC := j.noNVDEC
	j.mu.Unlock()
	if !noNVDEC {
		t.Error("the job did not remember the GPU-path failure")
	}
	eventually(t, 10*time.Second, "the failure to re-run the check", func() bool { return f.count("check") > checks })
	eventually(t, 10*time.Second, "NVENC off", func() bool { return !e.srv.NVENC() })
	f.set("nvdec-fail", false)
	e.waitRunsPaused(id)
	// The job's next run takes the hybrid path though NVDEC works again.
	wantCode(t, "segment 0 again", e.segment(id, 0), 200, "")
	if f.count("cuda") != 2 {
		t.Errorf("log %v: a GPU-path run after the job fell back", f.log())
	}
	wantCode(t, "nvenc create while the GPU is off", e.createJob(testJobID(2), nvencRequest("c.mkv", starts, 160, 90, 200_000)), 422, worker.CodeUnsupported)
	wantCode(t, "software create while the GPU is off", e.createJob(testJobID(3), transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)), 200, "")
	wantCode(t, "software segment", e.segment(testJobID(3), 0), 200, "")

	// Health re-runs the check while it is off; once it passes, NVENC is
	// back for new jobs.
	f.set("gpu-off", false)
	eventually(t, 10*time.Second, "NVENC back on", func() bool { return e.health().Video.NVENC })
	wantCode(t, "nvenc create once the GPU is back", e.createJob(testJobID(2), nvencRequest("c.mkv", starts, 160, 90, 200_000)), 200, "")
	// NVDEC refused this source while software decoding took it: the
	// worker remembers that beyond the job, so a new job of the same
	// source starts on the hybrid path, and one of another source on the
	// GPU path.
	hybrid := f.count("hybrid")
	wantCode(t, "a new job of the refused source", e.segment(testJobID(2), 0), 200, "")
	if f.count("cuda") != 2 || f.count("hybrid") != hybrid+1 {
		t.Errorf("log %v: the new job of a refused source did not start on the hybrid path", f.log())
	}
	other := e.tcClip("d.mkv", 12, "192x108", 2000)
	wantCode(t, "nvenc create of another source", e.createJob(testJobID(4), nvencRequest("d.mkv", other, 160, 90, 200_000)), 200, "")
	wantCode(t, "a new job of another source takes the GPU path", e.segment(testJobID(4), 0), 200, "")
	if f.count("cuda") != 3 {
		t.Errorf("log %v: the job of another source did not take the GPU path", f.log())
	}
	for _, l := range f.log() {
		if !strings.HasSuffix(l, "/env=1") {
			t.Errorf("GPU child without the extra environment: %s", l)
		}
	}
	for _, id := range []string{id, testJobID(2), testJobID(3), testJobID(4)} {
		e.do("DELETE", jobPath(id), "", nil)
	}
	xNoChildren(t, "after delete")
	if g := e.srv.hls.gpuTranscodes.Load(); g != 0 {
		t.Errorf("%d GPU slots held after every job went", g)
	}
}

// TestNVENCRecheckRateLimited: failing runs re-run the check at most once
// per recheckAfterFailure, and health requests while it is off at most once
// per recheckOnHealth; a health request while it is on runs none.
func TestNVENCRecheckRateLimited(t *testing.T) {
	f := newFakeGPU(t)
	e := newEnv(t, f.config(HWAccelAuto))
	g := e.srv.gpu
	for range 5 {
		e.health()
	}
	g.runFailed() // the start-up check was just now: too soon
	time.Sleep(200 * time.Millisecond)
	if n := f.count("check"); n != 1 {
		t.Fatalf("%d checks, want only the start-up one", n)
	}
	g.mu.Lock()
	g.recheckAfterFailure = 0
	g.mu.Unlock()
	f.set("gpu-off", true)
	g.runFailed()
	eventually(t, 10*time.Second, "NVENC off", func() bool { return !g.usable() })
	g.mu.Lock()
	g.recheckAfterFailure = time.Hour
	g.mu.Unlock()
	for range 5 {
		e.health() // within recheckOnHealth of the last check
		g.runFailed()
	}
	time.Sleep(200 * time.Millisecond)
	if n := f.count("check"); n != 2 {
		t.Errorf("%d checks, want 2", n)
	}
	// A check never runs without a free GPU slot.
	g.mu.Lock()
	g.recheckOnHealth = 0
	g.mu.Unlock()
	for !e.srv.hls.trySlotFor(true) {
	}
	full := 1
	for e.srv.hls.trySlotFor(true) {
		full++
	}
	e.health()
	time.Sleep(200 * time.Millisecond)
	if n := f.count("check"); n != 2 {
		t.Errorf("a check ran with every GPU slot taken (%d checks)", n)
	}
	for range full {
		e.srv.hls.releaseSlotFor(true)
	}
	f.set("gpu-off", false)
	eventually(t, 10*time.Second, "NVENC back on", func() bool { return e.health().Video.NVENC })
}
