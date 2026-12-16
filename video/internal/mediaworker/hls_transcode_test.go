package mediaworker

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Transcoding video jobs against real sources. What each source is held to
// is the contract of worker.HLSJobRequest.Video, read from the boxes (as a
// player reads them; ffprobe 6.1 misreads negative composition offsets):
//
//   - every segment's first sample is an IDR frame presented at or after
//     its planned start and less than one source frame after it, whichever
//     segment the run that produced it started at (segments are fetched so
//     that runs start at a middle segment, at the last and at the first);
//   - consecutive segments join without overlap and without a gap beyond a
//     frame, across runs, and together hold every source frame exactly
//     once;
//   - init segments are byte-identical across runs (the worker fails a job
//     whose runs disagree) and across jobs;
//   - segment 0 starts where the video starts on the protocol timeline
//     (the file's start at 0, whatever the container's own start);
//   - the output decodes without an error as H.264 High, yuv420p, at the
//     requested size, square pixels, progressive.

// tcSource is a generated source clip.
type tcSource struct {
	name     string
	encoders []string
	args     []string // ffmpeg arguments before the output path
	// width and height are the requested output; deint asks for
	// deinterlacing.
	width, height int
	deint         bool
	// maxFrameMS is the longest gap between two source frames, and
	// minFrameMS (when set) the shortest: what the fixture is meant to be,
	// checked against the generated file.
	maxFrameMS, minFrameMS float64
	// videoStartMS is about where the video starts on the protocol
	// timeline (the probe says exactly).
	videoStartMS float64
}

const tcSecs = "30"

// lavfiVideo is a 30 s test picture at size and rate; lavfiAudio a tone.
func lavfiVideo(size, rate string) []string {
	return []string{"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=" + rate + ":duration=" + tcSecs}
}

var lavfiAudio = []string{"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=" + tcSecs}

func tcSources() []tcSource {
	av := func(v []string, rest ...string) []string {
		return append(append(append(append([]string{}, v...), lavfiAudio...), "-map", "0:v", "-map", "1:a"), rest...)
	}
	return []tcSource{
		{
			// B-frames with pyramid, NTSC film rate, the file starting at
			// 1.5 s (Matroska, AAC priming).
			name: "h264.mkv", encoders: []string{"libx264", "aac"},
			args: av(lavfiVideo("320x180", "24000/1001"), "-c:v", "libx264", "-preset", "veryfast", "-bf", "3",
				"-c:a", "aac", "-output_ts_offset", "1.5"),
			width: 256, height: 144, maxFrameMS: 1001.0 / 24,
		},
		{
			name: "hevc.mp4", encoders: []string{"libx265", "aac"},
			args: av(lavfiVideo("320x180", "25"), "-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=error",
				"-tag:v", "hvc1", "-c:a", "aac"),
			width: 320, height: 180, maxFrameMS: 40,
		},
		{
			// 10-bit SDR HEVC, downscaled.
			name: "hevc10.mkv", encoders: []string{"libx265", "aac"},
			args: av(lavfiVideo("320x180", "30"), "-c:v", "libx265", "-preset", "ultrafast", "-x265-params", "log-level=error",
				"-pix_fmt", "yuv420p10le", "-c:a", "aac"),
			width: 160, height: 90, maxFrameMS: 1000.0 / 30,
		},
		{
			// Interlaced MPEG-2 in MPEG-TS (which starts at 1.4 s).
			name: "mpeg2.ts", encoders: []string{"mpeg2video", "aac"},
			args: av(lavfiVideo("352x288", "25"), "-vf", "setfield=tff", "-c:v", "mpeg2video", "-flags", "+ildct+ilme", "-b:v", "2M",
				"-c:a", "aac"),
			width: 352, height: 288, deint: true, maxFrameMS: 40,
		},
		{
			name: "vp9.mkv", encoders: []string{"libvpx-vp9", "aac"},
			args: av(lavfiVideo("320x180", "24"), "-c:v", "libvpx-vp9", "-deadline", "realtime", "-cpu-used", "8", "-b:v", "300k",
				"-c:a", "aac"),
			width: 256, height: 144, maxFrameMS: 1000.0 / 24,
		},
		{
			// Variable frame rate: frame gaps alternate 1/30 and 1/20 s.
			// The times are whole ticks of 1/600 s, and the encoder keeps that
			// time base: on testsrc2's 1/24 base setpts rounds (ffmpeg 7.1
			// truncates, making two frames one), and an encoder on its
			// default base of one over the frame rate stamps the frames back
			// to 24 fps, so the file would not be variable at all.
			name: "vfr.mkv", encoders: []string{"libx264", "aac"},
			args: av(lavfiVideo("320x180", "24"), "-vf", "settb=1/600,setpts='floor(N/2)*50+mod(N,2)*20'", "-fps_mode", "vfr",
				"-enc_time_base", "1:600", "-c:v", "libx264", "-preset", "veryfast", "-c:a", "aac"),
			width: 256, height: 144, maxFrameMS: 50, minFrameMS: 1000.0 / 30,
		},
		{
			// The video starts half a second after the audio (the file's
			// start).
			name: "late.mkv", encoders: []string{"libx264", "aac"},
			args: append(append(append([]string{"-itsoffset", "0.5"}, lavfiVideo("320x180", "25")...), lavfiAudio...),
				"-map", "0:v", "-map", "1:a", "-c:v", "libx264", "-preset", "veryfast", "-c:a", "aac"),
			width: 256, height: 144, maxFrameMS: 40, videoStartMS: 500,
		},
	}
}

