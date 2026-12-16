package mediaworker

import (
	"bytes"
	"fmt"
	"math"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// x3Clip is a generated source for the extra transcoding checks.
type x3Clip struct {
	name string
	args []string // ffmpeg arguments before the output path
	// w and h are the requested output; maxFrameMS the longest source frame
	// gap (x3Run takes the file's own when it is longer).
	w, h       int
	maxFrameMS float64
	deint      bool
	// zeroStart: the video's first frame is known to be at 0, whatever the
	// probe says.
	zeroStart bool
}

// x3Lavfi is a testsrc2 picture of secs seconds at size and rate.
func x3Lavfi(size, rate, secs string) []string {
	return []string{"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=" + rate + ":duration=" + secs}
}

// x3Run creates a job for the clip with step-sized segments, fetches the
// segments in order and holds the output to the contract of
// worker.HLSJobRequest.Video.
func x3Run(t *testing.T, e *env, id int, c x3Clip, step int64, order []int) tcFetched {
	t.Helper()
	e.t = t
	file := e.genFile(c.name, c.args...)
	p := e.probeResult(c.name)
	if len(p.Video) == 0 {
		t.Fatal("no video stream")
	}
	v := p.Video[0]
	if _, ok := e.srv.decoders[v.Codec]; !ok {
		t.Skipf("ffmpeg cannot decode %s", v.Codec)
	}
	start := int64(0)
	if v.StartMS != nil {
		start = *v.StartMS
	}
	end := p.DurationMS
	if v.StartMS != nil && v.DurationMS > 0 && start+v.DurationMS <= p.DurationMS {
		end = start + v.DurationMS
	}
	if c.zeroStart {
		start, end = 0, p.DurationMS
	}
	starts := uniformPlan(end, step)
	req := transcodeRequest(c.name, starts, c.w, c.h, 400_000, c.deint)
	f := e.fetchTranscode(testJobID(id), req, order)
	// A source may leave out frames (libtheora drops unchanged ones), so
	// the longest frame gap is at least what the file itself has.
	gap := math.Max(c.maxFrameMS, sourceMaxFrameGapMS(t, file))
	src := tcSource{width: c.w, height: c.h, maxFrameMS: gap, videoStartMS: float64(start)}
	checkTranscodeOutput(t, f, starts, src, sourceFrames(t, file))
	return f
}

// TestX3Rotation: a source with a display rotation comes out upright at the
// requested (turned) size, and the output carries no display matrix.
func TestX3Rotation(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	for _, rot := range []int{90, 180, 270} {
		t.Run(fmt.Sprint(rot), func(t *testing.T) {
			e.t = t
			base := fmt.Sprintf("rot%d-base.mp4", rot)
			name := fmt.Sprintf("rot%d.mp4", rot)
			e.genFile(base, append(x3Lavfi("160x90", "25", "14"), "-c:v", "libx264", "-preset", "ultrafast")...)
			// A display matrix is written when remuxing with the input
			// option.
			e.genFile(name, "-display_rotation", fmt.Sprint(rot), "-i", e.root+"/"+base, "-c", "copy")
			p := e.probeResult(name)
			if p.Video[0].Rotation != rot && p.Video[0].Rotation != (360-rot)%360 {
				t.Skipf("fixture rotation probes as %d", p.Video[0].Rotation)
			}
			w, h := 160, 90
			if p.Video[0].Rotation == 90 || p.Video[0].Rotation == 270 {
				w, h = 90, 160
			}
			end := *p.Video[0].StartMS + p.Video[0].DurationMS
			starts := uniformPlan(end, 6000)
			req := transcodeRequest(name, starts, w, h, 400_000, false)
			f := e.fetchTranscode(testJobID(300+rot), req, []int{1, 0})
			if tkhd := isoFind(f.init, "moov", "trak", "tkhd"); len(tkhd) >= 48 {
				// The matrix is nine 32-bit values, the last at offset
				// 36+... of a version 0 box; compare against identity.
				off := 4 + 4 + 4 + 4 + 4 + 4 + 8 + 2 + 2 + 2 + 2
				ident := []byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0}
				if tkhd[0] == 0 && len(tkhd) >= off+36 && !bytes.Equal(tkhd[off:off+36], ident) {
					t.Errorf("rotated source: the output init carries a display matrix %x", tkhd[off:off+36])
				}
			}
			out := mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height:stream_side_data=rotation", "-of", "csv=p=0",
				writeX3Rendition(t, f))
			if strings.Contains(string(out), "rotation") || strings.Count(string(out), "-") > 0 {
				t.Errorf("output still says it is rotated: %q", out)
			}
			if !strings.HasPrefix(strings.TrimSpace(string(out)), fmt.Sprintf("%d,%d", w, h)) {
				t.Errorf("output size %q, want %dx%d", out, w, h)
			}
		})
	}
}

