package mediaworker

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Phase 4 tests of NVENC jobs: slot accounting, the hybrid retry, path
// choice, hostile encoder values, the environment and the argument lists.

// x4Slots checks both pools are empty.
func x4Slots(t *testing.T, e *env, what string) {
	t.Helper()
	eventually(t, 10*time.Second, what+": slots back", func() bool {
		return e.srv.hls.gpuTranscodes.Load() == 0 && e.srv.hls.transcodes.Load() == 0
	})
}

const x4FailModes = `
*h264_nvenc*"-f null -") ;;
*"-hwaccel cuda"*h264_nvenc*)
  if [ -e $state/late-fail ]; then
    echo cuda >> $state/log
    ` + "FAKE" + ` "$@" &
    pid=$!
    n=0
    # Wait for the segment list to name a finished file (a file that
    # merely exists may still be being written, and the worker counts a
    # file only once the list names it); the worker polls the list while
    # the encoder is stopped, so it has seen the file before the kill.
    while [ $n -lt 1000 ]; do [ -s segments.csv ] && break; n=$((n+1)); sleep 0.01; done
    kill -STOP $pid 2>/dev/null
    sleep 0.8
    kill -9 $pid 2>/dev/null
    echo "late failure" >&2
    exit 1
  fi;;
*h264_nvenc*) if [ -e $state/hybrid-fail ]; then echo hybrid >> $state/log; echo "boom" >&2; exit 1; fi;;`

func x4FailEnv(t *testing.T, mod func(*Config)) (*env, *fakeGPU) {
	t.Helper()
	f := newFakeGPU(t)
	bin := x4Wrap(t, f, strings.ReplaceAll(x4FailModes, "FAKE", f.bin))
	e := newEnv(t, func(c *Config) {
		c.FFmpegPath, c.HWAccel = bin, HWAccelAuto
		c.MaxGPUTranscodes, c.MaxTranscodes = 2, 2
		if mod != nil {
			mod(c)
		}
	})
	g := e.srv.gpu
	g.mu.Lock()
	g.recheckAfterFailure, g.recheckOnHealth = time.Hour, time.Hour
	g.mu.Unlock()
	return e, f
}

// TestX4HybridRetryRules: the retry happens exactly once, a second failure
// drops the job, a failure after a file was written is not retried, init-only
// runs retry too, and no slot leaks anywhere.
func TestX4HybridRetryRules(t *testing.T) {
	e, f := x4FailEnv(t, nil)
	starts := e.tcClip("c.mkv", 30, "160x90", 2000)
	mk := func(n int) string {
		id := testJobID(n)
		wantCode(t, "create", e.createJob(id, nvencRequest("c.mkv", starts, 160, 90, 200_000)), 200, "")
		return id
	}

	t.Run("init only, NVDEC fails", func(t *testing.T) {
		f.set("nvdec-fail", true)
		defer f.set("nvdec-fail", false)
		id := mk(1)
		wantCode(t, "init", e.initSeg(id), 200, "")
		if f.count("cuda") != 1 || f.count("hybrid") != 1 {
			t.Errorf("log %v", f.log())
		}
		e.waitRunsPaused(id)
		x4Slots(t, e, "after the init")
		// The job keeps the hybrid path for every later run.
		wantCode(t, "segment", e.segment(id, 3), 200, "")
		wantCode(t, "far segment", e.segment(id, 10), 200, "")
		if f.count("cuda") != 1 {
			t.Errorf("a later run took the GPU path: %v", f.log())
		}
		e.do("DELETE", jobPath(id), "", nil)
		x4Slots(t, e, "after delete")
		// The worker remembers the refusal for the source; the subtests
		// below need the GPU path tried again.
		e.srv.hls.nvdecMu.Lock()
		if !e.srv.hls.nvdecRefused[nvdecKey{codec: "h264", pixFmt: "yuv420p", width: 160, height: 90}] {
			t.Errorf("the NVDEC refusal was not remembered: %v", e.srv.hls.nvdecRefused)
		}
		clear(e.srv.hls.nvdecRefused)
		e.srv.hls.nvdecMu.Unlock()
	})

	t.Run("both paths fail: tried once each, job dropped", func(t *testing.T) {
		before := len(f.log())
		f.set("nvdec-fail", true)
		f.set("hybrid-fail", true)
		defer f.set("nvdec-fail", false)
		defer f.set("hybrid-fail", false)
		id := mk(2)
		r := e.segment(id, 0)
		if r.Code == 200 {
			t.Fatalf("segment served: %d", r.Code)
		}
		l := f.log()[before:]
		if n := countPrefix(l, "cuda"); n != 1 || countPrefix(l, "hybrid") < 1 {
			t.Errorf("log %v", l)
		}
		// The hybrid log line is written by the wrapper and by the fake's
		// own hybrid branch; only the wrapper's runs: exactly one run.
		eventually(t, 10*time.Second, "job dropped", func() bool { return e.srv.hls.liveJob(id) == nil })
		x4Slots(t, e, "after the failure")
		if g := e.srv.hls.gpuTranscodes.Load(); g != 0 {
			t.Errorf("%d GPU slots", g)
		}
	})

	t.Run("failure after a file was written is not retried", func(t *testing.T) {
		before := len(f.log())
		f.set("late-fail", true)
		defer f.set("late-fail", false)
		id := mk(3)
		r := e.segment(id, 0)
		t.Logf("segment answer %d", r.Code)
		time.Sleep(1500 * time.Millisecond)
		l := f.log()[before:]
		if countPrefix(l, "cuda") < 1 {
			t.Errorf("the failing GPU-path run did not happen: %v", l)
		}
		if countPrefix(l, "hybrid") != 0 {
			t.Errorf("a run that had written a file was retried: %v", l)
		}
		e.do("DELETE", jobPath(id), "", nil)
		x4Slots(t, e, "after the late failure")
	})
	xNoChildren(t, "end")
}

