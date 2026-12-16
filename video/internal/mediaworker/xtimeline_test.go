package mediaworker

import (
	"bytes"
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

// xPkt is one packet of init+segments as ffprobe reads it, in ms.
type xPkt struct{ dts, dur float64 }

func xPackets(t *testing.T, file string) []xPkt {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "0", "-show_entries", "packet=dts_time,duration_time", "-of", "csv=p=0", file).CombinedOutput()
	if err != nil {
		t.Fatalf("ffprobe packets: %v\n%s", err, out)
	}
	var ps []xPkt
	firstNA := false
	for i, line := range strings.Fields(string(out)) {
		f := strings.Split(line, ",")
		if len(f) < 2 {
			t.Fatalf("packet line %q", line)
		}
		d, err1 := strconv.ParseFloat(f[0], 64)
		du, err2 := strconv.ParseFloat(f[1], 64)
		if i == 0 && f[1] == "N/A" {
			// ffprobe 6.1 reports no duration for the first packet of
			// these fragmented renditions (later versions do); it lasts
			// until the next one. Any other packet without one is an
			// error.
			firstNA, du, err2 = true, 0, nil
		}
		if err1 != nil || err2 != nil {
			t.Fatalf("packet line %q", line)
		}
		ps = append(ps, xPkt{d * 1000, du * 1000})
	}
	if firstNA {
		if len(ps) < 2 {
			t.Fatalf("one packet, without a duration")
		}
		ps[0].dur = ps[1].dts - ps[0].dts
	}
	return ps
}

// xPlay concatenates init and the given segments (in order) into one file,
// the way a player sees them.
func (e *env) xPlay(id string, ns []int) (path string, ok bool) {
	e.t.Helper()
	ir := e.initSeg(id)
	if ir.Code != 200 {
		e.t.Errorf("init: %d %.200s", ir.Code, ir.Body)
		return "", false
	}
	buf := bytes.NewBuffer(append([]byte{}, ir.Body...))
	for _, n := range ns {
		r := e.segment(id, n)
		if r.Code != 200 {
			e.t.Errorf("segment %d: %d %.200s", n, r.Code, r.Body)
			return "", false
		}
		buf.Write(r.Body)
	}
	path = filepath.Join(e.t.TempDir(), "play.mp4")
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		e.t.Fatal(err)
	}
	return path, true
}

// xDecodeClean runs the file through ffmpeg to a null sink and returns
// everything it printed at error level.
func xDecodeClean(t *testing.T, path string) string {
	t.Helper()
	out, _ := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-i", path, "-f", "null", "-").CombinedOutput()
	return strings.TrimSpace(string(out))
}

// xCheckPlayback: init plus every segment, in order, decodes without a
// single error line, the packets are contiguous (no gap or overlap beyond
// gapTol ms at any join), and the total length is srcMS within durTol ms.
func (e *env) xCheckPlayback(what, id string, segs int, srcMS, durTol, gapTol float64) {
	e.t.Helper()
	all := make([]int, segs)
	for i := range all {
		all[i] = i
	}
	path, ok := e.xPlay(id, all)
	if !ok {
		return
	}
	if out := xDecodeClean(e.t, path); out != "" {
		e.t.Errorf("%s: decoding init+segments printed errors:\n%.600s", what, out)
	}
	ps := xPackets(e.t, path)
	if len(ps) == 0 {
		e.t.Errorf("%s: no packets", what)
		return
	}
	worst, at := 0.0, 0
	for i := 1; i < len(ps); i++ {
		if g := ps[i].dts - (ps[i-1].dts + ps[i-1].dur); math.Abs(g) > math.Abs(worst) {
			worst, at = g, i
		}
	}
	total := ps[len(ps)-1].dts + ps[len(ps)-1].dur - ps[0].dts
	e.t.Logf("%s: %d packets, first dts %.1f ms, total %.1f ms (source %.1f), worst join gap %.2f ms at packet %d", what, len(ps), ps[0].dts, total, srcMS, worst, at)
	if math.Abs(worst) > gapTol {
		e.t.Errorf("%s: gap/overlap of %.2f ms between packets %d and %d (tolerance %.1f)", what, worst, at-1, at, gapTol)
	}
	if math.Abs(total-srcMS) > durTol {
		e.t.Errorf("%s: concatenated length %.1f ms, source %.1f ms (tolerance %.1f)", what, total, srcMS, durTol)
	}
}