func writeX3Rendition(t *testing.T, f tcFetched) string {
	t.Helper()
	file := t.TempDir() + "/r.mp4"
	var b bytes.Buffer
	b.Write(f.init)
	for _, s := range f.segs {
		b.Write(s)
	}
	if err := os.WriteFile(file, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

// TestX3Anamorphic: non-square source pixels come out square at the
// requested display size.
func TestX3Anamorphic(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	c := x3Clip{
		name: "sar.mp4", w: 320, h: 90, maxFrameMS: 40,
		args: append(x3Lavfi("160x90", "25", "14"), "-vf", "setsar=2/1", "-c:v", "libx264", "-preset", "ultrafast"),
	}
	e.genFile(c.name, c.args...)
	p := e.probeResult(c.name)
	if p.Video[0].DisplayAspect == "" {
		t.Skip("fixture has no display aspect ratio")
	}
	x3Run(t, e, 310, c, 6000, []int{2, 0})
}

// TestX3LowFrameRates: one frame every second or four; an IDR is still at
// every segment and the frames join (the first frame at or after a planned
// start is up to a whole source frame late).
func TestX3LowFrameRates(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	for i, rate := range []string{"1", "1/4"} {
		t.Run(strings.ReplaceAll(rate, "/", "_"), func(t *testing.T) {
			gap := 1000.0
			if rate == "1/4" {
				gap = 4000
			}
			c := x3Clip{
				name: "low" + strings.ReplaceAll(rate, "/", "_") + ".mkv", w: 64, h: 36, maxFrameMS: gap, zeroStart: true,
				args: append(x3Lavfi("64x36", rate, "40"), "-c:v", "libx264", "-preset", "ultrafast"),
			}
			x3Run(t, e, 320+i, c, 6000, []int{3, 0, 5})
		})
	}
}

// TestX3ProbeStartOfSparseVideo: a video of one frame every four seconds
// that starts at 0 is probed as starting at 0 (the plan's end and the
// audio coverage decision are computed from the stream's start).
func TestX3ProbeStartOfSparseVideo(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	e.genFile("sparse.mkv", append(x3Lavfi("64x36", "1/4", "40"), "-c:v", "libx264", "-preset", "ultrafast")...)
	p := e.probeResult("sparse.mkv")
	if st := p.Video[0].StartMS; st == nil || *st != 0 {
		t.Errorf("video start_ms is %s, the first frame is at 0 (container %d ms, video %d ms)", fmtStart(st), p.DurationMS, p.Video[0].DurationMS)
	}
}

// TestX3Tiny: tiny pictures and short files.
func TestX3Tiny(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	for i, c := range []x3Clip{
		{name: "t16.mkv", w: 16, h: 16, maxFrameMS: 100, args: append(x3Lavfi("16x16", "10", "3"), "-c:v", "libx264")},
		{name: "t2.mkv", w: 2, h: 2, maxFrameMS: 100, args: append(x3Lavfi("16x16", "10", "3"), "-c:v", "libx264")},
		{name: "t2to64.mkv", w: 64, h: 64, maxFrameMS: 100, args: append(x3Lavfi("16x16", "10", "3"), "-c:v", "libx264")},
		{name: "oneframe.mkv", w: 64, h: 36, maxFrameMS: 1000, args: append(x3Lavfi("64x36", "10", "3"), "-frames:v", "1", "-c:v", "libx264")},
	} {
		t.Run(c.name, func(t *testing.T) {
			x3Run(t, e, 330+i, c, 6000, nil)
		})
	}
}

// TestX3Durations: videos around the segment boundaries (the plan folds a
// tail under a second into the segment before it).
func TestX3Durations(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	for i, d := range []string{"5", "6", "6.5", "7", "6.9", "12", "12.9", "13"} {
		t.Run(d, func(t *testing.T) {
			c := x3Clip{
				name: "d" + d + ".mkv", w: 64, h: 36, maxFrameMS: 100,
				args: append(x3Lavfi("64x36", "10", d), "-c:v", "libx264", "-preset", "ultrafast"),
			}
			x3Run(t, e, 340+i, c, 6000, nil)
		})
	}
}

// TestX3LongGOP: a source whose only keyframe is its first frame, and one
// with open GOPs, still gives runs that begin at any segment an IDR at its
// planned start.
func TestX3LongGOP(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	for i, c := range []x3Clip{
		{name: "onekey.mkv", w: 64, h: 36, maxFrameMS: 100,
			args: append(x3Lavfi("64x36", "10", "30"), "-c:v", "libx264", "-preset", "ultrafast", "-g", "100000", "-sc_threshold", "0")},
		{name: "opengop.mkv", w: 64, h: 36, maxFrameMS: 100,
			args: append(x3Lavfi("64x36", "10", "30"), "-c:v", "libx264", "-preset", "veryfast", "-bf", "4", "-g", "30", "-x264-params", "open-gop=1:scenecut=0")},
		{name: "keyat6s.mkv", w: 64, h: 36, maxFrameMS: 100,
			args: append(x3Lavfi("64x36", "10", "30"), "-c:v", "libx264", "-preset", "ultrafast", "-g", "60", "-sc_threshold", "0")},
	} {
		t.Run(c.name, func(t *testing.T) {
			x3Run(t, e, 360+i, c, 6000, []int{4, 2, 3, 0, 1})
		})
	}
}

// TestX3ShuffledRuns: segments requested in a scrambled order (every
// request a far seek or a restart) still join, and two jobs of one request
// write the same init.
func TestX3ShuffledRuns(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	c := x3Clip{name: "shuf.mkv", w: 64, h: 36, maxFrameMS: 100,
		args: append(x3Lavfi("64x36", "25", "40"), "-c:v", "libx264", "-preset", "veryfast", "-bf", "3")}
	a := x3Run(t, e, 370, c, 6000, []int{6, 1, 5, 2, 4, 0, 3})
	b := x3Run(t, e, 371, c, 6000, []int{0, 3, 1, 2, 6, 5, 4})
	if !bytes.Equal(a.init, b.init) {
		t.Error("init segments differ between two jobs of one request")
	}
	// The same bytes? Segments of different runs need not be identical
	// byte for byte (x264 threads), but the sample counts must be.
	for i := range a.segs {
		sa, sb := isoSamples(t, isoTrackOf(t, a.init), a.segs[i]), isoSamples(t, isoTrackOf(t, b.init), b.segs[i])
		if len(sa) != len(sb) {
			t.Errorf("segment %d holds %d frames in one job and %d in the other", i, len(sa), len(sb))
		}
	}
}

// TestX3RunsAreIndependentOfRequestOrder: the same segment fetched twice
// (once from a run that began there, once after seeking away and back) has
// the same frame count and the same first presentation time.
func TestX3RepeatedSegment(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	c := x3Clip{name: "rep.mkv", w: 64, h: 36, maxFrameMS: 100,
		args: append(x3Lavfi("64x36", "10", "40"), "-c:v", "libx264", "-preset", "ultrafast")}
	f := x3Run(t, e, 380, c, 6000, []int{5, 1, 4, 1})
	tr := isoTrackOf(t, f.init)
	again := e.segment(testJobID(380), 1)
	if again.Code != 200 {
		t.Fatalf("second fetch: %d %.200s", again.Code, again.Body)
	}
	s1, s2 := isoSamples(t, tr, f.segs[1]), isoSamples(t, tr, again.Body)
	if len(s1) != len(s2) || s1[0].pts != s2[0].pts {
		t.Errorf("segment 1 changed between fetches: %d frames from %.2f, then %d from %.2f", len(s1), s1[0].pts, len(s2), s2[0].pts)
	}
}

// TestX3BusyConcurrent hammers a worker with a transcode cap of one: every
// answer is a segment or the busy answer, a segment is always the one asked
// for, and no slot is leaked.
func TestX3BusyConcurrent(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, func(c *Config) { c.MaxTranscodes = 1 })
	e.genFile("busy.mkv", append(x3Lavfi("64x36", "10", "60"), "-c:v", "libx264", "-preset", "ultrafast")...)
	starts := uniformPlan(60_000, 6000)
	group := "99999999-9999-4999-8999-999999999999"
	var ids []string
	for i := range 3 {
		id := testJobID(400 + i)
		ids = append(ids, id)
		req := transcodeRequest("busy.mkv", starts, 64, 36, 100_000+i*50_000, false)
		if i == 2 {
			req.Group = "88888888-8888-4888-8888-888888888888"
		} else {
			req.Group = group
		}
		if r := e.createJob(id, req); r.Code != 200 {
			t.Fatalf("create %d: %d %s", i, r.Code, r.Body)
		}
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	var bad []string
	for g := range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := range 6 {
				id := ids[(g+k)%3]
				n := (g*3 + k*2) % len(starts)
				r := e.segment(id, n)
				switch r.Code {
				case 200:
					init := e.initSeg(id)
					if init.Code != 200 && init.Code != 503 {
						mu.Lock()
						bad = append(bad, fmt.Sprintf("init: %d %.100s", init.Code, init.Body))
						mu.Unlock()
					}
				case 503:
					if r.errCode() != worker.CodeBusy {
						mu.Lock()
						bad = append(bad, fmt.Sprintf("503 with code %q: %.100s", r.errCode(), r.Body))
						mu.Unlock()
					}
				default:
					mu.Lock()
					bad = append(bad, fmt.Sprintf("segment %d of %s: %d %.100s", n, id, r.Code, r.Body))
					mu.Unlock()
				}
			}
		}()
	}
	wg.Wait()
	for _, b := range bad {
		t.Error(b)
	}
	for _, id := range ids {
		e.do("DELETE", jobPath(id), "", nil)
	}
	eventually(t, 10*time.Second, "every transcode slot released", func() bool { return e.srv.hls.transcodes.Load() == 0 })
}