// av1Source is an AV1 clip made with whichever AV1 encoder ffmpeg has, or
// false when it has none. SVT-AV1 runs on one thread: threaded, version
// 2.3 at this preset writes a different stream each run, and about one in
// three holds packets that libdav1d and libaom reject (so the source
// decodes to fewer frames than it has).
func av1Source(t *testing.T) (tcSource, bool) {
	enc := encoderList(t)
	v := lavfiVideo("320x180", "24")
	var codec []string
	switch {
	case enc["libsvtav1"]:
		codec = []string{"-c:v", "libsvtav1", "-preset", "12", "-svtav1-params", "lp=1", "-pix_fmt", "yuv420p"}
	case enc["libaom-av1"]:
		codec = []string{"-c:v", "libaom-av1", "-cpu-used", "8", "-usage", "realtime", "-b:v", "300k"}
	default:
		return tcSource{}, false
	}
	return tcSource{
		name: "av1.mkv", encoders: []string{"aac"},
		args:  append(append(append(append([]string{}, v...), lavfiAudio...), "-map", "0:v", "-map", "1:a"), append(codec, "-c:a", "aac")...),
		width: 256, height: 144, maxFrameMS: 1000.0 / 24,
	}, true
}

// encoderList is this ffmpeg's encoders.
func encoderList(t *testing.T) map[string]bool {
	t.Helper()
	out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output()
	if err != nil {
		t.Skip("ffmpeg -encoders failed")
	}
	return parseComponentList(out)
}

// uniformPlan is the plan cuemarkd makes for a transcoding session: n *
// step up to the duration, a tail shorter than a second folded into the
// segment before it.
func uniformPlan(durMS, step int64) []int64 {
	var s []int64
	for t := int64(0); t < durMS; t += step {
		s = append(s, t)
	}
	if len(s) > 1 && durMS-s[len(s)-1] < 1000 {
		s = s[:len(s)-1]
	}
	return s
}

// transcodeRequest is a transcoding job for the clip's video stream.
func transcodeRequest(rel string, starts []int64, w, h, rate int, deint bool) worker.HLSJobRequest {
	return worker.HLSJobRequest{Root: "films", Path: rel, Kind: worker.HLSKindVideo, Stream: 0, SegmentStartsMS: starts,
		Video: &worker.HLSVideo{Mode: worker.HLSVideoH264, Width: w, Height: h, BitRate: rate, MaxRate: rate + rate/4, Deinterlace: deint}}
}