type xClip struct {
	name    string
	gen     func(e *env, rel string)
	rel     string
	targetM int64
}

func xAV(extra []string, vin, a1in, a2in []string, vcodec ...string) func(e *env, rel string) {
	return func(e *env, rel string) {
		e.t.Helper()
		args := []string{}
		args = append(args, vin...)
		args = append(args, "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=20")
		args = append(args, a1in...)
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=20")
		args = append(args, a2in...)
		args = append(args, "-f", "lavfi", "-i", "sine=frequency=660:sample_rate=48000:duration=20")
		args = append(args, "-map", "0:v", "-map", "1:a", "-map", "2:a")
		args = append(args, vcodec...)
		args = append(args, "-c:a:0", "aac", "-b:a:0", "96k", "-ac:a:0", "1", "-c:a:1", "ac3", "-b:a:1", "192k", "-ac:a:1", "6")
		args = append(args, extra...)
		e.genFile(rel, args...)
	}
}

var xh264 = []string{"-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-x264-params", "b-pyramid=0"}

// probeDurMS returns the stream's duration from ffprobe on the source.
func xStreamDurMS(t *testing.T, file string, idx int) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", strconv.Itoa(idx), "-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatal(err)
	}
	lo, hi := math.Inf(1), math.Inf(-1)
	for _, line := range strings.Fields(string(out)) {
		f := strings.Split(line, ",")
		p, e1 := strconv.ParseFloat(f[0], 64)
		d, e2 := strconv.ParseFloat(f[1], 64)
		if e1 != nil || e2 != nil {
			continue
		}
		lo, hi = math.Min(lo, p), math.Max(hi, p+d)
	}
	return (hi - lo) * 1000
}