// TestX3NoFFmpegLeftBehind: after the jobs are deleted no ffmpeg of this
// test's scratch directory is left.
func TestX3NoFFmpegLeftBehind(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	e.genFile("left.mkv", append(x3Lavfi("64x36", "10", "60"), "-c:v", "libx264", "-preset", "ultrafast")...)
	starts := uniformPlan(60_000, 6000)
	id := testJobID(410)
	if r := e.createJob(id, transcodeRequest("left.mkv", starts, 64, 36, 100_000, false)); r.Code != 200 {
		t.Fatal(r.Code)
	}
	if r := e.segment(id, 3); r.Code != 200 {
		t.Fatal(r.Code)
	}
	e.do("DELETE", jobPath(id), "", nil)
	eventually(t, 10*time.Second, "no ffmpeg left under the scratch directory", func() bool {
		out, _ := exec.Command("pgrep", "-f", e.scratch).Output()
		return len(bytes.TrimSpace(out)) == 0
	})
	if n := e.srv.hls.transcodes.Load(); n != 0 {
		t.Errorf("%d transcode slots held after the delete", n)
	}
}

// TestX3ParallelSegmentsOneJob: a player that seeks fires requests for
// far-apart segments of one job at once; every one is answered with its own
// segment, none is refused busy (the job's own earlier run is the slot it
// takes), and the runs' output still joins.
func TestX3ParallelSegmentsOneJob(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, func(c *Config) { c.MaxTranscodes = 1 })
	c := x3Clip{name: "par.mkv", w: 64, h: 36, maxFrameMS: 100,
		args: append(x3Lavfi("64x36", "10", "60"), "-c:v", "libx264", "-preset", "ultrafast")}
	e.genFile(c.name, c.args...)
	starts := uniformPlan(60_000, 6000)
	id := testJobID(420)
	if r := e.createJob(id, transcodeRequest(c.name, starts, 64, 36, 100_000, false)); r.Code != 200 {
		t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	order := []int{9, 0, 5, 7, 2, 4, 8, 1, 6, 3}
	segs := make([][]byte, len(starts))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, n := range order {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var r resp
			for try := 0; try < 40; try++ {
				r = e.segment(id, n)
				if r.Code != 503 {
					break
				}
				mu.Lock()
				t.Errorf("segment %d: refused busy (%s) though only its own job transcodes", n, r.errCode())
				mu.Unlock()
				time.Sleep(100 * time.Millisecond)
			}
			if r.Code != 200 {
				mu.Lock()
				t.Errorf("segment %d: %d %.100s", n, r.Code, r.Body)
				mu.Unlock()
				return
			}
			mu.Lock()
			segs[n] = r.Body
			mu.Unlock()
		}()
	}
	wg.Wait()
	ini := e.initSeg(id)
	if ini.Code != 200 {
		t.Fatalf("init: %d", ini.Code)
	}
	for _, s := range segs {
		if s == nil {
			return
		}
	}
	checkTranscodeOutput(t, tcFetched{init: ini.Body, segs: segs}, starts, tcSource{width: 64, height: 36, maxFrameMS: 100}, sourceFrames(t, e.root+"/"+c.name))
}