func countPrefix(l []string, p string) int {
	n := 0
	for _, s := range l {
		if strings.HasPrefix(s, p) {
			n++
		}
	}
	return n
}

// TestX4SlotsNeverLeak: cancels, deletes, failures and refusals on both
// pools leave both pools empty.
func TestX4SlotsNeverLeak(t *testing.T) {
	e, f := x4FailEnv(t, func(c *Config) { c.MaxGPUTranscodes = 1 })
	starts := e.tcClip("c.mkv", 30, "160x90", 2000)
	for round := range 3 {
		ids := []string{testJobID(10 + round*10), testJobID(11 + round*10), testJobID(12 + round*10)}
		wantCode(t, "create", e.createJob(ids[0], nvencRequest("c.mkv", starts, 160, 90, 200_000)), 200, "")
		wantCode(t, "create", e.createJob(ids[1], nvencRequest("c.mkv", starts, 160, 90, 200_000)), 200, "")
		wantCode(t, "create", e.createJob(ids[2], transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)), 200, "")
		f.set("nvdec-fail", round == 1)
		// Runs hang (after the GPU-path failure, in round 1), so each
		// started run still holds its slot when it is looked at; a run
		// over a short clip may otherwise fill its lookahead and stop
		// before startAndLeave sees it.
		f.set("hang", true)
		e.startAndLeave(ids[0])
		// The second NVENC job finds the single GPU slot taken (cap 1).
		r := e.segment(ids[1], 5)
		if r.Code != 503 {
			t.Errorf("round %d: second NVENC job %d, want busy", round, r.Code)
		}
		e.startAndLeave(ids[2])
		if h := e.health(); h.Video.NVENCFreeSlots < 0 || h.Video.NVENCFreeSlots > 1 {
			t.Errorf("health %+v", h.Video)
		}
		for _, id := range ids {
			e.do("DELETE", jobPath(id), "", nil)
		}
		f.set("hang", false)
		x4Slots(t, e, "round")
	}
	xNoChildren(t, "end")
}

// TestX4PathChoice: nvdecSuits against an independent statement of the
// table, over every combination.
func TestX4PathChoice(t *testing.T) {
	table := map[string][]string{
		"h264": {"yuv420p"}, "hevc": {"yuv420p", "yuv420p10le"}, "av1": {"yuv420p", "yuv420p10le"},
		"vp9": {"yuv420p", "yuv420p10le"}, "mpeg2video": {"yuv420p"}, "vp8": {"yuv420p"},
	}
	codecs := []string{"h264", "hevc", "av1", "vp9", "mpeg2video", "vp8", "mpeg4", "vc1", "prores", "mpeg1video", "wmv3", "theora", "H264", "", "h264 "}
	fmts := []string{"yuv420p", "yuv420p10le", "yuv422p", "yuv444p", "yuv420p12le", "yuvj420p", "nv12", "p010le", "gray", "", "YUV420P", "yuv420p10be", "yuv420p "}
	ranges := []string{"", "tv", "pc", "unknown", "PC", "full"}
	for _, codec := range codecs {
		for _, pf := range fmts {
			for _, rg := range ranges {
				for _, rot := range []int{0, 90, 180, 270} {
					for _, deint := range []bool{false, true} {
						for _, av1 := range []bool{false, true} {
							want := slices.Contains(table[codec], pf) && rg != "pc" && rot == 0 && !deint && (codec != "av1" || av1)
							dec, ok := nvdecSuits(codec, pf, rg, rot, deint, av1)
							if ok != want {
								t.Fatalf("%q %q range %q rot %d deint %v av1 %v: ok %v, want %v", codec, pf, rg, rot, deint, av1, ok, want)
							}
							if ok && (dec == "") != (codec != "av1") {
								t.Fatalf("%s: decoder %q", codec, dec)
							}
						}
					}
				}
			}
		}
	}
}