// probeResult runs the worker's own probe.
func (e *env) probeResult(rel string) worker.ProbeResult {
	e.t.Helper()
	r := e.probe("films", rel)
	if r.Code != 200 {
		e.t.Fatalf("probe %s: %d %s", rel, r.Code, r.Body)
	}
	var p worker.ProbeResult
	if err := json.Unmarshal(r.Body, &p); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// sourceFrames counts the video frames of a source file: its packets that
// carry data. An empty packet codes no picture (libtheora 1.2 writes one
// for each frame it drops, and the decoder returns no frame for it; the
// one before stays on screen).
func sourceFrames(t *testing.T, file string) int {
	t.Helper()
	return len(sourceFrameTimes(t, file))
}

// sourceFrameTimes are the presentation times in ms of the video frames
// of a source file (as sourceFrames counts them), in presentation order;
// NaN for a packet without one.
func sourceFrameTimes(t *testing.T, file string) []float64 {
	t.Helper()
	out := mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "v:0",
		"-show_entries", "packet=pts_time,size", "-of", "csv=p=0", file)
	var ts []float64
	for line := range strings.Lines(string(out)) {
		pts, size, ok := strings.Cut(strings.TrimSpace(line), ",")
		if !ok {
			t.Fatalf("packet line %q", line)
		}
		if n, err := strconv.Atoi(strings.TrimSuffix(size, ",")); err != nil {
			t.Fatalf("packet line %q", line)
		} else if n == 0 {
			continue
		}
		v, err := strconv.ParseFloat(pts, 64)
		if err != nil {
			v = math.NaN()
		}
		ts = append(ts, v*1000)
	}
	slices.Sort(ts)
	return ts
}

// checkSourceDecodes fails the test unless the video of a generated source
// decodes without an error with dec (the worker's decoder for it; empty
// for ffmpeg's default) and to exactly frames frames (sourceFrames): the
// worker drops a packet its decoder rejects, so the output can hold every
// source frame only when each packet that carries data decodes, and a
// fixture that does not is the fixture's encoder at fault.
func checkSourceDecodes(t *testing.T, file, dec string, frames int) {
	t.Helper()
	args := []string{"-nostdin", "-hide_banner", "-nostats", "-v", "error"}
	if dec != "" {
		args = append(args, "-c:v", dec)
	}
	// The source's time base, not the frame rate's: rounded to the rate,
	// Matroska's millisecond times collide, and the null muxer says so.
	// Passthrough keeps every decoded frame, so the count is the decoder's.
	cmd := exec.Command("ffmpeg", append(args, "-i", file, "-map", "0:v:0", "-enc_time_base", "demux",
		"-fps_mode", "passthrough", "-progress", "pipe:1", "-f", "null", "-")...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		t.Fatalf("the fixture does not decode cleanly with %q: %v\n%.500s", dec, err, stderr.Bytes())
	}
	// -progress writes blocks of key=value lines; the last frame= is the
	// total.
	n := -1
	for line := range strings.Lines(stdout.String()) {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "frame="); ok {
			if c, err := strconv.Atoi(v); err == nil {
				n = c
			}
		}
	}
	if n != frames {
		t.Fatalf("fixture: %q decodes %d frames of its %d video packets with data", dec, n, frames)
	}
}

// sourceFrameGaps returns the shortest and the longest gap in ms between
// two consecutive presentation times of a source's video frames (as
// sourceFrames counts them: empty packets code no picture, so a dropped
// frame lengthens the one before); +Inf and 0 for fewer than two with
// times.
func sourceFrameGaps(t *testing.T, file string) (lo, hi float64) {
	t.Helper()
	lo, hi = math.Inf(1), 0
	prev := math.NaN()
	for _, v := range sourceFrameTimes(t, file) {
		if math.IsNaN(v) {
			continue
		}
		if !math.IsNaN(prev) {
			lo, hi = math.Min(lo, v-prev), math.Max(hi, v-prev)
		}
		prev = v
	}
	return lo, hi
}

// sourceMaxFrameGapMS is the longest gap between two presentation times
// of a source's video frames (0 for fewer than two with times).
func sourceMaxFrameGapMS(t *testing.T, file string) float64 {
	t.Helper()
	_, hi := sourceFrameGaps(t, file)
	return hi
}

