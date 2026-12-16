package mediaworker

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// renditionStream is ffprobe's view of a rendition's one stream.
type renditionStream struct {
	CodecName string `json:"codec_name"`
	Channels  int    `json:"channels"`
	NbFrames  string `json:"nb_read_packets"`
}

func probeRendition(t *testing.T, f string) renditionStream {
	t.Helper()
	var pr struct {
		Streams []renditionStream `json:"streams"`
	}
	out := mustOutput(t, "ffprobe", "-v", "error", "-count_packets", "-print_format", "json", "-show_streams", f)
	if err := json.Unmarshal(out, &pr); err != nil || len(pr.Streams) != 1 {
		t.Fatalf("ffprobe on the rendition: %v %s", err, out)
	}
	return pr.Streams[0]
}

// TestHLSCopyOpus: an Opus 5.1 track (channel mapping family 1) is
// copied into an fMP4 rendition. As with AAC, the packet that straddles
// zero (it holds the 312 samples of priming) is left out, since an MP4
// fragment cannot place it before zero; every other packet is kept.
func TestHLSCopyOpus(t *testing.T) {
	needEncoders(t, "libx264", "libopus")
	e := newEnv(t, nil)
	e.genFile("opus.mkv", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=30",
		"-f", "lavfi", "-i", "aevalsrc=exprs=0.4*sin(2*PI*220*t)|0.4*sin(2*PI*330*t)|0.4*sin(2*PI*440*t)|0.2*sin(2*PI*55*t)|"+
			"0.4*sin(2*PI*550*t)|0.4*sin(2*PI*660*t):s=48000:d=30:c=5.1",
		"-map", "0:v", "-map", "1:a",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a", "libopus", "-b:a", "256k", "-mapping_family", "1")
	kf := e.keyframes("opus.mkv", 0)
	starts := planSegments(kf.TimesMS, 6000)
	r := hlsRendition{id: testJobID(1), starts: starts, durMS: kf.DurationMS}
	req := worker.HLSJobRequest{Root: "films", Path: "opus.mkv", Kind: worker.HLSKindAudio, Stream: 1,
		Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}, SegmentStartsMS: starts}
	if res := e.createJob(r.id, req); res.Code != 200 {
		t.Fatalf("create: %d %s", res.Code, res.Body)
	}
	defer e.do("DELETE", jobPath(r.id), "", nil)
	if pk := e.renditionPackets(t, r, 20); len(pk) == 0 || pk[0][0] < 0 || pk[0][0] > 20 {
		t.Fatalf("first packet at %v ms", pk)
	}
	s := probeRendition(t, e.renditionFile(t, r))
	srcOut := mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "a", "-count_packets", "-show_entries", "stream=nb_read_packets", "-of", "csv=p=0", e.root+"/opus.mkv")
	src, _ := strconv.Atoi(strings.TrimSpace(string(srcOut)))
	if s.CodecName != "opus" || s.Channels != 6 || s.NbFrames != strconv.Itoa(src-1) {
		t.Fatalf("rendition %+v, source packets %d", s, src)
	}
}

// TestHLSCopyMPEG4: MPEG-4 Part 2 video with B-frames in AVI (Xvid's
// usual home, with no presentation times for its B-frames) is copied
// into fMP4 renditions that start at their planned keyframes, every
// frame kept.
func TestHLSCopyMPEG4(t *testing.T) {
	needEncoders(t, "mpeg4")
	e := newEnv(t, nil)
	e.genFile("xvid.avi", "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25:duration=30",
		"-c:v", "mpeg4", "-vtag", "XVID", "-q:v", "5", "-bf", "2", "-g", "50", "-sc_threshold", "1000000000")
	kf := e.keyframes("xvid.avi", 0)
	starts := planSegments(kf.TimesMS, 6000)
	if len(starts) < 3 {
		t.Fatalf("plan %v from keyframes %v", starts, kf.TimesMS)
	}
	r := hlsRendition{id: testJobID(2), starts: starts, durMS: kf.DurationMS}
	req := worker.HLSJobRequest{Root: "films", Path: "xvid.avi", Kind: worker.HLSKindVideo, Stream: 0, SegmentStartsMS: starts}
	if res := e.createJob(r.id, req); res.Code != 200 {
		t.Fatalf("create: %d %s", res.Code, res.Body)
	}
	defer e.do("DELETE", jobPath(r.id), "", nil)
	// Each segment starts at its planned keyframe, read in a jumbled
	// order so that runs start late too.
	ns := []int{len(starts) - 1, 1, 0}
	for n := 2; n < len(starts)-1; n++ {
		ns = append(ns, n)
	}
	e.checkSegments(r.id, starts, 1, ns...)
	if s := probeRendition(t, e.renditionFile(t, r)); s.CodecName != "mpeg4" || s.NbFrames != "750" {
		t.Fatalf("rendition %+v, want 750 mpeg4 frames", s)
	}
}

// TestProbeBFrames: the probe says whether video has B-frames, which
// decides whether cuemarkd copies MPEG-4 Part 2.
func TestProbeBFrames(t *testing.T) {
	needEncoders(t, "mpeg4")
	e := newEnv(t, nil)
	for name, bf := range map[string]string{"bf0.avi": "0", "bf2.avi": "2"} {
		e.genFile(name, "-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25:duration=2", "-c:v", "mpeg4", "-vtag", "DIVX", "-bf", bf)
		v := e.probeResult(name).Video
		if len(v) != 1 || v[0].BFrames == nil || *v[0].BFrames != (bf != "0") {
			t.Errorf("%s: b_frames %v", name, v)
		}
	}
}
