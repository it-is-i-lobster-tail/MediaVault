package mediaworker

import (
	"encoding/binary"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Presentation times of HLS output with B-frames.
//
// With B-frames the first video packet's decoding time lies before its
// presentation time (one or two frames before zero for a file starting at
// zero). The segments use negative composition offsets, so in ISO BMFF terms
// (CT = DT + offset, then the edit list) the keyframe opening a segment has
// DT = CT = its presentation time. ffprobe is not used to read these times:
// its MP4 demuxer adds the largest negative offset of a fragment to every
// presentation time it reports, so it shows such a video track one or two
// frames late although the bytes, and AVFoundation, put it on time. The
// times below are computed from the boxes, as a player does.

// isoBox is one box: type and body.
type isoBox struct {
	typ  string
	body []byte
}

func isoBoxes(b []byte) []isoBox {
	var out []isoBox
	for len(b) >= 8 {
		sz := uint64(binary.BigEndian.Uint32(b))
		hdr := uint64(8)
		if sz == 1 && len(b) >= 16 {
			sz, hdr = binary.BigEndian.Uint64(b[8:]), 16
		}
		if sz == 0 {
			sz = uint64(len(b))
		}
		if sz < hdr || sz > uint64(len(b)) {
			return out
		}
		out = append(out, isoBox{string(b[4:8]), b[hdr:sz]})
		b = b[sz:]
	}
	return out
}

func isoFind(b []byte, path ...string) []byte {
	for _, bx := range isoBoxes(b) {
		if bx.typ != path[0] {
			continue
		}
		if len(path) == 1 {
			return bx.body
		}
		if r := isoFind(bx.body, path[1:]...); r != nil {
			return r
		}
	}
	return nil
}

// isoTrack is what the init segment says about the timeline of its one
// track: the timescale, the trex default sample duration, and the media
// time the edit list maps to presentation zero.
type isoTrack struct {
	timescale  uint32
	defaultDur uint32
	editStart  int64
	// emptyEdits counts the edit list's empty edits (a presentation
	// delay), which isoSamples does not apply.
	emptyEdits int
}

func isoTrackOf(t *testing.T, init []byte) isoTrack {
	t.Helper()
	var tr isoTrack
	mdhd := isoFind(init, "moov", "trak", "mdia", "mdhd")
	switch {
	case len(mdhd) >= 24 && mdhd[0] == 1:
		tr.timescale = binary.BigEndian.Uint32(mdhd[20:])
	case len(mdhd) >= 16:
		tr.timescale = binary.BigEndian.Uint32(mdhd[12:])
	}
	if tr.timescale == 0 {
		t.Fatal("init segment has no timescale")
	}
	if trex := isoFind(init, "moov", "mvex", "trex"); len(trex) >= 16 {
		tr.defaultDur = binary.BigEndian.Uint32(trex[12:])
	}
	if elst := isoFind(init, "moov", "trak", "edts", "elst"); len(elst) >= 8 {
		n := binary.BigEndian.Uint32(elst[4:])
		p := elst[8:]
		for i := uint32(0); i < n; i++ {
			var mt int64
			if elst[0] == 1 {
				if len(p) < 20 {
					break
				}
				mt = int64(binary.BigEndian.Uint64(p[8:]))
				p = p[20:]
			} else {
				if len(p) < 12 {
					break
				}
				mt = int64(int32(binary.BigEndian.Uint32(p[4:])))
				p = p[12:]
			}
			if mt >= 0 { // -1 is an empty edit
				tr.editStart = mt
				break
			}
			tr.emptyEdits++
		}
	}
	return tr
}

// isoSample is one sample's presentation time and duration, in ms.
type isoSample struct{ pts, dur float64 }

// isoSamples returns every sample of the media segment seg, in decoding
// order, with its presentation time.
func isoSamples(t *testing.T, tr isoTrack, seg []byte) []isoSample {
	t.Helper()
	var out []isoSample
	scale := 1000 / float64(tr.timescale)
	for _, moof := range isoBoxes(seg) {
		if moof.typ != "moof" {
			continue
		}
		for _, traf := range isoBoxes(moof.body) {
			if traf.typ != "traf" {
				continue
			}
			defDur := tr.defaultDur
			if tfhd := isoFind(traf.body, "tfhd"); len(tfhd) >= 8 {
				fl := binary.BigEndian.Uint32(tfhd) & 0xffffff
				p := 8
				if fl&0x01 != 0 {
					p += 8
				}
				if fl&0x02 != 0 {
					p += 4
				}
				if fl&0x08 != 0 && len(tfhd) >= p+4 {
					defDur = binary.BigEndian.Uint32(tfhd[p:])
				}
			}
			tfdt := isoFind(traf.body, "tfdt")
			var dt int64
			switch {
			case len(tfdt) >= 12 && tfdt[0] == 1:
				dt = int64(binary.BigEndian.Uint64(tfdt[4:]))
			case len(tfdt) >= 8:
				dt = int64(binary.BigEndian.Uint32(tfdt[4:]))
			default:
				t.Fatal("fragment without tfdt")
			}
			for _, trun := range isoBoxes(traf.body) {
				if trun.typ != "trun" || len(trun.body) < 8 {
					continue
				}
				b := trun.body
				fl := binary.BigEndian.Uint32(b) & 0xffffff
				n := int(binary.BigEndian.Uint32(b[4:]))
				p := 8
				if fl&0x01 != 0 {
					p += 4
				}
				if fl&0x04 != 0 {
					p += 4
				}
				for i := 0; i < n; i++ {
					dur := int64(defDur)
					var cts int64
					if fl&0x100 != 0 {
						dur = int64(binary.BigEndian.Uint32(b[p:]))
						p += 4
					}
					if fl&0x200 != 0 {
						p += 4
					}
					if fl&0x400 != 0 {
						p += 4
					}
					if fl&0x800 != 0 {
						if b[0] == 1 {
							cts = int64(int32(binary.BigEndian.Uint32(b[p:])))
						} else {
							cts = int64(binary.BigEndian.Uint32(b[p:]))
						}
						p += 4
					}
					out = append(out, isoSample{pts: float64(dt+cts-tr.editStart) * scale, dur: float64(dur) * scale})
					dt += dur
				}
			}
		}
	}
	if len(out) == 0 {
		t.Fatal("media segment has no samples")
	}
	return out
}

// isoSpan is the presentation span [start, end) of samples, in ms.
func isoSpan(ss []isoSample) (start, end float64) {
	start, end = math.Inf(1), math.Inf(-1)
	for _, s := range ss {
		start = math.Min(start, s.pts)
		end = math.Max(end, s.pts+s.dur)
	}
	return start, end
}

// srcFirstPTS returns the smallest presentation time of a stream of the
// source file, in ms. The source is a plain (not fragmented) file, which
// ffprobe reads correctly, edit list included.
func srcFirstPTS(t *testing.T, file string, stream int) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", strconv.Itoa(stream),
		"-show_entries", "packet=pts_time", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	lo := math.Inf(1)
	for _, f := range strings.Fields(string(out)) {
		if v, err := strconv.ParseFloat(strings.TrimSuffix(f, ","), 64); err == nil {
			lo = math.Min(lo, v*1000)
		}
	}
	if math.IsInf(lo, 1) {
		t.Fatalf("stream %d of %s has no packets", stream, file)
	}
	return lo
}