// TestX3DecoderTableCoversTheBrief: the worker decodes every codec
// cuemarkd's decision may plan a transcode for (when this ffmpeg has the
// decoder at all), and no other.
func TestX3DecoderTableCoversTheBrief(t *testing.T) {
	needTools(t)
	want := []string{"h264", "hevc", "av1", "vp9", "vp8", "mpeg2video", "mpeg1video", "mpeg4", "msmpeg4v3", "vc1", "wmv3", "theora", "prores"}
	var got []string
	for c := range transcodeDecoders {
		got = append(got, c)
	}
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Errorf("the worker's codecs %v, cuemarkd plans transcodes for %v", got, want)
	}
}

// TestX3EveryDecodableCodec transcodes a short clip of each codec this
// ffmpeg can encode and the worker decodes, holding the output to the
// contract.
func TestX3EveryDecodableCodec(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	enc := encoderList(t)
	for i, c := range []struct {
		codec string
		enc   string
		args  []string
		ext   string
	}{
		{"mpeg4", "mpeg4", []string{"-c:v", "mpeg4", "-bf", "2"}, "mkv"},
		{"msmpeg4v3", "msmpeg4", []string{"-c:v", "msmpeg4"}, "avi"},
		{"mpeg1video", "mpeg1video", []string{"-c:v", "mpeg1video"}, "mkv"},
		{"mpeg2video", "mpeg2video", []string{"-c:v", "mpeg2video", "-bf", "2"}, "mkv"},
		{"vp8", "libvpx", []string{"-c:v", "libvpx", "-deadline", "realtime", "-cpu-used", "8", "-b:v", "200k"}, "webm"},
		{"theora", "libtheora", []string{"-c:v", "libtheora"}, "ogv"},
		{"prores", "prores_ks", []string{"-c:v", "prores_ks", "-profile:v", "0"}, "mov"},
		{"prores", "prores", []string{"-c:v", "prores"}, "mov"},
		{"h264-hi10", "libx264", []string{"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p10le"}, "mkv"},
		{"h264-444", "libx264", []string{"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv444p"}, "mkv"},
		{"h264-422-10", "libx264", []string{"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv422p10le"}, "mkv"},
	} {
		t.Run(c.codec+"/"+c.enc, func(t *testing.T) {
			if !enc[c.enc] {
				t.Skipf("ffmpeg lacks the %s encoder", c.enc)
			}
			name := fmt.Sprintf("codec%d.%s", i, c.ext)
			clip := x3Clip{name: name, w: 64, h: 48, maxFrameMS: 80,
				args: append(append(x3Lavfi("64x48", "25", "20"), c.args...), "-an")}
			x3Run(t, e, 430+i, clip, 6000, []int{2, 0})
		})
	}
}