// isoFirstSampleNALs returns the NAL unit types of the first sample of
// seg's first fragment (4-byte NAL lengths, as x264 writes them).
func isoFirstSampleNALs(t *testing.T, seg []byte) []int {
	t.Helper()
	var types []int
	for _, h := range isoFirstSampleNALHeaders(t, seg) {
		types = append(types, int(h&0x1f))
	}
	return types
}

// isoFirstSampleNALHeaders lists the first byte of each NAL unit of the
// first sample of a media segment (length-prefixed, 4-byte lengths).
func isoFirstSampleNALHeaders(t *testing.T, seg []byte) []byte {
	t.Helper()
	bs := isoBoxes(seg)
	if len(bs) == 0 || bs[0].typ != "moof" {
		t.Fatal("segment does not start with a moof")
	}
	moofLen := 8 + len(bs[0].body)
	traf := isoFind(bs[0].body, "traf")
	tfhd := isoFind(traf, "tfhd")
	trun := isoFind(traf, "trun")
	if len(tfhd) < 8 || len(trun) < 8 {
		t.Fatal("fragment without tfhd or trun")
	}
	var defSize uint32
	if fl := binary.BigEndian.Uint32(tfhd) & 0xffffff; fl&0x10 != 0 {
		p := 8
		for _, f := range []uint32{0x01, 0x02, 0x08} {
			if fl&f != 0 {
				if f == 0x01 {
					p += 8
				} else {
					p += 4
				}
			}
		}
		defSize = binary.BigEndian.Uint32(tfhd[p:])
	}
	fl := binary.BigEndian.Uint32(trun) & 0xffffff
	p := 8
	var dataOff int
	if fl&0x01 != 0 {
		dataOff = int(int32(binary.BigEndian.Uint32(trun[p:])))
		p += 4
	}
	if fl&0x04 != 0 {
		p += 4
	}
	if fl&0x100 != 0 {
		p += 4
	}
	size := defSize
	if fl&0x200 != 0 {
		size = binary.BigEndian.Uint32(trun[p:])
	}
	if dataOff < moofLen || dataOff+int(size) > len(seg) {
		t.Fatalf("first sample outside the segment: offset %d size %d of %d", dataOff, size, len(seg))
	}
	sample := seg[dataOff : dataOff+int(size)]
	var heads []byte
	for len(sample) >= 5 {
		n := int(binary.BigEndian.Uint32(sample))
		if n <= 0 || 4+n > len(sample) {
			t.Fatalf("bad NAL length %d", n)
		}
		heads = append(heads, sample[4])
		sample = sample[4+n:]
	}
	return heads
}

// tcFetched is a transcoding job's output as a player gets it.
type tcFetched struct {
	init []byte
	segs [][]byte
}