// TestXTimelineClips: for each awkward clip, every video, audio-copy and
// converted-audio rendition has segments whose first sample sits at the
// planned start (in file order and after far seeks), and init+segments
// play back clean, contiguous and the length of the source (copy, video)
// or of the plan (converted audio, which is filled with silence).
func TestXTimelineClips(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	needEncoders(t, "libx264", "aac", "ac3", "eac3")
	clips := []xClip{
		{"mkv nonzero start 3.3s", xAV(nil, []string{"-itsoffset", "3.3"}, []string{"-itsoffset", "3.3"}, []string{"-itsoffset", "3.3"}, xh264...), "off.mkv", 6000},
		{"mkv audio starts 0.5 s late", xAV(nil, nil, []string{"-itsoffset", "0.5"}, []string{"-itsoffset", "0.5"}, xh264...), "alate.mkv", 6000},
		{"mkv video starts 0.4 s late", xAV(nil, []string{"-itsoffset", "0.4"}, nil, nil, xh264...), "vlate.mkv", 6000},
		{"mp4 29.97 fps, GOP 60", xAV(nil, nil, nil, nil, "-r", "30000/1001", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "60", "-keyint_min", "60", "-sc_threshold", "0"), "ntsc.mp4", 6000},
		{"mkv 23.976 fps, GOP 48, 2 s target", xAV(nil, nil, nil, nil, "-r", "24000/1001", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "3", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0"), "film.mkv", 2000},
		{"mkv one keyframe every 15 s (long GOPs)", xAV(nil, nil, nil, nil, "-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "360", "-keyint_min", "360", "-sc_threshold", "0"), "longgop.mkv", 6000},
		{"mp4 with edit list from B-frames, start 1 s", xAV([]string{"-movflags", "+faststart"}, []string{"-itsoffset", "1"}, []string{"-itsoffset", "1"}, []string{"-itsoffset", "1"}, xh264...), "edit.mp4", 6000},
		{"ts with unusual 7.5 s start", xAV([]string{"-output_ts_offset", "7.5"}, nil, nil, nil, xh264...), "off.ts", 6000},
	}
	e := newEnv(t, nil)
	for _, c := range clips {
		t.Run(c.name, func(t *testing.T) {
			e.t = t
			c.gen(e, c.rel)
			kf := e.keyframes(c.rel, 0)
			starts := planSegments(kf.TimesMS, c.targetM)
			t.Logf("keyframes %v duration %d plan %v", kf.TimesMS, kf.DurationMS, starts)
			if len(starts) < 2 {
				t.Fatalf("plan %v", starts)
			}
			src := filepath.Join(e.root, c.rel)
			type rend struct {
				name   string
				req    worker.HLSJobRequest
				tolMS  float64
				durTol float64
				gapTol float64
				stream int
			}
			frame := 1000.0 / 24
			rends := []rend{
				{"video", worker.HLSJobRequest{Kind: worker.HLSKindVideo, Stream: 0}, frame + 1, 2 * frame, 1.5, 0},
				{"audio-copy-aac-mono-44k", worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 1, Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}}, 1024.0/44.1 + 1, 2 * 1024.0 / 44.1, 1.5, 1},
				{"audio-copy-ac3-5.1", worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 2, Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}}, 1536.0/48 + 1, 2 * 1536.0 / 48, 1.5, 2},
				{"audio-aac-from-ac3", worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 2, Audio: &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}}, 1024.0/48 + 1, 3 * 1024.0 / 48, 1024.0/48 + 1, 2},
				{"audio-eac3-from-aac44k", worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 1, Audio: &worker.HLSAudio{Mode: worker.HLSAudioEAC3}}, 1536.0/48 + 1, 3 * 1536.0 / 48, 1536.0/48 + 1, 1},
			}
			for i, r := range rends {
				t.Run(r.name, func(t *testing.T) {
					e.t = t
					r.req.Root, r.req.Path, r.req.SegmentStartsMS = "films", c.rel, starts
					id := testJobID(i + 1)
					if cr := e.createJob(id, r.req); cr.Code != 200 {
						t.Fatalf("create: %d %s", cr.Code, cr.Body)
					}
					defer e.do("DELETE", jobPath(id), "", nil)
					all := make([]int, len(starts))
					for n := range all {
						all[n] = n
					}
					// Far seek first, then the rest in order.
					e.checkSegments(id, starts, r.tolMS, len(starts)-1)
					e.checkSegments(id, starts, r.tolMS, all...)
					want := xStreamDurMS(t, src, r.stream)
					if r.req.Audio != nil && r.req.Audio.Mode != worker.HLSAudioCopy {
						// A converted rendition is filled with silence
						// where the source has no audio: it spans the
						// plan, from 0 to the duration the playlist uses.
						want = float64(kf.DurationMS)
					}
					e.xCheckPlayback(c.name+"/"+r.name, id, len(starts), want, r.durTol, r.gapTol)
				})
			}
		})
	}
}

