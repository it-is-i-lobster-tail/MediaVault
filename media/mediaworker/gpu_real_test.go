package mediaworker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// Transcoding on a real GPU. These tests run only on a machine with one
// and an ffmpeg built for it, and only when asked for:
//
//	MEDIAVAULT_TEST_GPU=nvidia go test -count=1 -run 'GPUReal|NVIDIAReal' ./media/mediaworker/
//	MEDIAVAULT_TEST_GPU=vaapi ...         (Intel or AMD on Linux, /dev/dri)
//	MEDIAVAULT_TEST_GPU=videotoolbox ...  (Apple silicon on macOS)
//
// (MEDIAVAULT_TEST_NVIDIA=1 is MEDIAVAULT_TEST_GPU=nvidia.) They hold GPU jobs
// to the contract of a transcode (see hls_transcode_test.go) on both
// decode paths; the NVIDIAReal tests are NVIDIA's alone.

// realGPU is the GPU the environment asks the tests for: its HWAccel mode
// and its encoder.
type realGPU struct{ mode, encoder string }

// needRealGPU skips unless the environment asks for the GPU tests.
func needRealGPU(t *testing.T) realGPU {
	t.Helper()
	v := os.Getenv("MEDIAVAULT_TEST_GPU")
	if v == "" && os.Getenv("MEDIAVAULT_TEST_NVIDIA") == "1" {
		v = HWAccelNVIDIA
	}
	var g realGPU
	switch v {
	case HWAccelNVIDIA:
		g = realGPU{HWAccelNVIDIA, worker.HLSEncoderNVENC}
	case HWAccelVAAPI:
		g = realGPU{HWAccelVAAPI, worker.HLSEncoderVAAPI}
	case HWAccelVideoToolbox:
		g = realGPU{HWAccelVideoToolbox, worker.HLSEncoderVideoToolbox}
	default:
		t.Skip("set MEDIAVAULT_TEST_GPU to nvidia, vaapi or videotoolbox on a machine with that GPU")
	}
	needTools(t)
	return g
}

// needNVIDIA skips unless the environment asks for the NVIDIA tests.
func needNVIDIA(t *testing.T) {
	t.Helper()
	if g := needRealGPU(t); g.mode != HWAccelNVIDIA {
		t.Skip("an NVIDIA-only test")
	}
}

// newGPUEnv is a worker that requires g, finding its devices where the
// machine has them.
func newGPUEnv(t *testing.T, g realGPU, mod func(*Config)) *env {
	t.Helper()
	return newEnv(t, func(c *Config) {
		c.HWAccel, c.DRIDir = g.mode, "/dev/dri"
		if mod != nil {
			mod(c)
		}
	})
}

// newNVIDIAEnv is a worker that requires the NVIDIA GPU.
func newNVIDIAEnv(t *testing.T, mod func(*Config)) *env {
	t.Helper()
	return newGPUEnv(t, realGPU{HWAccelNVIDIA, worker.HLSEncoderNVENC}, mod)
}

// avcCLevel returns the profile, constraint and level bytes of init's avcC
// box.
func avcCLevel(t *testing.T, init []byte) [3]byte {
	t.Helper()
	i := bytes.Index(init, []byte("avcC"))
	if i < 0 || i+8 > len(init) {
		t.Fatal("init segment has no avcC")
	}
	return [3]byte{init[i+5], init[i+6], init[i+7]}
}

