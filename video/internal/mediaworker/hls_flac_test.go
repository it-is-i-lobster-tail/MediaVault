package mediaworker

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// flacClip is a 30 s H.264 clip whose one audio track goes to FLAC.
type flacClip struct {
	name string
	// encoder must be in this ffmpeg for the clip to be made.
	encoder string
	// audio are the ffmpeg arguments making and encoding the audio input.
	audio []string
	// want: the FLAC rendition's sample rate, channels and bit depth.
	rate, channels, bits int
	// lossless: the rendition decodes to exactly the source's samples.
	lossless bool
}

var flacClips = []flacClip{
	{
		name: "pcm71.mkv", encoder: "pcm_s24le",
		audio: []string{"-f", "lavfi", "-i", "aevalsrc=exprs=0.4*sin(2*PI*220*t)|0.4*sin(2*PI*330*t)|0.4*sin(2*PI*440*t)|0.2*sin(2*PI*55*t)|" +
			"0.4*sin(2*PI*550*t)|0.4*sin(2*PI*660*t)|0.4*sin(2*PI*770*t)|0.4*sin(2*PI*880*t):s=96000:d=30:c=7.1",
			"-c:a", "pcm_s24le"},
		rate: 96000, channels: 8, bits: 24, lossless: true,
	},
	{
		name: "pcm16.mkv", encoder: "pcm_s16le",
		audio: []string{"-f", "lavfi", "-i", "aevalsrc=exprs=0.4*sin(2*PI*440*t)|0.4*sin(2*PI*660*t):s=44100:d=30:c=stereo",
			"-c:a", "pcm_s16le"},
		rate: 44100, channels: 2, bits: 16, lossless: true,
	},
	{
		name: "truehd.mkv", encoder: "truehd",
		audio: []string{"-f", "lavfi", "-i", "aevalsrc=exprs=0.4*sin(2*PI*220*t)|0.4*sin(2*PI*330*t)|0.4*sin(2*PI*440*t)|0.2*sin(2*PI*55*t)|" +
			"0.4*sin(2*PI*550*t)|0.4*sin(2*PI*660*t):s=48000:d=30:c=5.1(side)",
			"-c:a", "truehd", "-sample_fmt", "s32p", "-strict", "-2"},
		rate: 48000, channels: 6, bits: 24, lossless: true,
	},
	{
		name: "dts.mkv", encoder: "dca",
		audio: []string{"-f", "lavfi", "-i", "aevalsrc=exprs=0.4*sin(2*PI*220*t)|0.4*sin(2*PI*330*t)|0.4*sin(2*PI*440*t)|0.2*sin(2*PI*55*t)|" +
			"0.4*sin(2*PI*550*t)|0.4*sin(2*PI*660*t):s=48000:d=30:c=5.1(side)",
			"-c:a", "dca", "-strict", "-2"},
		rate: 48000, channels: 6, bits: 24,
	},
}

