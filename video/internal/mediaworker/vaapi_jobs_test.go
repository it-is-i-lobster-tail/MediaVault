package mediaworker

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// VA-API jobs without a GPU, as nvenc_jobs_test.go does for NVENC: a fake
// ffmpeg that lists the VA-API pieces (and NVENC's, so auto has both to
// choose from), answers each functional check as its state directory says,
// and runs a VA-API transcode as the real ffmpeg with libx264 in place of
// h264_vaapi (and the software scaler in place of scale_vaapi). Each check
// logs "check-<encoder>/lp=<0|1>/dev=<device>", each VA-API run
// "vaapi-gpu" or "vaapi-hybrid" with its low-power setting.
//
// State files: nvenc-off and vaapi-off make that encoder's check fail;
// no-lp makes the low-power check fail (an AMD GPU); decode-fail makes
// every -hwaccel vaapi run fail before writing anything.

type fakeVAAPI struct{ *fakeGPU }

func newFakeVAAPI(t *testing.T) *fakeVAAPI {
	t.Helper()
	real := realFFmpeg(t)
	f := &fakeGPU{t: t, state: t.TempDir()}
	f.bin = fakeBin(t, t.TempDir(), "ffmpeg-vaapi", `
real=`+real+`
state=`+f.state+`
case "$*" in
  "-hide_banner -encoders") "$real" "$@" | grep -v -e h264_vaapi -e h264_nvenc; echo " V....D h264_nvenc  NVIDIA NVENC H.264 encoder (codec h264)"; echo " V....D h264_vaapi  H.264/AVC (VAAPI) (codec h264)"; exit 0;;
  "-hide_banner -filters") "$real" "$@" | grep -v -e scale_vaapi -e hwupload -e scale_cuda; echo " ... scale_vaapi  V->V  Scale to/from VAAPI surfaces."; echo " ... hwupload  V->V  Upload a normal frame to a hardware frame"; echo " ... scale_cuda  V->V  GPU accelerated video resizer"; exit 0;;
  "-hide_banner -hwaccels") echo "Hardware acceleration methods:"; echo cuda; echo vaapi; exit 0;;
  *-version*|*-decoders*|*-protocols*|*-muxers*|*-demuxers*|*startup-check*) exec "$real" "$@";;
esac
case "$*" in
  *h264_nvenc*"-f null -")
    echo "check-nvenc/lp=0/dev=none" >> "$state/log"
    [ -e "$state/nvenc-off" ] && { echo "no CUDA-capable device" >&2; exit 1; }
    exit 0;;
  *h264_vaapi*"-f null -")
    lp=0; case "$*" in *"-low_power 1"*) lp=1;; esac
    dev=$(printf '%s' "$*" | sed -n 's/.*vaapi=va:\([^ ]*\).*/\1/p')
    echo "check-vaapi/lp=$lp/dev=$dev" >> "$state/log"
    [ -e "$state/vaapi-off" ] && { echo "Failed to initialise VAAPI connection" >&2; exit 1; }
    [ $lp = 1 ] && [ -e "$state/no-lp" ] && { echo "Low-power encoding is not supported" >&2; exit 1; }
    exit 0;;
  *h264_vaapi*) ;;
  *) exec "$real" "$@";;
esac
lp=0; case "$*" in *"-low_power 1"*) lp=1;; esac
case "$*" in
  *"-hwaccel vaapi"*)
    echo "vaapi-gpu/lp=$lp" >> "$state/log"
    [ -e "$state/decode-fail" ] && { echo "vaapi: no decoder" >&2; exit 1; };;
  *) echo "vaapi-hybrid/lp=$lp" >> "$state/log";;
esac
skip=0
for a in "$@"; do
  shift
  if [ $skip = 1 ]; then skip=0; continue; fi
  case "$a" in
    -init_hw_device|-filter_hw_device|-hwaccel|-hwaccel_device|-hwaccel_output_format|-low_power|-rc_mode|-g|-idr_interval|-bf|-b_depth|-sei|-aud) skip=1; continue;;
    h264_vaapi) set -- "$@" libx264 -preset ultrafast -x264-params keyint=infinite:scenecut=0; continue;;
    *scale_vaapi=*) a=$(printf '%s' "$a" | sed 's/scale_vaapi=w=\([0-9]*\):h=\([0-9]*\):format=nv12:mode=hq/scale=\1:\2:flags=bicubic:out_range=tv,format=yuv420p/');;
    *",format=nv12,hwupload"*) a=$(printf '%s' "$a" | sed 's/,format=nv12,hwupload//');;
  esac
  set -- "$@" "$a"
done
exec "$real" "$@"
`)
	return &fakeVAAPI{f}
}

// vaapiConfig points a worker at the fake in mode, with a named device (no
// render node exists in a test).
func (f *fakeVAAPI) vaapiConfig(mode string) func(*Config) {
	return func(c *Config) { c.FFmpegPath, c.HWAccel, c.VAAPIDevice = f.bin, mode, "/dev/dri/renderD129" }
}

// vaapiRequest is transcodeRequest with the VA-API encoder.
func vaapiRequest(rel string, starts []int64, w, h, rate int) worker.HLSJobRequest {
	req := transcodeRequest(rel, starts, w, h, rate, false)
	req.Video.Encoder = worker.HLSEncoderVAAPI
	return req
}