// fetchTranscode creates job id and fetches every segment in the given
// order (then any left, in order), so that runs start where the order
// says.
func (e *env) fetchTranscode(id string, req worker.HLSJobRequest, order []int) tcFetched {
	e.t.Helper()
	if r := e.createJob(id, req); r.Code != 200 {
		e.t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	n := len(req.SegmentStartsMS)
	f := tcFetched{segs: make([][]byte, n)}
	for i := range n {
		order = append(order, i)
	}
	for _, i := range order {
		if f.segs[i] != nil {
			continue
		}
		r := e.segment(id, i)
		if r.Code != 200 {
			e.t.Fatalf("segment %d: %d %.300s", i, r.Code, r.Body)
		}
		f.segs[i] = r.Body
	}
	r := e.initSeg(id)
	if r.Code != 200 {
		e.t.Fatalf("init: %d %s", r.Code, r.Body)
	}
	f.init = r.Body
	return f
}

// checkTranscodeOutput holds a fetched job to the contract (see the top of
// the file). frames is the source's frame count.
func checkTranscodeOutput(t *testing.T, f tcFetched, starts []int64, src tcSource, frames int) {
	t.Helper()
	tr := isoTrackOf(t, f.init)
	if tr.timescale != transcodeTimescale || tr.editStart != 0 || tr.emptyEdits != 0 {
		t.Errorf("track timescale %d, edit list start %d, %d empty edits; want %d and none", tr.timescale, tr.editStart, tr.emptyEdits, transcodeTimescale)
	}
	total := 0
	prevLast := math.NaN()
	for n, seg := range f.segs {
		ss := isoSamples(t, tr, seg)
		total += len(ss)
		first := ss[0].pts
		start, _ := isoSpan(ss)
		if first != start {
			t.Errorf("segment %d: first sample at %.3f ms is not the first presented (%.3f)", n, first, start)
		}
		if nals := isoFirstSampleNALs(t, seg); !slices.Contains(nals, 5) {
			t.Errorf("segment %d does not begin with an IDR frame (NAL types %v)", n, nals)
		}
		want := float64(starts[n])
		if n == 0 {
			want = src.videoStartMS
		}
		if first < want-0.5 || first >= want+src.maxFrameMS+0.5 {
			t.Errorf("segment %d: first frame at %.3f ms, planned %.0f (one frame: %.2f ms)", n, first, want, src.maxFrameMS)
		}
		// Joins by presentation time: the next segment's first frame comes
		// after the previous one's last, at most one source frame later.
		// (A sample's duration is its decoding step, which with B-frames
		// belongs to another pair of frames, so last plus duration is not
		// where a segment ends.)
		last := math.Inf(-1)
		for _, s := range ss {
			last = math.Max(last, s.pts)
		}
		if n > 0 {
			if step := start - prevLast; step < 0.5 || step > src.maxFrameMS+0.5 {
				t.Errorf("segments %d and %d: %.3f ms from the last frame of one to the first of the next (longest source frame %.2f ms)",
					n-1, n, step, src.maxFrameMS)
			}
		}
		prevLast = last
	}
	if total != frames {
		t.Errorf("segments hold %d frames, the source %d", total, frames)
	}

	// The whole rendition as a player reads it.
	file := filepath.Join(t.TempDir(), "rendition.mp4")
	if err := os.WriteFile(file, slices.Concat(append([][]byte{f.init}, f.segs...)...), 0o644); err != nil {
		t.Fatal(err)
	}
	out := mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries",
		"stream=codec_name,profile,pix_fmt,width,height,sample_aspect_ratio,field_order", "-of", "json", file)
	var pr struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(out, &pr); err != nil || len(pr.Streams) != 1 {
		t.Fatalf("ffprobe on the rendition: %v %s", err, out)
	}
	st := pr.Streams[0]
	for k, want := range map[string]any{"codec_name": "h264", "profile": "High", "pix_fmt": "yuv420p",
		"width": float64(src.width), "height": float64(src.height), "sample_aspect_ratio": "1:1", "field_order": "progressive"} {
		if st[k] != want {
			t.Errorf("rendition %s = %v, want %v", k, st[k], want)
		}
	}
	cmd := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-v", "error", "-i", file, "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		t.Errorf("rendition does not decode cleanly: %v\n%s", err, stderr.Bytes())
	}
}