// TestHLSFLAC converts lossless and DTS sources to FLAC renditions: the
// source's rate, channels and bit depth are kept, PCM and TrueHD come out
// sample for sample, and the init segment is the same whichever segment a
// run starts at (the STREAMINFO fields the muxer fills in afterwards are
// cleared).
func TestHLSFLAC(t *testing.T) {
	needEncoders(t, "libx264", "flac")
	have := map[string]bool{}
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); err == nil {
		have = parseComponentList(out)
	}
	e := newEnv(t, nil)
	for ci, c := range flacClips {
		t.Run(c.name, func(t *testing.T) {
			e.t = t
			if !have[c.encoder] {
				t.Skipf("ffmpeg lacks the %s encoder", c.encoder)
			}
			// The audio codec options follow the maps.
			in, codec := splitAudioArgs(c.audio)
			args := append([]string{"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=30"}, in...)
			args = append(args, "-map", "0:v", "-map", "1:a",
				"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0")
			args = append(args, codec...)
			src := e.genFile(c.name, args...)
			kf := e.keyframes(c.name, 0)
			starts := planSegments(kf.TimesMS, 6000)
			if len(starts) != 5 {
				t.Fatalf("plan %v, want 5 segments of 6 s", starts)
			}
			req := worker.HLSJobRequest{Root: "films", Path: c.name, Kind: worker.HLSKindAudio, Stream: 1,
				Audio: &worker.HLSAudio{Mode: worker.HLSAudioFLAC}, SegmentStartsMS: starts}

			// One run from the start, read in order.
			seq := hlsRendition{id: testJobID(10*ci + 1), starts: starts, durMS: kf.DurationMS}
			if r := e.createJob(seq.id, req); r.Code != 200 {
				t.Fatalf("create: %d %s", r.Code, r.Body)
			}
			defer e.do("DELETE", jobPath(seq.id), "", nil)
			e.renditionPackets(t, seq, 4608*1000/float64(c.rate)) // ffprobe reads it without a complaint
			rend := e.renditionFile(t, seq)

			// Runs that start late: the worker fails a job whose runs write
			// different init segments, and the init is the first job's.
			late := testJobID(10*ci + 2)
			if r := e.createJob(late, req); r.Code != 200 {
				t.Fatalf("create: %d %s", r.Code, r.Body)
			}
			defer e.do("DELETE", jobPath(late), "", nil)
			for _, n := range []int{3, 1, 4, 0} {
				if r := e.segment(late, n); r.Code != 200 {
					t.Fatalf("late run: segment %d: %d %s", n, r.Code, r.Body)
				}
			}
			a, b := e.initSeg(seq.id), e.initSeg(late)
			if a.Code != 200 || b.Code != 200 || !bytes.Equal(a.Body, b.Body) {
				t.Errorf("init segments differ between runs (%d, %d)", a.Code, b.Code)
			}

			var pr struct {
				Streams []struct {
					CodecName        string `json:"codec_name"`
					SampleRate       string `json:"sample_rate"`
					Channels         int    `json:"channels"`
					BitsPerRawSample string `json:"bits_per_raw_sample"`
				} `json:"streams"`
			}
			out := mustOutput(t, "ffprobe", "-v", "error", "-print_format", "json", "-show_streams", rend)
			if err := json.Unmarshal(out, &pr); err != nil || len(pr.Streams) != 1 {
				t.Fatalf("ffprobe on the rendition: %v %s", err, out)
			}
			s := pr.Streams[0]
			if s.CodecName != "flac" || s.SampleRate != strconv.Itoa(c.rate) || s.Channels != c.channels || s.BitsPerRawSample != strconv.Itoa(c.bits) {
				t.Errorf("rendition is %s %s Hz %d ch %s bits, want flac %d Hz %d ch %d bits",
					s.CodecName, s.SampleRate, s.Channels, s.BitsPerRawSample, c.rate, c.channels, c.bits)
			}
			if !c.lossless {
				return
			}
			pcm := func(f string, stream string) []byte {
				fmtName := "s32le"
				if c.bits == 16 {
					fmtName = "s16le"
				}
				return mustOutput(t, "ffmpeg", "-nostdin", "-v", "error", "-i", f, "-map", stream, "-t", "25",
					"-f", fmtName, "-c:a", "pcm_"+fmtName, "pipe:1")
			}
			got, want := pcm(rend, "0:0"), pcm(src, "0:1")
			if len(want) == 0 || !bytes.Equal(got, want) {
				t.Errorf("rendition samples differ from the source's (%d and %d bytes)", len(got), len(want))
			}
		})
	}
}

// splitAudioArgs separates a flacClip's input arguments from its codec
// options (from the first -c:a on).
func splitAudioArgs(a []string) (in, codec []string) {
	for i, x := range a {
		if x == "-c:a" {
			return a[:i], a[i:]
		}
	}
	return a, nil
}

// renditionFile writes init and every segment of a job to one file.
func (e *env) renditionFile(t *testing.T, r hlsRendition) string {
	t.Helper()
	var all bytes.Buffer
	ir := e.initSeg(r.id)
	if ir.Code != 200 {
		t.Fatalf("init: %d %s", ir.Code, ir.Body)
	}
	all.Write(ir.Body)
	for n := range r.starts {
		sr := e.segment(r.id, n)
		if sr.Code != 200 {
			t.Fatalf("segment %d: %d %s", n, sr.Code, sr.Body)
		}
		all.Write(sr.Body)
	}
	f := filepath.Join(t.TempDir(), "rendition.mp4")
	if err := os.WriteFile(f, all.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return f
}