// TestHLSBFramesPresentationTimeline: for H.264 and HEVC with B-frames, in
// MP4 and Matroska, the video rendition's first sample is presented at the
// source's first presentation time, every later segment's keyframe at its
// planned start (also when a run starts there), and the video and audio
// renditions begin and end together, each within a frame.
func TestHLSBFramesPresentationTimeline(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	needEncoders(t, "libx264", "libx265", "aac")
	const fps = 24
	frame := 1000.0 / fps
	x264 := []string{"-c:v", "libx264", "-preset", "veryfast", "-bf", "3", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0"}
	x265 := []string{"-c:v", "libx265", "-preset", "veryfast", "-tag:v", "hvc1",
		"-x265-params", "bframes=3:keyint=48:min-keyint=48:scenecut=0:log-level=error"}
	cases := []struct {
		name, rel string
		vcodec    []string
	}{
		{"hevc mp4", "hevc.mp4", x265},
		{"h264 mp4", "h264.mp4", x264},
		{"h264 mkv", "h264.mkv", x264},
		{"hevc mkv", "hevc.mkv", x265},
	}
	e := newEnv(t, nil)
	for ci, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e.t = t
			args := []string{
				"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=" + strconv.Itoa(fps) + ":duration=13",
				"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=13",
				"-map", "0:v", "-map", "1:a",
			}
			args = append(args, c.vcodec...)
			args = append(args, "-c:a", "aac", "-b:a", "96k")
			src := e.genFile(c.rel, args...)
			if d := probeBFrameDelay(t, src); d <= 0 {
				t.Fatalf("fixture has no B-frame reorder delay (first dts not before first pts)")
			}
			kf := e.keyframes(c.rel, 0)
			starts := planSegments(kf.TimesMS, 4000)
			if len(starts) < 3 {
				t.Fatalf("plan %v", starts)
			}
			srcVideo := srcFirstPTS(t, src, 0)
			type rendition struct {
				first, start, end float64
				starts            []float64 // first decoded sample's time per segment
			}
			fetch := func(id string, req worker.HLSJobRequest, order []int) rendition {
				t.Helper()
				req.Root, req.Path, req.SegmentStartsMS = "films", c.rel, starts
				if r := e.createJob(id, req); r.Code != 200 {
					t.Fatalf("create: %d %s", r.Code, r.Body)
				}
				defer e.do("DELETE", jobPath(id), "", nil)
				ir := e.initSeg(id)
				if ir.Code != 200 {
					t.Fatalf("init: %d %.200s", ir.Code, ir.Body)
				}
				tr := isoTrackOf(t, ir.Body)
				rd := rendition{start: math.Inf(1), end: math.Inf(-1), starts: make([]float64, len(starts))}
				for _, n := range order {
					sr := e.segment(id, n)
					if sr.Code != 200 {
						t.Fatalf("segment %d: %d %.200s", n, sr.Code, sr.Body)
					}
					ss := isoSamples(t, tr, sr.Body)
					s, en := isoSpan(ss)
					rd.start, rd.end = math.Min(rd.start, s), math.Max(rd.end, en)
					rd.starts[n] = ss[0].pts
				}
				rd.first = rd.starts[0]
				return rd
			}
			last := len(starts) - 1
			// The last segment first: its run starts with a seek. Then the
			// rest in order.
			order := []int{last}
			for n := 0; n < last; n++ {
				order = append(order, n)
			}
			base := (ci + 1) * 10
			v := fetch(testJobID(base+1), worker.HLSJobRequest{Kind: worker.HLSKindVideo, Stream: 0, TagHVC1: true}, order)
			a := fetch(testJobID(base+2), worker.HLSJobRequest{Kind: worker.HLSKindAudio, Stream: 1,
				Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}}, order)
			t.Logf("source video starts %.3f ms; video %.3f-%.3f (first sample %.3f), audio %.3f-%.3f", srcVideo, v.start, v.end, v.first, a.start, a.end)

			if math.Abs(v.first-srcVideo) > frame/2 {
				t.Errorf("first video sample presented at %.3f ms, source at %.3f ms", v.first, srcVideo)
			}
			if math.Abs(v.start-srcVideo) > frame/2 {
				t.Errorf("video rendition starts at %.3f ms, source at %.3f ms", v.start, srcVideo)
			}
			for n := 1; n < len(starts); n++ {
				if math.Abs(v.starts[n]-float64(starts[n])) > 1 {
					t.Errorf("segment %d's keyframe presented at %.3f ms, planned %d ms", n, v.starts[n], starts[n])
				}
			}
			if math.Abs(v.start-a.start) > frame {
				t.Errorf("video starts at %.3f ms, audio at %.3f ms", v.start, a.start)
			}
			if math.Abs(v.end-a.end) > frame {
				t.Errorf("video ends at %.3f ms, audio at %.3f ms", v.end, a.end)
			}
		})
	}
}

// probeBFrameDelay returns how far, in ms, the source's first video packet
// is decoded before it is presented: positive with B-frames. Matroska does
// not store decoding times, so for it the reorder is read from the order
// of presentation times instead.
func probeBFrameDelay(t *testing.T, file string) float64 {
	t.Helper()
	out, err := exec.Command("ffprobe", "-v", "error", "-select_streams", "0", "-read_intervals", "%+#8",
		"-show_entries", "packet=pts_time,dts_time", "-of", "csv=p=0", file).Output()
	if err != nil {
		t.Fatalf("ffprobe: %v", err)
	}
	var pts []float64
	for _, l := range strings.Fields(string(out)) {
		f := strings.Split(l, ",")
		p, err := strconv.ParseFloat(f[0], 64)
		if err != nil {
			continue
		}
		if len(f) > 1 {
			if d, err := strconv.ParseFloat(f[1], 64); err == nil && len(pts) == 0 && d < p {
				return (p - d) * 1000
			}
		}
		pts = append(pts, p)
	}
	for i := 1; i < len(pts); i++ {
		if pts[i] < pts[i-1] {
			return (pts[i-1] - pts[i]) * 1000
		}
	}
	return 0
}