func TestHLSTranscodeSources(t *testing.T) {
	needEncoders(t, "libx264")
	e := newEnv(t, nil)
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
			// The fixture is what it says (an ffmpeg version can make another
			// file of the same arguments); the checks then allow the
			// source's own longest frame.
			lo, hi := sourceFrameGaps(t, file)
			if math.Abs(hi-src.maxFrameMS) > 1.5 || (src.minFrameMS > 0 && math.Abs(lo-src.minFrameMS) > 1.5) {
				t.Fatalf("fixture frame gaps %.1f to %.1f ms, want %.1f to %.1f", lo, hi, src.minFrameMS, src.maxFrameMS)
			}
			src.maxFrameMS = hi
			p := e.probeResult(src.name)
			if len(p.Video) == 0 {
				t.Fatal("no video stream")
			}
			dec, ok := e.srv.decoders[p.Video[0].Codec]
			if !ok {
				t.Skipf("ffmpeg cannot decode %s", p.Video[0].Codec)
			}
			// Every packet with data decodes to a frame with the worker's
			// decoder, else a failure below would be the fixture's.
			frames := sourceFrames(t, file)
			checkSourceDecodes(t, file, dec, frames)
			if src.deint && !p.Video[0].Interlaced {
				t.Fatal("the interlaced fixture does not probe as interlaced")
			}
			// The protocol timeline's zero is the file's start, the audio's
			// first sample after its priming included, so the video starts
			// at about the fixture's offset.
			st := p.Video[0].StartMS
			if st == nil || math.Abs(float64(*st)-src.videoStartMS) > 30 {
				t.Fatalf("fixture video starts at %s ms on the protocol timeline, want about %.0f", fmtStart(st), src.videoStartMS)
			}
			src.videoStartMS = float64(*st)
			// The plan runs to the end of the video: a container may say
			// it lasts longer (Matroska counts its start offset in).
			end := *st + p.Video[0].DurationMS
			starts := uniformPlan(end, 6000)
			if len(starts) != 5 {
				t.Fatalf("plan %v for video ending at %d ms", starts, end)
			}
			req := transcodeRequest(src.name, starts, src.width, src.height, 600_000, src.deint)
			// Runs start at a middle segment, at the last, at the first.
			a := e.fetchTranscode(testJobID(100+2*i), req, []int{2, 4, 0})
			checkTranscodeOutput(t, a, starts, src, frames)
			// Another job, its runs starting at the last segment and then
			// going back one at a time: the same init.
			b := e.fetchTranscode(testJobID(101+2*i), req, []int{4, 3, 2, 1, 0})
			if !bytes.Equal(a.init, b.init) {
				t.Error("two jobs of one request wrote different init segments")
			}
			checkTranscodeOutput(t, b, starts, src, frames)
			e.do("DELETE", jobPath(testJobID(100+2*i)), "", nil)
			e.do("DELETE", jobPath(testJobID(101+2*i)), "", nil)
		})
	}
	e.t = t
	eventually(t, 5*time.Second, "every transcode slot released", func() bool { return e.srv.hls.transcodes.Load() == 0 })
}

// TestHLSTranscodeNoDecoder: a job for a codec this ffmpeg cannot decode
// is refused at create. The decoder table is faked as an ffmpeg without
// libdav1d and libaom (whose native AV1 decoder needs hardware), for an
// AV1 clip when an AV1 encoder exists, else as one without an H.264
// decoder.
func TestHLSTranscodeNoDecoder(t *testing.T) {
	needEncoders(t, "libx264", "aac")
	e := newEnv(t, nil)
	src, ok := av1Source(t)
	have := map[string]bool{}
	for _, names := range transcodeDecoders {
		for _, n := range names {
			have[n] = true
		}
	}
	codec := "av1"
	if ok {
		delete(have, decoderDav1d)
		delete(have, decoderAOM)
	} else {
		src = tcSources()[0]
		codec = "h264"
		delete(have, "h264")
	}
	e.genFile(src.name, src.args...)
	e.srv.decoders = buildDecoderTable(have)
	if _, ok := e.srv.decoders[codec]; ok {
		t.Fatalf("faked table still decodes %s", codec)
	}
	req := transcodeRequest(src.name, []int64{0, 6000, 12000}, 256, 144, 600_000, false)
	wantCode(t, "transcode without a decoder", e.createJob(testJobID(1), req), 422, worker.CodeUnsupported)
	// Copying needs no decoder, and is unaffected.
	if codec == "h264" {
		req.Video = nil
		kf := e.keyframes(src.name, 0)
		req.SegmentStartsMS = planSegments(kf.TimesMS, 6000)
		wantCode(t, "copy without a decoder", e.createJob(testJobID(2), req), 200, "")
	}
	e.assertNoJobDirsAfterDelete(testJobID(2))
}

// assertNoJobDirsAfterDelete deletes job id and checks no job directory
// is left.
func (e *env) assertNoJobDirsAfterDelete(id string) {
	e.t.Helper()
	e.do("DELETE", jobPath(id), "", nil)
	if d := e.hlsDirs(); len(d) != 0 {
		e.t.Errorf("job directories left: %v", d)
	}
}

