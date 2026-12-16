package mediaworker

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Audio that does not cover the whole video. Audio jobs use the video's
// segment plan, so a planned audio segment may hold no audio at all (the
// audio ended, has not started yet, or has a gap there). Such a segment is
// still a valid fragment at its planned time: silence of the segment's
// length for a converting mode, a fragment without samples for copy. End
// of the audio stream is not a failure, and the job keeps serving.
//
// AVFoundation refuses a rendition with fragments without samples (see
// hls_audio_avf_test.go), so a copy job whose first or last planned
// segment would hold no audio is refused at create (unsupported: the
// server should convert that rendition instead). A gap inside the audio is
// not seen at create and is served as fragments without samples.

// gapClip is a 30 s H.264 clip (keyframe every 2 s, planned at 6 s:
// segments start at 0, 6, 12, 18, 24) whose one AAC track covers only part
// of it.
type gapClip struct {
	name string
	// args are the ffmpeg arguments after the video input.
	args []string
	// empty lists the segments without any audio; partial those with
	// some.
	empty []int
	// audioMS is where the audio really is: [from, to) spans.
	audioMS [][2]float64
}

var gapClips = []gapClip{
	{
		name:    "short.mkv", // audio ends at 8 s
		args:    []string{"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8"},
		empty:   []int{2, 3, 4},
		audioMS: [][2]float64{{0, 8000}},
	},
	{
		name:    "late.mkv", // audio starts at 14 s
		args:    []string{"-itsoffset", "14", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=16"},
		empty:   []int{0, 1},
		audioMS: [][2]float64{{14000, 30000}},
	},
	{
		name:    "late.mp4", // the same with an MP4 edit list
		args:    []string{"-itsoffset", "14", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=16"},
		empty:   []int{0, 1},
		audioMS: [][2]float64{{14000, 30000}},
	},
	{
		name: "gap.mkv", // audio 0-7 s, then 19-30 s
		args: []string{"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=18",
			"-af", "asetpts='if(gte(T,7),PTS+12/TB,PTS)'"},
		empty:   []int{2},
		audioMS: [][2]float64{{0, 7000}, {19000, 30000}},
	},
	avfGapClip,
}

// emptyEdge reports whether the first or the last of segs segments has no
// audio.
func (c gapClip) emptyEdge(segs int) bool {
	return slices.Contains(c.empty, 0) || slices.Contains(c.empty, segs-1)
}

func (e *env) genGapClip(c gapClip) {
	e.t.Helper()
	args := []string{"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=30"}
	args = append(args, c.args...)
	args = append(args, "-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "96k")
	e.genFile(c.name, args...)
}

// isoFragment reads the decode time (tfdt) of seg's first fragment and
// every sample, in ms. Unlike isoSamples it accepts a fragment without
// samples.
func isoFragment(t *testing.T, tr isoTrack, seg []byte) (tfdtMS float64, samples []isoSample) {
	t.Helper()
	moof := isoFind(seg, "moof")
	if moof == nil {
		t.Fatal("media segment has no moof")
	}
	tfdt := isoFind(moof, "traf", "tfdt")
	var dt int64
	switch {
	case len(tfdt) >= 12 && tfdt[0] == 1:
		dt = int64(binary.BigEndian.Uint64(tfdt[4:]))
	case len(tfdt) >= 8:
		dt = int64(binary.BigEndian.Uint32(tfdt[4:]))
	default:
		t.Fatal("fragment without tfdt")
	}
	tfdtMS = float64(dt-tr.editStart) * 1000 / float64(tr.timescale)
	trun := isoFind(moof, "traf", "trun")
	if len(trun) < 8 {
		t.Fatal("fragment without trun")
	}
	if binary.BigEndian.Uint32(trun[4:]) == 0 {
		return tfdtMS, nil
	}
	return tfdtMS, isoSamples(t, tr, seg)
}

// gapModes are the audio modes under test, with the duration of one audio
// frame (the tolerance of a cut) in ms.
var gapModes = []struct {
	mode    string
	frameMS float64
}{
	{worker.HLSAudioCopy, 1024.0 / 48},
	{worker.HLSAudioAAC, 1024.0 / 48},
	{worker.HLSAudioEAC3, 1536.0 / 48},
	{worker.HLSAudioFLAC, 4608.0 / 48},
}

func TestHLSAudioNotCoveringTheVideo(t *testing.T) {
	needEncoders(t, "libx264", "aac", "eac3", "flac")
	e := newEnv(t, nil)
	for ci, c := range gapClips {
		t.Run(c.name, func(t *testing.T) {
			e.t = t
			e.genGapClip(c)
			kf := e.keyframes(c.name, 0)
			starts := planSegments(kf.TimesMS, 6000)
			if len(starts) != 5 {
				t.Fatalf("plan %v, want 5 segments of 6 s", starts)
			}
			for mi, m := range gapModes {
				t.Run(m.mode, func(t *testing.T) {
					e.t = t
					req := worker.HLSJobRequest{Root: "films", Path: c.name, Kind: worker.HLSKindAudio, Stream: 1,
						Audio: &worker.HLSAudio{Mode: m.mode}, SegmentStartsMS: starts}
					if m.mode == worker.HLSAudioCopy && c.emptyEdge(len(starts)) {
						wantCode(t, "copy create with a segment without audio at an end",
							e.createJob(testJobID(100*ci+10*mi+9), req), 422, worker.CodeUnsupported)
						return
					}
					orders := [][]int{{0, 1, 2, 3, 4}, {4, 2, 3, 0, 1}, {3, 1}}
					for oi, order := range orders {
						id := testJobID(100*ci + 10*mi + oi + 1)
						if r := e.createJob(id, req); r.Code != 200 {
							t.Fatalf("create: %d %s", r.Code, r.Body)
						}
						defer e.do("DELETE", jobPath(id), "", nil)
						e.checkGapSegments(id, c, m.mode, m.frameMS, starts, kf.DurationMS, order)
						// The job survived the end of the audio: asking again
						// is served, not job_not_found.
						for _, n := range []int{len(starts) - 1, 0} {
							if r := e.segment(id, n); r.Code != 200 {
								t.Errorf("order %v: segment %d asked again: %d %s", order, n, r.Code, r.Body)
							}
						}
					}
				})
			}
		})
	}
}

// checkGapSegments fetches the segments of job id in order and checks each
// against the plan.
func (e *env) checkGapSegments(id string, c gapClip, mode string, frameMS float64, starts []int64, durMS int64, order []int) {
	t := e.t
	t.Helper()
	ir := e.initSeg(id)
	if ir.Code != 200 {
		t.Fatalf("order %v: init: %d %s", order, ir.Code, ir.Body)
	}
	tr := isoTrackOf(t, ir.Body)
	empty := map[int]bool{}
	for _, n := range c.empty {
		empty[n] = true
	}
	for _, n := range order {
		r := e.segment(id, n)
		if r.Code != 200 {
			t.Errorf("order %v: segment %d: %d %s", order, n, r.Code, r.Body)
			continue
		}
		begin, end := float64(starts[n]), float64(durMS)
		if n+1 < len(starts) {
			end = float64(starts[n+1])
		}
		tfdt, ss := isoFragment(t, tr, r.Body)
		what := fmt.Sprintf("order %v: segment %d [%g, %g)", order, n, begin, end)
		if mode != worker.HLSAudioCopy {
			// Converted: continuous, silence where the source has none.
			if len(ss) == 0 {
				t.Errorf("%s: no samples", what)
				continue
			}
			first, last := isoSpan(ss)
			if n > 0 && math.Abs(first-begin) > frameMS {
				t.Errorf("%s: starts at %.3f", what, first)
			}
			if n == 0 && (first < 0 || first > frameMS) {
				t.Errorf("%s: starts at %.3f", what, first)
			}
			if last < end-frameMS || (n+1 < len(starts) && last > end+frameMS) {
				t.Errorf("%s: ends at %.3f", what, last)
			}
			for i := 1; i < len(ss); i++ {
				if gap := ss[i].pts - (ss[i-1].pts + ss[i-1].dur); math.Abs(gap) > 0.5 {
					t.Errorf("%s: %.3f ms gap at %.3f", what, gap, ss[i].pts)
					break
				}
			}
			continue
		}
		// Copied: no audio is a fragment without samples at the planned
		// time; some audio starts where the source's does.
		if empty[n] {
			if len(ss) != 0 {
				t.Errorf("%s: %d samples in a segment without audio", what, len(ss))
			}
			if math.Abs(tfdt-begin) > 0.5 {
				t.Errorf("%s: empty fragment at %.3f", what, tfdt)
			}
			continue
		}
		if len(ss) == 0 {
			t.Errorf("%s: no samples", what)
			continue
		}
		first, last := isoSpan(ss)
		wantFirst := begin
		for _, a := range c.audioMS {
			if a[0] > begin && a[0] < end {
				wantFirst = a[0] // the audio (re)starts inside the segment
			}
		}
		// Where the audio (re)starts the source itself may begin a
		// frame early (AAC priming in an MP4 edit list).
		if n > 0 && math.Abs(first-wantFirst) > 2*frameMS {
			t.Errorf("%s: starts at %.3f, want %.3f", what, first, wantFirst)
		}
		if last > end+frameMS {
			t.Errorf("%s: ends at %.3f", what, last)
		}
	}
}

// TestHLSAudioGapFixtures checks the fixtures themselves, so that a change
// in ffmpeg's lavfi or muxers cannot make the test above pass vacuously.
func TestHLSAudioGapFixtures(t *testing.T) {
	needEncoders(t, "libx264", "aac")
	e := newEnv(t, nil)
	for _, c := range gapClips {
		e.genGapClip(c)
		p := filepath.Join(e.root, c.name)
		if _, err := os.Stat(p); err != nil {
			t.Fatal(err)
		}
		out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "1", "-show_entries", "packet=pts_time,duration_time",
			"-of", "csv=p=0", p).Output()
		if err != nil {
			t.Fatalf("ffprobe: %v", err)
		}
		// The spans of audio, split where packets are more than 100 ms
		// apart.
		var spans [][2]float64
		for _, line := range strings.Fields(string(out)) {
			f := strings.Split(line, ",")
			pts, err1 := strconv.ParseFloat(f[0], 64)
			dur, err2 := strconv.ParseFloat(f[len(f)-1], 64)
			if f[len(f)-1] == "N/A" {
				// ffprobe 6.1 gives some Matroska blocks no duration;
				// the fixtures' audio is AAC at 48 kHz.
				dur, err2 = float64(audioEncoders["aac"].frame)/hlsAudioRate, nil
			}
			if err1 != nil || err2 != nil {
				t.Fatalf("packet line %q", line)
			}
			pts, dur = pts*1000, dur*1000
			if n := len(spans); n > 0 && pts-spans[n-1][1] < 100 {
				spans[n-1][1] = pts + dur
			} else {
				spans = append(spans, [2]float64{pts, pts + dur})
			}
		}
		if len(spans) != len(c.audioMS) {
			t.Errorf("%s: audio spans %v, want %v", c.name, spans, c.audioMS)
			continue
		}
		for i, s := range spans {
			if math.Abs(s[0]-c.audioMS[i][0]) > 50 || math.Abs(s[1]-c.audioMS[i][1]) > 50 {
				t.Errorf("%s: audio spans %v, want %v", c.name, spans, c.audioMS)
			}
		}
		// The probe places both streams on the file's timeline where the
		// packets are, so playback can see uncovered video up front.
		r := e.probe("films", c.name)
		if r.Code != 200 {
			t.Fatalf("%s: probe: %d %s", c.name, r.Code, r.Body)
		}
		var pr worker.ProbeResult
		if err := json.Unmarshal(r.Body, &pr); err != nil {
			t.Fatal(err)
		}
		v, a := pr.Video[0], pr.Audio[0]
		if v.StartMS == nil || *v.StartMS != 0 || math.Abs(float64(v.DurationMS)-30000) > 50 {
			t.Errorf("%s: video timing %s %d, want 0 and 30000", c.name, fmtStart(v.StartMS), v.DurationMS)
		}
		first, last := c.audioMS[0][0], c.audioMS[len(c.audioMS)-1][1]
		if a.StartMS == nil || math.Abs(float64(*a.StartMS)-first) > 50 || math.Abs(float64(*a.StartMS+a.DurationMS)-last) > 50 {
			t.Errorf("%s: audio timing %s %d, want %g to %g", c.name, fmtStart(a.StartMS), a.DurationMS, first, last)
		}
	}
}

// fmtStart prints an optional start time.
func fmtStart(ms *int64) string {
	if ms == nil {
		return "none"
	}
	return strconv.FormatInt(*ms, 10)
}

func TestParseClockUS(t *testing.T) {
	for in, want := range map[string]int64{
		"00:00:24.023000000": 24_023_000,
		"01:02:03.5":         3_723_500_000,
		"00:00:00.000001":    1,
	} {
		if got, ok := parseClockUS(in); !ok || got != want {
			t.Errorf("parseClockUS(%q) = %d, %v; want %d", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "24.0", "00:00:00.000", "00:61:00.0", "00:00:60.0", "-1:00:00.0", "00:00:NaN", "a:b:c", "1001:00:00.0"} {
		if got, ok := parseClockUS(in); ok {
			t.Errorf("parseClockUS(%q) = %d, accepted", in, got)
		}
	}
}