// TestXTimelineRandomAccessJoins: segments fetched in a scrambled order
// (several runs, each starting at a seek) still join without a gap or an
// overlap when played in order.
func TestXTimelineRandomAccessJoins(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	needEncoders(t, "libx264", "aac", "ac3", "eac3")
	e := newEnv(t, nil)
	e.t = t
	xAV(nil, nil, nil, nil, xh264...)(e, "r.mkv")
	kf := e.keyframes("r.mkv", 0)
	starts := planSegments(kf.TimesMS, 2000)
	order := []int{7, 2, 9, 3, 0, 5, 1, 8, 4, 6}
	if len(starts) < len(order) {
		t.Fatalf("plan %v", starts)
	}
	n := len(order)
	for i, r := range []worker.HLSJobRequest{
		{Kind: worker.HLSKindVideo, Stream: 0},
		{Kind: worker.HLSKindAudio, Stream: 2, Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}},
		{Kind: worker.HLSKindAudio, Stream: 2, Audio: &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}},
		{Kind: worker.HLSKindAudio, Stream: 1, Audio: &worker.HLSAudio{Mode: worker.HLSAudioEAC3}},
	} {
		r.Root, r.Path, r.SegmentStartsMS = "films", "r.mkv", starts
		id := testJobID(i + 1)
		if cr := e.createJob(id, r); cr.Code != 200 {
			t.Fatalf("create: %d %s", cr.Code, cr.Body)
		}
		kind := fmt.Sprintf("%s/%s/%d", r.Kind, func() string {
			if r.Audio != nil {
				return r.Audio.Mode
			}
			return "-"
		}(), r.Stream)
		// Fetch scrambled, keep the bodies, then assemble in order.
		bodies := map[int][]byte{}
		for _, k := range order {
			sr := e.segment(id, k)
			if sr.Code != 200 {
				t.Fatalf("%s segment %d: %d %.200s", kind, k, sr.Code, sr.Body)
			}
			bodies[k] = sr.Body
		}
		ir := e.initSeg(id)
		var buf bytes.Buffer
		buf.Write(ir.Body)
		for k := 0; k < n; k++ {
			buf.Write(bodies[k])
		}
		p := filepath.Join(t.TempDir(), "j.mp4")
		os.WriteFile(p, buf.Bytes(), 0o644)
		if out := xDecodeClean(t, p); out != "" {
			t.Errorf("%s: decoding printed errors:\n%.500s", kind, out)
		}
		ps := xPackets(t, p)
		worst, at := 0.0, 0
		for j := 1; j < len(ps); j++ {
			if g := ps[j].dts - (ps[j-1].dts + ps[j-1].dur); math.Abs(g) > math.Abs(worst) {
				worst, at = g, j
			}
		}
		tol := 1.5
		if r.Audio != nil && r.Audio.Mode != worker.HLSAudioCopy {
			tol = 1536.0/48 + 1
		}
		t.Logf("%s scrambled fetch: worst join gap %.2f ms at packet %d of %d", kind, worst, at, len(ps))
		if math.Abs(worst) > tol {
			t.Errorf("%s: join gap/overlap %.2f ms at packet %d after segments came from different runs (tolerance %.1f)", kind, worst, at, tol)
		}
		e.do("DELETE", jobPath(id), "", nil)
	}
	e.assertScratchEmpty()
}

// TestXTimelineNoCuesMKV: a Matroska file written to a pipe has no cues,
// no duration and (for a live capture) unknown seek points. Keyframes,
// plan and segments must still agree, or the worker must refuse cleanly.
func TestXTimelineNoCuesMKV(t *testing.T) {
	needEncoders(t, "libx264", "aac", "ac3")
	e := newEnv(t, nil)
	cmd := exec.Command("ffmpeg", "-nostdin", "-v", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=20",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=20",
		"-map", "0:v", "-map", "1:a", "-c:v", "libx264", "-preset", "ultrafast", "-bf", "2", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a", "aac", "-f", "matroska", "pipe:1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	e.write("live.mkv", out)
	pr := e.probe("films", "live.mkv")
	t.Logf("probe: %.220s", pr.Body)
	kf := e.keyframes("live.mkv", 0)
	t.Logf("keyframes %v duration %d", kf.TimesMS, kf.DurationMS)
	if kf.DurationMS <= 0 {
		t.Errorf("duration_ms %d for a 20 s file without a duration header: the segment plan would not know where the file ends", kf.DurationMS)
	}
	starts := planSegments(kf.TimesMS, 6000)
	for i, r := range []worker.HLSJobRequest{
		{Kind: worker.HLSKindVideo, Stream: 0},
		{Kind: worker.HLSKindAudio, Stream: 1, Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}},
	} {
		r.Root, r.Path, r.SegmentStartsMS = "films", "live.mkv", starts
		id := testJobID(i + 1)
		if cr := e.createJob(id, r); cr.Code != 200 {
			t.Fatalf("create: %d %s", cr.Code, cr.Body)
		}
		e.checkSegments(id, starts, 1024.0/48+1000.0/24, len(starts)-1, 1)
		e.do("DELETE", jobPath(id), "", nil)
	}
}

