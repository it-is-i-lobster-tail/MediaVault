package mediaworker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Fixtures for phase-2 tests. Video is H.264 with B-frames and a keyframe
// every 2 s (24 fps), so a 6 s plan cuts at 0, 6, 12, ...; the MPEG-TS
// variant starts at a non-zero time with video and audio starting at
// different times, which is what exercises the timeline handling.

// genAV writes a 30 s clip into the root: H.264 (B-frames, GOP 2 s), AAC
// stereo 48 kHz, AC-3 5.1, in container ext ("mkv", "ts", "mp4").
func (e *env) genAV(rel string, secs int) string {
	e.t.Helper()
	p := filepath.Join(e.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	d := strconv.Itoa(secs)
	args := []string{
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=" + d,
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=" + d,
		"-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=" + d,
		"-map", "0:v", "-map", "1:a", "-map", "2:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-x264-params", "b-pyramid=0",
		"-c:a:0", "aac", "-b:a:0", "96k", "-ac:a:0", "2",
		"-c:a:1", "ac3", "-b:a:1", "192k", "-ac:a:1", "6",
	}
	if strings.HasSuffix(rel, ".ts") {
		// Move the start well away from zero, and the audio away from
		// the video.
		args = append(args, "-output_ts_offset", "7.5")
	}
	ff(e.t, append(args, p)...)
	return p
}

// needEncoders skips when this ffmpeg lacks an encoder the fixtures need.
func needEncoders(t *testing.T, names ...string) {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Skip("ffmpeg -encoders failed")
	}
	have := parseComponentList(out)
	for _, n := range names {
		if !have[n] {
			t.Skipf("ffmpeg lacks the %s encoder", n)
		}
	}
}

func (e *env) jsonDo(method, route string, in any) resp {
	e.t.Helper()
	b, _ := json.Marshal(in)
	return e.do(method, route, "application/json", b)
}

func (e *env) keyframes(rel string, stream int) worker.KeyframesResult {
	e.t.Helper()
	r := e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: rel, Stream: stream})
	if r.Code != 200 {
		e.t.Fatalf("keyframes: %d %s", r.Code, r.Body)
	}
	var kf worker.KeyframesResult
	if err := json.Unmarshal(r.Body, &kf); err != nil {
		e.t.Fatal(err)
	}
	return kf
}

// planSegments is the segment plan cuemarkd uses: cut at the first
// keyframe at least target after the previous cut; the first start is 0.
func planSegments(kf []int64, targetMS int64) []int64 {
	starts := []int64{0}
	for _, k := range kf {
		if k >= starts[len(starts)-1]+targetMS {
			starts = append(starts, k)
		}
	}
	return starts
}

func jobPath(id string) string { return worker.PathHLSJobs + "/" + id }

func testJobID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func (e *env) createJob(id string, req worker.HLSJobRequest) resp {
	e.t.Helper()
	return e.jsonDo("PUT", jobPath(id), req)
}

func (e *env) segment(id string, n int) resp {
	e.t.Helper()
	return e.do("GET", jobPath(id)+"/segments/"+strconv.Itoa(n), "", nil)
}

func (e *env) initSeg(id string) resp {
	e.t.Helper()
	return e.do("GET", jobPath(id)+"/init.mp4", "", nil)
}