// fetchGPU is fetchTranscode for a GPU job, on the hybrid path from
// its first run when hybrid is set.
func (e *env) fetchGPU(id string, req worker.HLSJobRequest, order []int, hybrid bool) tcFetched {
	e.t.Helper()
	if r := e.createJob(id, req); r.Code != 200 {
		e.t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	j := e.srv.hls.liveJob(id)
	j.mu.Lock()
	j.noNVDEC = hybrid
	j.mu.Unlock()
	f := e.fetchTranscode(id, req, order)
	j.mu.Lock()
	fell := j.noNVDEC && !hybrid
	j.mu.Unlock()
	if fell && j.spec.transcode.hwDecode {
		e.t.Errorf("%s: a GPU-path run failed and the job fell back to the hybrid path", id)
	}
	return f
}

// TestGPURealSources: every generated source transcodes on the GPU to
// the contract, with runs starting anywhere, on the path the worker picks
// and on the hybrid path, and both paths, every run and every job write the
// same init segment, whose avcC names the level the plan's CODECS does.
func TestGPURealSources(t *testing.T) {
	g := needRealGPU(t)
	e := newGPUEnv(t, g, nil)
	enc := encoderList(t)
	srcs := tcSources()
	if s, ok := av1Source(t); ok {
		srcs = append(srcs, s)
	}
	for i, src := range srcs {
		t.Run(src.name, func(t *testing.T) {
			e.t = t
			for _, n := range src.encoders {
				if !enc[n] {
					t.Skipf("ffmpeg lacks the %s encoder", n)
				}
			}
			file := e.genFile(src.name, src.args...)
			p := e.probeResult(src.name)
			if len(p.Video) == 0 || p.Video[0].StartMS == nil {
				t.Fatal("no video stream with a start")
			}
			v := p.Video[0]
			if _, ok := e.srv.decoders[v.Codec]; !ok {
				t.Skipf("ffmpeg cannot decode %s", v.Codec)
			}
			src.videoStartMS = float64(*v.StartMS)
			starts := uniformPlan(*v.StartMS+v.DurationMS, 6000)
			req := transcodeRequest(src.name, starts, src.width, src.height, 600_000, src.deint)
			req.Video.Encoder = g.encoder
			frames := sourceFrames(t, file)
			base := 1000 + 10*i
			a := e.fetchGPU(testJobID(base), req, []int{2, 4, 0}, false)
			checkTranscodeOutput(t, a, starts, src, frames)
			b := e.fetchGPU(testJobID(base+1), req, []int{4, 3, 2, 1, 0}, false)
			checkTranscodeOutput(t, b, starts, src, frames)
			h := e.fetchGPU(testJobID(base+2), req, []int{2, 4, 0}, true)
			checkTranscodeOutput(t, h, starts, src, frames)
			if !bytes.Equal(a.init, b.init) || !bytes.Equal(a.init, h.init) {
				t.Error("init segments differ between jobs or decode paths")
			}
			mr := req.Video.MaxRate
			level := worker.PickH264Level(src.width, src.height, v.FrameRate, mr, worker.TranscodeBufSize(req.Video.BitRate))
			if got := avcCLevel(t, a.init); got != [3]byte{0x64, 0x00, byte(level)} {
				t.Errorf("avcC %02X%02X%02X, plan CODECS avc1.6400%02X", got[0], got[1], got[2], level)
			}
			t.Logf("%s: GPU path %v", src.name, e.srv.hls.liveJob(testJobID(base)).spec.transcode.hwDecode)
			for k := range 3 {
				e.do("DELETE", jobPath(testJobID(base+k)), "", nil)
			}
		})
	}
	e.t = t
	eventually(t, 5*time.Second, "every GPU slot released", func() bool { return e.srv.hls.gpuTranscodes.Load() == 0 })
}

// TestGPUReal4KFasterThanRealTime: a 4K HEVC source to 1080p on the GPU
// path takes less wall time than its duration, fetched in order, and two
// such jobs at once both complete.
func TestGPUReal4KFasterThanRealTime(t *testing.T) {
	g := needRealGPU(t)
	e := newGPUEnv(t, g, nil)
	enc := encoderList(t)
	codec := []string{"-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=error"}
	if enc["hevc_nvenc"] {
		codec = []string{"-c:v", "hevc_nvenc", "-preset", "p1"}
	} else if !enc["libx265"] {
		t.Skip("no HEVC encoder")
	}
	const secs = 30
	e.genFile("4k.mkv", append([]string{"-f", "lavfi", "-i", "testsrc2=size=3840x2160:rate=24:duration=30"}, codec...)...)
	starts := uniformPlan(secs*1000, 6000)
	req := transcodeRequest("4k.mkv", starts, 1920, 1080, 8_000_000, false)
	req.Video.Encoder = g.encoder
	run := func(id string) (time.Duration, error) {
		if r := e.createJob(id, req); r.Code != 200 {
			return 0, errors.New("create: " + string(r.Body))
		}
		if !e.srv.hls.liveJob(id).spec.transcode.hwDecode {
			return 0, errors.New("8-bit HEVC did not take the GPU path")
		}
		t0 := time.Now()
		for n := range starts {
			if r := e.segment(id, n); r.Code != 200 {
				return 0, errors.New("segment: " + string(r.Body))
			}
		}
		return time.Since(t0), nil
	}
	d, err := run(testJobID(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("30 s of 4K HEVC to 1080p in %v", d)
	if d >= secs*time.Second {
		t.Errorf("took %v for %d s of video", d, secs)
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range 2 {
		wg.Go(func() {
			var dd time.Duration
			dd, errs[i] = run(testJobID(10 + i))
			t.Logf("concurrent job %d: %v", i, dd)
		})
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	for _, id := range []string{testJobID(1), testJobID(10), testJobID(11)} {
		e.do("DELETE", jobPath(id), "", nil)
	}
}

// TestNVIDIARealDeviceHidden: with the device hidden from the GPU children
// the check fails: auto offers no NVENC, and nvidia does not start.
func TestNVIDIARealDeviceHidden(t *testing.T) {
	needNVIDIA(t)
	e := newEnv(t, func(c *Config) { c.HWAccel, c.GPUEnv = HWAccelAuto, []string{"CUDA_VISIBLE_DEVICES="} })
	if h := e.health(); h.Video.NVENC || h.Video.NVENCFreeSlots != 0 {
		t.Errorf("health with the device hidden: %+v", h.Video)
	}
	_, err := New(context.Background(), Config{Roots: map[string]string{"films": t.TempDir()}, ScratchDir: t.TempDir(), ScratchOnDisk: true,
		HWAccel: HWAccelNVIDIA, GPUEnv: []string{"CUDA_VISIBLE_DEVICES="}})
	var ge *GPUError
	if !errors.As(err, &ge) {
		t.Errorf("nvidia with the device hidden: %v", err)
	}
	// And visible: offered, with every slot free.
	e2 := newNVIDIAEnv(t, nil)
	if h := e2.health(); !h.Video.NVENC || h.Video.NVENCFreeSlots != defaultMaxGPUTranscodes {
		t.Errorf("health: %+v", h.Video)
	}
}