// TestVAAPIModes: vaapi settles on VA-API in low-power mode when the GPU
// has it, and in the other mode when it has not (an AMD GPU); auto prefers
// NVENC and falls to VA-API when NVENC's check fails; vaapi without a
// working device is a start-up error; health names the encoder, and only
// it, and the NVENC fields stay off.
func TestVAAPIModes(t *testing.T) {
	needTools(t)
	for _, c := range []struct {
		name, mode  string
		state       []string
		want        string
		lowPower    bool
		wantChecks  []string
		startupFail bool
	}{
		{"vaapi, low power", HWAccelVAAPI, nil, worker.HLSEncoderVAAPI, true,
			[]string{"check-vaapi/lp=1/dev=/dev/dri/renderD129"}, false},
		{"vaapi, AMD", HWAccelVAAPI, []string{"no-lp"}, worker.HLSEncoderVAAPI, false,
			[]string{"check-vaapi/lp=1/dev=/dev/dri/renderD129", "check-vaapi/lp=0/dev=/dev/dri/renderD129"}, false},
		{"auto prefers NVENC", HWAccelAuto, nil, worker.HLSEncoderNVENC, false,
			[]string{"check-nvenc/lp=0/dev=none"}, false},
		{"auto falls to VA-API", HWAccelAuto, []string{"nvenc-off"}, worker.HLSEncoderVAAPI, true,
			[]string{"check-nvenc/lp=0/dev=none", "check-vaapi/lp=1/dev=/dev/dri/renderD129"}, false},
		{"auto without either", HWAccelAuto, []string{"nvenc-off", "vaapi-off"}, "", false,
			[]string{"check-nvenc/lp=0/dev=none", "check-vaapi/lp=1/dev=/dev/dri/renderD129", "check-vaapi/lp=0/dev=/dev/dri/renderD129"}, false},
		{"vaapi without a device", HWAccelVAAPI, []string{"vaapi-off"}, "", false, nil, true},
		{"nvidia ignores VA-API", HWAccelNVIDIA, []string{"nvenc-off"}, "", false, nil, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeVAAPI(t)
			for _, s := range c.state {
				f.set(s, true)
			}
			srv, _, err := x4New(t, f.bin, c.mode, func(cfg *Config) { cfg.VAAPIDevice = "/dev/dri/renderD129" })
			if c.startupFail {
				var ge *GPUError
				if !errors.As(err, &ge) || ge.Mode != c.mode || !strings.Contains(err.Error(), "GPU ("+c.mode+")") {
					t.Fatalf("err %v, want a GPUError for %s", err, c.mode)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := srv.HWEncoder(); got != c.want {
				t.Errorf("encoder %q, want %q", got, c.want)
			}
			var checks []string
			for _, l := range f.log() {
				if strings.HasPrefix(l, "check-") {
					checks = append(checks, l)
				}
			}
			if !slices.Equal(checks, c.wantChecks) {
				t.Errorf("checks %v, want %v", checks, c.wantChecks)
			}
			e := &env{t: t, srv: srv}
			h := e.health().Video
			if h.HWEncoder != c.want || (c.want != "") != (h.HWSlots == defaultMaxGPUTranscodes) {
				t.Errorf("health %+v", h)
			}
			if h.NVENC != (c.want == worker.HLSEncoderNVENC) || (h.NVENCSlots != 0) != h.NVENC {
				t.Errorf("legacy NVENC fields %+v", h)
			}
			if c.want == worker.HLSEncoderVAAPI && srv.gpu.current().lowPower != c.lowPower {
				t.Errorf("low power %v, want %v", srv.gpu.current().lowPower, c.lowPower)
			}
		})
	}
}

// TestVAAPIJobs: a worker on VA-API refuses NVENC and VideoToolbox jobs
// (it offers one encoder and never substitutes), runs VA-API jobs on the
// GPU path when the source suits it and on the hybrid path when it is
// rotated, with the low-power mode the check found, and falls back to
// the hybrid path for good when GPU decoding fails before the first file.
func TestVAAPIJobs(t *testing.T) {
	needTools(t)
	f := newFakeVAAPI(t)
	f.set("no-lp", true)
	e := newEnv(t, f.vaapiConfig(HWAccelVAAPI))
	starts := e.tcClip("c.mkv", 12, "320x180", 6000)
	for _, enc := range []string{worker.HLSEncoderNVENC, worker.HLSEncoderVideoToolbox} {
		req := transcodeRequest("c.mkv", starts, 320, 180, 400_000, false)
		req.Video.Encoder = enc
		wantCode(t, enc+" on a VA-API worker", e.createJob(testJobID(9), req), 422, worker.CodeUnsupported)
	}
	wantCode(t, "create", e.createJob(testJobID(1), vaapiRequest("c.mkv", starts, 320, 180, 400_000)), 200, "")
	wantCode(t, "segment", e.segment(testJobID(1), 0), 200, "")
	if f.count("vaapi-gpu/lp=0") != 1 || f.count("vaapi-hybrid") != 0 {
		t.Errorf("log %v, want one GPU-path run without low power", f.log())
	}
	if c, g := e.srv.hls.transcodes.Load(), e.srv.hls.gpuTranscodes.Load(); c != 0 || g > 1 {
		t.Errorf("slots: %d software, %d GPU", c, g)
	}
	e.do("DELETE", jobPath(testJobID(1)), "", nil)

	// GPU decoding fails before the first file: the run is retried on the
	// hybrid path, which the job keeps.
	f.set("decode-fail", true)
	wantCode(t, "create", e.createJob(testJobID(2), vaapiRequest("c.mkv", starts, 320, 180, 400_000)), 200, "")
	wantCode(t, "segment after a decode failure", e.segment(testJobID(2), 0), 200, "")
	if f.count("vaapi-hybrid") != 1 {
		t.Errorf("log %v, want a hybrid retry", f.log())
	}
	e.do("DELETE", jobPath(testJobID(2)), "", nil)
	xNoChildren(t, "after delete")
	e.assertScratchEmpty()
}