// TestHLSTranscodeValidation: the contract's rules on a transcoding
// request, and copy spelled out being the same job as no video part.
func TestHLSTranscodeValidation(t *testing.T) {
	good := func() worker.HLSJobRequest {
		return transcodeRequest("a.mkv", []int64{0, 6000, 12000}, 1280, 720, 4_000_000, false)
	}
	if err := validateHLSRequest(ptr(good())); err != nil {
		t.Fatalf("good request refused: %v", err)
	}
	one := good()
	one.SegmentStartsMS = []int64{0}
	if err := validateHLSRequest(&one); err != nil {
		t.Errorf("one-segment plan refused: %v", err)
	}
	for _, c := range []struct {
		name string
		mod  func(*worker.HLSJobRequest)
	}{
		{"unknown mode", func(r *worker.HLSJobRequest) { r.Video.Mode = "hevc" }},
		{"empty mode", func(r *worker.HLSJobRequest) { r.Video.Mode = "" }},
		{"copy with a size", func(r *worker.HLSJobRequest) { r.Video.Mode = worker.HLSVideoCopy }},
		{"copy with deinterlace", func(r *worker.HLSJobRequest) {
			*r.Video = worker.HLSVideo{Mode: worker.HLSVideoCopy, Deinterlace: true}
		}},
		{"tag_hvc1", func(r *worker.HLSJobRequest) { r.TagHVC1 = true }},
		{"odd width", func(r *worker.HLSJobRequest) { r.Video.Width = 1279 }},
		{"odd height", func(r *worker.HLSJobRequest) { r.Video.Height = 719 }},
		{"zero width", func(r *worker.HLSJobRequest) { r.Video.Width = 0 }},
		{"negative height", func(r *worker.HLSJobRequest) { r.Video.Height = -2 }},
		{"too wide", func(r *worker.HLSJobRequest) { r.Video.Width = worker.MaxHLSVideoWidth + 2 }},
		{"too tall", func(r *worker.HLSJobRequest) { r.Video.Height = worker.MaxHLSVideoHeight + 2 }},
		{"no bit rate", func(r *worker.HLSJobRequest) { r.Video.BitRate = 0 }},
		{"bit rate too high", func(r *worker.HLSJobRequest) {
			r.Video.BitRate, r.Video.MaxRate = maxTranscodeRate+1, maxTranscodeRate+1
		}},
		{"max rate below bit rate", func(r *worker.HLSJobRequest) { r.Video.MaxRate = r.Video.BitRate - 1 }},
		{"step too short", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 1999, 3998} }},
		{"step too long", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 10001} }},
		{"not uniform", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 6000, 12001} }},
		{"keyframe plan", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 6006, 12012, 16016} }},
		{"audio job with video", func(r *worker.HLSJobRequest) {
			r.Kind, r.Stream, r.Audio = worker.HLSKindAudio, 1, &worker.HLSAudio{Mode: worker.HLSAudioCopy}
		}},
	} {
		r := good()
		c.mod(&r)
		if err := validateHLSRequest(&r); err == nil || asJobError(err).code != worker.CodeBadRequest {
			t.Errorf("%s: %v, want bad_request", c.name, err)
		}
	}
	copyReq := worker.HLSJobRequest{Kind: worker.HLSKindVideo, SegmentStartsMS: []int64{0, 6006, 12012},
		Video: &worker.HLSVideo{Mode: worker.HLSVideoCopy}}
	if err := validateHLSRequest(&copyReq); err != nil {
		t.Errorf("copy spelled out refused: %v", err)
	}
	a, b := good(), good()
	if !sameHLSRequest(&a, &b) {
		t.Error("equal transcoding requests differ")
	}
	b.Video.BitRate++
	if sameHLSRequest(&a, &b) {
		t.Error("transcoding requests of different bit rates are the same")
	}
	b = good()
	b.Video = nil
	if sameHLSRequest(&a, &b) {
		t.Error("a transcoding and a copying request are the same")
	}
}