// x4Probe is an ffprobe answer for one video stream.
func x4Probe(codec, pix, rng string, rot int, field string) *ffProbe {
	st := map[string]any{"index": 0, "codec_type": "video", "codec_name": codec, "pix_fmt": pix, "width": 1920, "height": 1080,
		"avg_frame_rate": "25/1", "r_frame_rate": "25/1", "field_order": field}
	if rng != "" {
		st["color_range"] = rng
	}
	if rot != 0 {
		st["side_data_list"] = []any{map[string]any{"side_data_type": "Display Matrix", "rotation": rot}}
	}
	b, _ := json.Marshal(map[string]any{"streams": []any{st}, "format": map[string]any{"duration": "100.0", "start_time": "0.0"}})
	p, err := parseFFprobe(b)
	if err != nil {
		panic(err)
	}
	return p
}

// TestX4SpecPathChoice: hlsSpecFor makes the same choice from a real probe
// shape, and never takes the GPU path when the worker lacks NVDEC, or
// AV1's native decoder for AV1.
func TestX4SpecPathChoice(t *testing.T) {
	decoders := map[string]string{"h264": "", "hevc": "", "av1": decoderDav1d, "vp9": "", "mpeg2video": "", "vp8": "", "mpeg4": ""}
	for _, c := range []struct {
		name               string
		p                  *ffProbe
		deint              bool
		nvdec, av1         bool
		wantGPU            bool
		wantDecoder        string
		wantNVENC, wantSWD bool
	}{
		{"h264", x4Probe("h264", "yuv420p", "tv", 0, "progressive"), false, true, false, true, "", true, false},
		{"h264 unspecified range", x4Probe("h264", "yuv420p", "", 0, "progressive"), false, true, false, true, "", true, false},
		{"h264 full range", x4Probe("h264", "yuv420p", "pc", 0, "progressive"), false, true, false, false, "", true, false},
		{"h264 no nvdec", x4Probe("h264", "yuv420p", "tv", 0, "progressive"), false, false, false, false, "", true, false},
		{"h264 rotated -90", x4Probe("h264", "yuv420p", "tv", -90, "progressive"), false, true, false, false, "", true, false},
		{"h264 rotated 180", x4Probe("h264", "yuv420p", "tv", 180, "progressive"), false, true, false, false, "", true, false},
		{"h264 deinterlace", x4Probe("h264", "yuv420p", "tv", 0, "tt"), true, true, false, false, "", true, false},
		{"h264 interlaced, not deinterlaced", x4Probe("h264", "yuv420p", "tv", 0, "tt"), false, true, false, true, "", true, false},
		{"h264 10 bit", x4Probe("h264", "yuv420p10le", "tv", 0, "progressive"), false, true, false, false, "", true, false},
		{"hevc 10 bit", x4Probe("hevc", "yuv420p10le", "tv", 0, "progressive"), false, true, false, true, "", true, false},
		{"hevc 4:2:2", x4Probe("hevc", "yuv422p10le", "tv", 0, "progressive"), false, true, false, false, "", true, false},
		{"av1 with native decoder", x4Probe("av1", "yuv420p", "tv", 0, "progressive"), false, true, true, true, decoderNativeAV1, true, false},
		{"av1 without it", x4Probe("av1", "yuv420p", "tv", 0, "progressive"), false, true, false, false, "", true, false},
		{"mpeg4", x4Probe("mpeg4", "yuv420p", "tv", 0, "progressive"), false, true, false, false, "", true, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			req := nvencRequest("x.mkv", []int64{0, 6000, 12000}, 1920, 1080, 4_000_000)
			req.Video.Deinterlace = c.deint
			sp, err := hlsSpecFor(c.p, &req, decoders, settledGPU(worker.HLSEncoderNVENC, c.nvdec, c.av1))
			if err != nil {
				t.Fatal(err)
			}
			tc := sp.transcode
			if tc.hw != worker.HLSEncoderNVENC || tc.hwDecode != c.wantGPU || (c.wantGPU && tc.hwDecoder != c.wantDecoder) {
				t.Errorf("hw %q hwDecode %v decoder %q", tc.hw, tc.hwDecode, tc.hwDecoder)
			}
			// The software decoder of the hybrid path is kept for the
			// retry.
			if tc.decoder != decoders[c.p.Streams[0].CodecName.str()] {
				t.Errorf("software decoder %q", tc.decoder)
			}
			// The same job as software changes nothing but the encoder.
			req.Video.Encoder = worker.HLSEncoderSoftware
			sw, err := hlsSpecFor(c.p, &req, decoders, settledGPU(worker.HLSEncoderNVENC, c.nvdec, c.av1))
			if err != nil || sw.transcode.hw != "" || sw.transcode.hwDecode || sw.transcode.hwDecoder != "" {
				t.Errorf("software spec %+v err %v", sw.transcode, err)
			}
			req.Video.Encoder = ""
			sw2, _ := hlsSpecFor(c.p, &req, decoders, settledGPU(worker.HLSEncoderNVENC, c.nvdec, c.av1))
			if *sw2.transcode != *sw.transcode {
				t.Errorf("empty encoder differs from software")
			}
		})
	}
}