// TestX3FullRangeSource: a full-range (yuvj) source comes out limited range
// and flagged so, with the matrix players assume for its size: white is at
// 235, not 255.
func TestX3FullRangeSource(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
	name := "fullrange.mkv"
	e.genFile(name, "-f", "lavfi", "-i", "color=c=white:s=64x36:r=10:d=7", "-pix_fmt", "yuvj420p", "-c:v", "libx264", "-preset", "ultrafast")
	p := e.probeResult(name)
	if p.Video[0].PixFmt != "yuvj420p" {
		t.Skipf("fixture is %s", p.Video[0].PixFmt)
	}
	starts := uniformPlan(p.DurationMS, 6000)
	f := e.fetchTranscode(testJobID(390), transcodeRequest(name, starts, 64, 36, 400_000, false), []int{0})
	file := writeX3Rendition(t, f)
	out := strings.TrimSpace(string(mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "stream=pix_fmt,color_range,color_space", "-of", "csv=p=0", file)))
	if out != "yuv420p,tv,smpte170m" {
		t.Errorf("output stream is %q, want yuv420p,tv,smpte170m", out)
	}
	y := mustOutput(t, "ffmpeg", "-v", "error", "-i", file, "-frames:v", "1", "-vf", "extractplanes=y", "-f", "rawvideo", "-pix_fmt", "gray", "pipe:1")
	if len(y) == 0 {
		t.Fatal("no frame")
	}
	hi := slices.Max(y)
	if hi < 230 || hi > 240 {
		t.Errorf("white is at luma %d, want about 235 (limited range)", hi)
	}
}