// firstSampleMS returns the time, in ms, of the first sample (decoding
// order) of init+seg as ffprobe reads it, and the number of packets.
//
// For video it is the decoding time. The segments use negative composition
// offsets, so the first sample's decoding time equals its presentation
// time (ISO BMFF: CT = DT + offset, and the first offset is 0); ffprobe's
// MP4 demuxer instead shifts every presentation time by the largest
// negative offset of the fragment, so its pts would be one or two frames
// late. Audio has no reordering: decoding and presentation times agree.
func firstSampleMS(t *testing.T, init, seg []byte) (float64, int) {
	t.Helper()
	f := filepath.Join(t.TempDir(), "s.mp4")
	if err := os.WriteFile(f, append(append([]byte{}, init...), seg...), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=dts_time", "-of", "csv=p=0", f).Output()
	if err != nil {
		t.Fatalf("ffprobe on segment: %v", err)
	}
	lines := strings.Fields(string(out))
	if len(lines) == 0 {
		t.Fatal("segment has no packets")
	}
	x, err := strconv.ParseFloat(strings.TrimSuffix(lines[0], ","), 64)
	if err != nil {
		t.Fatalf("pts %q: %v", lines[0], err)
	}
	return x * 1000, len(lines)
}

// checkSegments fetches the given segments of job id and checks that each
// one's first sample is at its planned start within tolMS (segment 0 only
// needs to start within its own span).
func (e *env) checkSegments(id string, starts []int64, tolMS float64, ns ...int) {
	e.t.Helper()
	ir := e.initSeg(id)
	if ir.Code != 200 || len(ir.Body) == 0 {
		e.t.Fatalf("init: %d %.200s", ir.Code, ir.Body)
	}
	for _, n := range ns {
		r := e.segment(id, n)
		if r.Code != 200 {
			e.t.Fatalf("segment %d: %d %.300s", n, r.Code, r.Body)
		}
		if r.Header.Get("Content-Length") != strconv.Itoa(len(r.Body)) {
			e.t.Errorf("segment %d: Content-Length %q for %d bytes", n, r.Header.Get("Content-Length"), len(r.Body))
		}
		if !bytes.Equal(r.Body[4:8], []byte("moof")) {
			e.t.Errorf("segment %d starts with %q, want moof", n, r.Body[4:8])
		}
		got, _ := firstSampleMS(e.t, ir.Body, r.Body)
		want := float64(starts[n])
		if n == 0 {
			if got < 0 || got >= float64(starts[1]) {
				e.t.Errorf("segment 0 starts at %.3f ms", got)
			}
			continue
		}
		e.t.Logf("segment %d: first sample %.3f ms, planned %d", n, got, starts[n])
		if math.Abs(got-want) > tolMS {
			e.t.Errorf("segment %d: first sample at %.3f ms, planned %d ms (tolerance %.1f)", n, got, starts[n], tolMS)
		}
	}
}

func TestHLSTimeline(t *testing.T) {
	needEncoders(t, "libx264", "aac", "ac3", "eac3", "flac")
	e := newEnv(t, nil)
	for _, name := range []string{"av.ts", "av.mkv", "av.mp4"} {
		t.Run(name, func(t *testing.T) {
			e.t = t
			e.genAV(name, 30)
			kf := e.keyframes(name, 0)
			starts := planSegments(kf.TimesMS, 6000)
			if len(starts) < 4 {
				t.Fatalf("plan %v from keyframes %v", starts, kf.TimesMS)
			}
			const frameMS = 1000.0 / 24
			cases := []struct {
				name string
				req  worker.HLSJobRequest
				tol  float64
			}{
				{"video", worker.HLSJobRequest{Kind: worker.HLSKindVideo, Stream: 0}, frameMS},
				{"audio-copy", worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 1, Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}}, 1024.0 / 48},
				{"audio-aac", worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 2, Audio: &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}}, 1024.0 / 48},
				{"audio-eac3", worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 2, Audio: &worker.HLSAudio{Mode: worker.HLSAudioEAC3}}, 1536.0 / 48},
				{"audio-flac", worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 2, Audio: &worker.HLSAudio{Mode: worker.HLSAudioFLAC}}, 4608.0 / 48},
			}
			for i, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					e.t = t
					c.req.Root, c.req.Path, c.req.SegmentStartsMS = "films", name, starts
					id := testJobID(i + 1)
					if r := e.createJob(id, c.req); r.Code != 200 {
						t.Fatalf("create: %d %s", r.Code, r.Body)
					}
					defer e.do("DELETE", jobPath(id), "", nil)
					all := make([]int, len(starts))
					for n := range all {
						all[n] = n
					}
					e.checkSegments(id, starts, c.tol, all...)
					// Restart at a far segment, then go back.
					id2 := testJobID(i + 11)
					if r := e.createJob(id2, c.req); r.Code != 200 {
						t.Fatalf("create: %d %s", r.Code, r.Body)
					}
					defer e.do("DELETE", jobPath(id2), "", nil)
					e.checkSegments(id2, starts, c.tol, len(starts)-2, 2, 1)
				})
			}
		})
	}
}