// TestX4EncoderValidation: hostile encoder values never reach a run.
func TestX4EncoderValidation(t *testing.T) {
	f := newFakeGPU(t)
	e := newEnv(t, f.config(HWAccelAuto))
	starts := e.tcClip("c.mkv", 12, "160x90", 2000)
	for _, enc := range []string{"NVENC", "Nvenc", " nvenc", "nvenc ", "nvenc\n", "nvenc\x00", "nvenc,software", "software,nvenc", "h264_nvenc", "libx264", "x264", " ", "\n", "none", "null", "../nvenc", "-c:v libx264", "nvenc;touch x", strings.Repeat("a", 70000), "SOFTWARE", "software\x00"} {
		req := transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)
		req.Video.Encoder = enc
		r := e.createJob(testJobID(1), req)
		if r.Code != 400 && r.Code != 413 {
			t.Errorf("encoder %.20q: status %d", enc, r.Code)
		}
	}
	// Audio and copy jobs carry no encoder.
	cp := transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)
	cp.Video = &worker.HLSVideo{Mode: worker.HLSVideoCopy, Encoder: worker.HLSEncoderSoftware}
	wantCode(t, "software encoder on a copy job", e.createJob(testJobID(2), cp), 400, worker.CodeBadRequest)
	// Raw JSON: a non-string encoder.
	body := []byte(`{"root":"films","path":"c.mkv","kind":"video","stream":0,"segment_starts_ms":[0,2000,4000],"video":{"mode":"h264","width":160,"height":90,"bit_rate":200000,"max_rate":250000,"encoder":["nvenc"]}}`)
	if r := e.do("PUT", jobPath(testJobID(3)), "application/json", body); r.Code != 400 {
		t.Errorf("array encoder: %d %s", r.Code, r.Body)
	}
	if n := f.count("cuda") + f.count("hybrid"); n != 0 {
		t.Errorf("%d NVENC runs after hostile creates", n)
	}
	// The job id is the same job whichever way software is spelled.
	a := transcodeRequest("c.mkv", starts, 160, 90, 200_000, false)
	b := a
	v := *a.Video
	v.Encoder = worker.HLSEncoderSoftware
	b.Video = &v
	wantCode(t, "empty", e.createJob(testJobID(4), a), 200, "")
	wantCode(t, "spelled out, same id", e.createJob(testJobID(4), b), 200, "")
	wantCode(t, "same id, nvenc: a different job", e.createJob(testJobID(4), nvencRequest("c.mkv", starts, 160, 90, 200_000)), 409, worker.CodeConflict)
}