// TestXTimelineHEVCTag: a copied HEVC stream with tag_hvc1 carries the
// hvc1 sample entry (and the parameter sets in the init segment); without
// the tag ffmpeg's default is hev1.
func TestXTimelineHEVCTag(t *testing.T) {
	needEncoders(t, "libx265", "aac", "ac3")
	e := newEnv(t, nil)
	e.t = t
	xAV(nil, nil, nil, nil, "-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "keyint=48:min-keyint=48:scenecut=0:bframes=2:log-level=error")(e, "h.mkv")
	kf := e.keyframes("h.mkv", 0)
	starts := planSegments(kf.TimesMS, 6000)
	for _, tag := range []bool{true, false} {
		r := worker.HLSJobRequest{Root: "films", Path: "h.mkv", Kind: worker.HLSKindVideo, Stream: 0, TagHVC1: tag, SegmentStartsMS: starts}
		id := testJobID(1)
		if cr := e.createJob(id, r); cr.Code != 200 {
			t.Fatalf("create: %d %s", cr.Code, cr.Body)
		}
		e.checkSegments(id, starts, 1000.0/24+1, 2, len(starts)-1)
		path, ok := e.xPlay(id, []int{0, 1})
		if ok {
			out, _ := exec.Command("ffprobe", "-v", "error", "-select_streams", "0", "-show_entries", "stream=codec_tag_string", "-of", "csv=p=0", path).Output()
			got := strings.TrimSpace(string(out))
			want := "hev1"
			if tag {
				want = "hvc1"
			}
			if got != want {
				t.Errorf("tag_hvc1=%v: sample entry %q, want %q", tag, got, want)
			}
			if o := xDecodeClean(t, path); o != "" {
				t.Errorf("tag_hvc1=%v decode errors: %.300s", tag, o)
			}
		}
		e.do("DELETE", jobPath(id), "", nil)
	}
}

// TestXAudioCodecsCopy: every audio codec the contract lists as legal in
// fMP4 HLS copies into a playable init+segments (or is refused cleanly):
// mp3, flac, alac, eac3, ac3, aac.
func TestXAudioCodecsCopy(t *testing.T) {
	needEncoders(t, "libx264", "aac", "ac3", "eac3", "flac", "alac", "libmp3lame")
	e := newEnv(t, nil)
	for _, codec := range []string{"aac", "ac3", "eac3", "flac", "alac", "libmp3lame"} {
		for _, ext := range []string{"mkv", "mp4"} {
			name := codec + "." + ext
			e.t = t
			args := []string{"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=14", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=44100:duration=14",
				"-map", "0:v", "-map", "1:a", "-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0", "-c:a", codec}
			if codec == "flac" || codec == "alac" {
				args = append(args, "-strict", "-2")
			}
			if out, err := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error", "-y"}, append(args, filepath.Join(e.root, name))...)...).CombinedOutput(); err != nil {
				t.Logf("%s: cannot generate: %.100s", name, out)
				continue
			}
			kf := e.keyframes(name, 0)
			starts := planSegments(kf.TimesMS, 4000)
			id := testJobID(1)
			cr := e.createJob(id, worker.HLSJobRequest{Root: "films", Path: name, Kind: worker.HLSKindAudio, Stream: 1, Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}, SegmentStartsMS: starts})
			if cr.Code != 200 {
				t.Errorf("%s: create %d %.150s", name, cr.Code, cr.Body)
				continue
			}
			all := make([]int, len(starts))
			for i := range all {
				all[i] = i
			}
			if path, ok := e.xPlay(id, all); ok {
				if o := xDecodeClean(t, path); o != "" {
					t.Errorf("%s: decode errors: %.300s", name, o)
				}
				// The length comes from the boxes, as a player reads it:
				// ffprobe 6.1 gives FLAC samples in fragmented MP4 no
				// duration although every trun carries them.
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				first, end := isoSpan(isoSamples(t, isoTrackOf(t, b), b))
				total := end - first
				if math.Abs(total-14000) > 200 {
					t.Errorf("%s: concatenated audio is %.0f ms, source 14000", name, total)
				}
			}
			e.do("DELETE", jobPath(id), "", nil)
		}
	}
	e.assertScratchEmpty()
}