func ptr[T any](v T) *T { return &v }

// TestHLSTranscodeCopySpelledOut: a video part of mode copy is the same
// job as none (create is idempotent across the two spellings), and a
// transcoding request under the id of a copying job conflicts.
func TestHLSTranscodeCopySpelledOut(t *testing.T) {
	e, fx := newHLSEnv(t, 12, 6000, nil)
	id := testJobID(1)
	plain := fx.video()
	wantCode(t, "create plain", e.createJob(id, plain), 200, "")
	spelled := plain
	spelled.Video = &worker.HLSVideo{Mode: worker.HLSVideoCopy}
	wantCode(t, "create copy spelled out", e.createJob(id, spelled), 200, "")
	tc := transcodeRequest(fx.rel, uniformPlan(12000, 6000), 160, 90, 300_000, false)
	wantCode(t, "create transcode under the copy job's id", e.createJob(id, tc), 409, worker.CodeConflict)
	wantCode(t, "segment", e.segment(id, 1), 200, "")
}

// TestHLSTranscodeAVFoundation: a transcoded rendition with an audio
// rendition plays in AVFoundation (macOS only), for a progressive H.264
// source with its AAC copied, an interlaced MPEG-2 source with its audio
// converted, and a 10-bit HEVC source.
func TestHLSTranscodeAVFoundation(t *testing.T) {
	needEncoders(t, "libx264", "aac")
	avcheck := avcheckBinary(t)
	e := newEnv(t, nil)
	enc := encoderList(t)
	byName := map[string]tcSource{}
	for _, s := range tcSources() {
		byName[s.name] = s
	}
	for i, c := range []struct {
		src   string
		audio worker.HLSAudio
	}{
		{"h264.mkv", worker.HLSAudio{Mode: worker.HLSAudioCopy}},
		{"mpeg2.ts", worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}},
		{"hevc10.mkv", worker.HLSAudio{Mode: worker.HLSAudioCopy}},
	} {
		t.Run(c.src, func(t *testing.T) {
			e.t = t
			src := byName[c.src]
			for _, n := range src.encoders {
				if !enc[n] {
					t.Skipf("ffmpeg lacks the %s encoder", n)
				}
			}
			e.genFile(src.name, src.args...)
			p := e.probeResult(src.name)
			end := *p.Video[0].StartMS + p.Video[0].DurationMS
			starts := uniformPlan(end, 6000)
			vid := hlsRendition{id: testJobID(10 + 2*i), starts: starts, durMS: end}
			aud := hlsRendition{id: testJobID(11 + 2*i), starts: starts, durMS: end}
			vreq := transcodeRequest(src.name, starts, src.width, src.height, 600_000, src.deint)
			// As cuemarkd advertises a variant: the peak video rate plus
			// the highest audio rate.
			vid.bandwidth = vreq.Video.MaxRate + 192_000
			if r := e.createJob(vid.id, vreq); r.Code != 200 {
				t.Fatalf("create video: %d %s", r.Code, r.Body)
			}
			a := c.audio
			areq := worker.HLSJobRequest{Root: "films", Path: src.name, Kind: worker.HLSKindAudio, Stream: 1, Audio: &a, SegmentStartsMS: starts}
			if r := e.createJob(aud.id, areq); r.Code != 200 {
				t.Fatalf("create audio: %d %s", r.Code, r.Body)
			}
			defer e.do("DELETE", jobPath(vid.id), "", nil)
			defer e.do("DELETE", jobPath(aud.id), "", nil)
			srv := e.hlsSession(t, vid, aud, "mp4a.40.2")
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			out, err := exec.CommandContext(ctx, avcheck, srv.URL+"/master.m3u8").CombinedOutput()
			t.Logf("avcheck:\n%s", out)
			if err != nil || bytes.Contains(out, []byte("AVCHECK-FAIL")) || !bytes.Contains(out, []byte("AVCHECK-OK")) {
				t.Errorf("AVFoundation rejected the transcoded rendition: %v", err)
			}
		})
	}
}