// TestX4EnvAndArgv: GPU children, and only they, get the operator's two
// variables; nothing else of the worker's environment reaches any child;
// no request text reaches an argument list; software argument lists do not
// depend on how software is spelled.
func TestX4EnvAndArgv(t *testing.T) {
	t.Setenv("CUDA_VISIBLE_DEVICES", "7")
	t.Setenv("LD_LIBRARY_PATH", "/from/the/process")
	t.Setenv("CUEMARKD_SECRET_X4", "s3cret-value")
	t.Setenv("LD_PRELOAD", "/evil.so")
	f := newFakeGPU(t)
	log := filepath.Join(f.state, "x4log")
	wrap := x4Wrap(t, f, `*) {
  case "$*" in
    *h264_nvenc*"-f null -") k=check;;
    *"-hwaccel cuda"*) k=cuda;;
    *h264_nvenc*) k=hybrid;;
    *libx264*segment*) k=sw;;
    *) k=other;;
  esac
  echo "$k ENV $(env | cut -d= -f1 | grep -v -E '^(_|PWD|SHLVL|OLDPWD)$' | sort | tr '\n' ,) $(env | grep -E '^(CUDA|LD_LIB)' | sort | tr '\n' ' ')"
  case "$k" in cuda|hybrid|sw) echo "$k ARGV $*";; esac
} >> `+log+`;;`)
	e := newEnv(t, func(c *Config) {
		c.FFmpegPath, c.HWAccel = wrap, HWAccelAuto
		c.GPUEnv = []string{"CUDA_VISIBLE_DEVICES=1", "LD_LIBRARY_PATH=/gpulibs"}
	})
	rel := "x4 name `touch pwn` $(id) -f lavfi;rm.mkv"
	starts := e.tcClip(rel, 12, "160x90", 2000)
	for n, req := range []worker.HLSJobRequest{
		nvencRequest(rel, starts, 160, 90, 200_000),
		transcodeRequest(rel, starts, 160, 90, 200_000, false),
		func() worker.HLSJobRequest {
			r := transcodeRequest(rel, starts, 160, 90, 200_000, false)
			v := *r.Video
			v.Encoder = worker.HLSEncoderSoftware
			r.Video = &v
			return r
		}(),
	} {
		req.Group = testJobID(900)
		id := testJobID(n + 1)
		wantCode(t, "create", e.createJob(id, req), 200, "")
		wantCode(t, "segment", e.segment(id, 0), 200, "")
		e.waitRunsPaused(id)
	}
	b, _ := os.ReadFile(log)
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	var swArgv []string
	seen := map[string]int{}
	for _, l := range lines {
		k, rest, _ := strings.Cut(l, " ")
		if strings.HasPrefix(rest, "ARGV") {
			for _, bad := range []string{"touch pwn", "$(id)", "lavfi;rm", "x4 name"} {
				if strings.Contains(rest, bad) {
					t.Errorf("request text %q in argv: %.300s", bad, rest)
				}
			}
			if k == "sw" {
				swArgv = append(swArgv, rest)
				if strings.Contains(rest, "nvenc") || strings.Contains(rest, "cuda") {
					t.Errorf("software argv names the GPU: %.300s", rest)
				}
			}
			continue
		}
		seen[k]++
		_, vars, _ := strings.Cut(strings.TrimPrefix(rest, "ENV "), ", ")
		gpuKind := k == "check" || k == "cuda" || k == "hybrid"
		base := "ENV HOME,LC_ALL,PATH,TMPDIR,"
		if gpuKind {
			if !strings.HasPrefix(rest, "ENV CUDA_VISIBLE_DEVICES,HOME,LC_ALL,LD_LIBRARY_PATH,PATH,TMPDIR,") || !strings.Contains(vars, "CUDA_VISIBLE_DEVICES=1 LD_LIBRARY_PATH=/gpulibs") {
				t.Errorf("GPU child env: %s", l)
			}
		} else if !strings.HasPrefix(rest, base) || strings.Contains(rest, "CUDA") || strings.Contains(rest, "gpulibs") || strings.Contains(rest, "SECRET") || strings.Contains(rest, "PRELOAD") {
			t.Errorf("%s child env: %s", k, l)
		}
	}
	if seen["check"] == 0 || seen["cuda"] == 0 || seen["sw"] != 2 || seen["other"] == 0 {
		t.Errorf("children seen %v", seen)
	}
	if len(swArgv) == 2 && swArgv[0] != swArgv[1] {
		t.Errorf("software argv differs between empty and software encoder:\n%s\n%s", swArgv[0], swArgv[1])
	}
}

// settledGPU is a gpu state that settled on encoder, with or without its
// GPU decode path and ffmpeg's native AV1 decoder (for hlsSpecFor).
func settledGPU(encoder string, decode, av1 bool) *gpu {
	g := &gpu{av1: av1}
	for _, b := range hwBackends {
		if b.encoder == encoder {
			g.choice.Store(&hwChoice{hwCandidate: hwCandidate{b: b, decode: decode}})
		}
	}
	return g
}
