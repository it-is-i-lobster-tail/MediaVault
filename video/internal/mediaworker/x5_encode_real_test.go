package mediaworker

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"math/bits"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Real libx265 encodes of encoded download jobs (worker.HLSVideoHEVC),
// held to the transcode contract (an IDR frame at every planned start and
// nowhere else, runs that splice, one init for every run) and to what the
// playlist promises (the CODECS string, the range, HDR10 metadata kept).

// encodeTestPreset keeps the real encodes quick; the preset reaches
// nothing the checks look at.
const encodeTestPreset = "ultrafast"

// encodeRequest is an encoded download job for stream 0 of rel.
func encodeRequest(rel string, starts []int64, w, h, maxRate, crf int, rng string) worker.HLSJobRequest {
	return worker.HLSJobRequest{Root: "films", Path: rel, Kind: worker.HLSKindVideo, Stream: 0, SegmentStartsMS: starts,
		Download: true,
		Video: &worker.HLSVideo{Mode: worker.HLSVideoHEVC, Width: w, Height: h, MaxRate: maxRate, CRF: crf,
			Range: rng, Preset: encodeTestPreset}}
}

// hvcCCodecs reads the RFC 6381 CODECS string from an init segment's hvcC,
// as ISO/IEC 14496-15 Annex E spells it.
func hvcCCodecs(t *testing.T, init []byte) string {
	t.Helper()
	i := bytes.Index(init, []byte("hvcC"))
	if i < 0 || len(init) < i+4+13 {
		t.Fatal("init segment without hvcC")
	}
	c := init[i+4:]
	space, tier, profile := c[1]>>6, (c[1]>>5)&1, c[1]&0x1f
	compat := bits.Reverse32(binary.BigEndian.Uint32(c[2:6]))
	cons := slices.Clone(c[6:12])
	for len(cons) > 0 && cons[len(cons)-1] == 0 {
		cons = cons[:len(cons)-1]
	}
	s := "hvc1."
	if space > 0 {
		s += string(rune('A' + space - 1))
	}
	s += fmt.Sprintf("%d.%X.", profile, compat)
	if tier == 1 {
		s += "H"
	} else {
		s += "L"
	}
	s += fmt.Sprint(int(c[12]))
	for _, b := range cons {
		s += fmt.Sprintf(".%X", b)
	}
	return s
}

// encodeFetchedFile writes the rendition as a player reads it.
func encodeFetchedFile(t *testing.T, f tcFetched) string {
	t.Helper()
	file := filepath.Join(t.TempDir(), "rendition.mp4")
	if err := os.WriteFile(file, slices.Concat(append([][]byte{f.init}, f.segs...)...), 0o644); err != nil {
		t.Fatal(err)
	}
	return file
}

// checkEncodeOutput holds a fetched encoded job to the contract: frames,
// timing and IDR placement as for a transcode, the stream as the request
// and the playlist say.
func checkEncodeOutput(t *testing.T, f tcFetched, req worker.HLSJobRequest, frames int, frameMS float64, fps float64) {
	t.Helper()
	v := req.Video
	starts := req.SegmentStartsMS
	tr := isoTrackOf(t, f.init)
	// Presentation starts at the first segment's first picture: no delay
	// (an empty edit, which AVFoundation would apply to the whole
	// rendition) and no offset.
	if tr.emptyEdits != 0 || tr.editStart != 0 {
		t.Errorf("init's edit list: %d empty edits, media start %d; want neither", tr.emptyEdits, tr.editStart)
	}
	if !bytes.Contains(f.init, canonicalElst) {
		t.Error("init's edit list is not the canonical one")
	}
	total := 0
	prevLast := math.NaN()
	for n, seg := range f.segs {
		ss := isoSamples(t, tr, seg)
		total += len(ss)
		start, _ := isoSpan(ss)
		heads := isoFirstSampleNALHeaders(t, seg)
		idr := false
		for _, h := range heads {
			typ := (h >> 1) & 0x3f
			idr = idr || typ == 19 || typ == 20
		}
		if !idr {
			t.Errorf("segment %d does not begin with an IDR picture (NAL headers %x)", n, heads)
		}
		if first := ss[0].pts; first != start || first < float64(starts[n])-0.5 || first >= float64(starts[n])+frameMS+0.5 {
			t.Errorf("segment %d: first frame at %.3f ms (earliest %.3f), planned %d", n, first, start, starts[n])
		}
		last := math.Inf(-1)
		for _, s := range ss {
			last = math.Max(last, s.pts)
		}
		if n > 0 {
			if step := start - prevLast; step < 0.5 || step > frameMS+0.5 {
				t.Errorf("segments %d and %d: %.3f ms between them", n-1, n, step)
			}
		}
		prevLast = last
		// The VBV bound the playlist's BANDWIDTH rests on: a segment of
		// d seconds holds at most MaxRate*d + the buffer, plus the
		// fragment's boxes.
		d := 6.0
		if n+1 < len(starts) {
			d = float64(starts[n+1]-starts[n]) / 1000
		} else {
			d = (last - start + frameMS) / 1000
		}
		bound := float64(v.MaxRate)*d + float64(worker.EncodeBufSize(v.MaxRate))
		if got := float64(len(seg)) * 8; got > bound*1.03+8*4096 {
			t.Errorf("segment %d: %.0f bits over the VBV bound %.0f", n, got, bound)
		}
	}
	if total != frames {
		t.Errorf("segments hold %d frames, the source %d", total, frames)
	}

	profile, pixFmt := worker.HEVCMain, "yuv420p"
	if v.Range != worker.HLSRangeSDR {
		profile, pixFmt = worker.HEVCMain10, "yuv420p10le"
	}
	level := worker.PickHEVCLevel(v.Width, v.Height, fps, v.MaxRate, worker.EncodeBufSize(v.MaxRate))
	if got, want := hvcCCodecs(t, f.init), worker.HEVCCodecs(profile, level); got != want {
		t.Errorf("init's hvcC says CODECS %s, the playlist would say %s", got, want)
	}
	if !bytes.Contains(f.init, []byte("hvc1")) {
		t.Error("sample entry is not hvc1")
	}
	file := encodeFetchedFile(t, f)
	out := mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries",
		"stream=codec_name,profile,pix_fmt,width,height,sample_aspect_ratio,color_transfer,color_primaries,color_space", "-of", "json", file)
	var pr struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(out, &pr); err != nil || len(pr.Streams) != 1 {
		t.Fatalf("ffprobe on the rendition: %v %s", err, out)
	}
	st := pr.Streams[0]
	want := map[string]any{"codec_name": "hevc", "pix_fmt": pixFmt, "width": float64(v.Width), "height": float64(v.Height), "sample_aspect_ratio": "1:1"}
	switch v.Range {
	case worker.HLSRangePQ:
		want["color_transfer"], want["color_primaries"], want["color_space"] = "smpte2084", "bt2020", "bt2020nc"
	case worker.HLSRangeHLG:
		want["color_transfer"], want["color_primaries"], want["color_space"] = "arib-std-b67", "bt2020", "bt2020nc"
	}
	for k, w := range want {
		if st[k] != w {
			t.Errorf("rendition %s = %v, want %v", k, st[k], w)
		}
	}
	// IDR pictures only where planned: as many keyframes as segments.
	pk := mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=flags", "-of", "csv=p=0", file)
	if k := strings.Count(string(pk), "K"); k != len(starts) {
		t.Errorf("%d keyframes in the rendition, %d segments planned", k, len(starts))
	}
	cmd := exec.Command("ffmpeg", "-nostdin", "-hide_banner", "-v", "error", "-i", file, "-f", "null", "-")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil || stderr.Len() > 0 {
		t.Errorf("the rendition does not decode cleanly: %v %s", err, stderr.String())
	}
}

// frameSideData is the ffprobe reading of the first frame's side data
// that the worker makes (encodeProbeArgs), of a file by path.
func frameSideData(file string) []string {
	return []string{"-v", "error", "-select_streams", "0", "-read_intervals", "%+#1",
		"-show_entries", "frame=stream_index:side_data", "-of", "json", file}
}

// encodeEnv is a worker that encodes downloads, or the test skips.
func encodeEnv(t *testing.T, mod func(*Config)) *env {
	t.Helper()
	needEncoders(t, "libx265", "libx264")
	e := newEnv(t, mod)
	if !e.srv.x265 {
		t.Skip("this ffmpeg's libx265 failed the start-up check")
	}
	return e
}

// encodeSource makes an SDR source of secs seconds at size, 25 fps.
func encodeSource(e *env, name, size, secs string) {
	e.genFile(name, append(x3Lavfi(size, "25", secs), "-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "ultrafast", "-g", "50")...)
}

func TestEncodeLevelsReal(t *testing.T) {
	e := encodeEnv(t, nil)
	encodeSource(e, "sdr1080.mp4", "1920x1080", "13")
	frames := sourceFrames(t, filepath.Join(e.root, "sdr1080.mp4"))
	starts := uniformPlan(13_000, 6000)
	for i, c := range []struct {
		name          string
		w, h, rate    int
		crf           int
		order         []int
		wantLevelName string
	}{
		{"medium", 1920, 1080, 10_000_000, 19, nil, "4.1"},
		// The low level, fetched from the end first: the run that starts
		// at segment 1 and the one that passes through it splice.
		{"low", 1280, 720, 5_000_000, 19, []int{1, 0}, "3.1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			e.t = t
			req := encodeRequest("sdr1080.mp4", starts, c.w, c.h, c.rate, c.crf, worker.HLSRangeSDR)
			f := e.fetchTranscode(testJobID(500+i), req, c.order)
			if got := worker.HEVCLevelName(worker.PickHEVCLevel(c.w, c.h, 25, c.rate, worker.EncodeBufSize(c.rate))); got != c.wantLevelName {
				t.Errorf("level %s, want %s", got, c.wantLevelName)
			}
			checkEncodeOutput(t, f, req, frames, 40, 25)
		})
	}
}

// TestEncodeHighReal encodes the high level's picture (2160 lines) of a
// short 4K source.
func TestEncodeHighReal(t *testing.T) {
	if testing.Short() {
		t.Skip("-short: a 4K encode")
	}
	e := encodeEnv(t, nil)
	encodeSource(e, "sdr2160.mp4", "3840x2160", "3")
	starts := []int64{0}
	req := encodeRequest("sdr2160.mp4", starts, 3840, 2160, 25_000_000, 20, worker.HLSRangeSDR)
	f := e.fetchTranscode(testJobID(510), req, nil)
	checkEncodeOutput(t, f, req, sourceFrames(t, filepath.Join(e.root, "sdr2160.mp4")), 40, 25)
}

// hdr10Master is the fixtures' mastering display (tools/fixtures).
const hdr10Master = "G(13250,34500)B(7500,3000)R(34000,16000)WP(15635,16450)L(10000000,1)"

// hdrSource makes a 10-bit HEVC source of 13 s: PQ with HDR10 static
// metadata in its SEI, or HLG.
func hdrSource(e *env, name string, pq bool) {
	params := "repeat-headers=1:colorprim=bt2020:colormatrix=bt2020nc:keyint=50"
	trc := "arib-std-b67"
	if pq {
		trc = "smpte2084"
		params += ":transfer=smpte2084:hdr10=1:master-display=" + hdr10Master + ":max-cll=1000,400"
	} else {
		params += ":transfer=arib-std-b67"
	}
	e.genFile(name, append(x3Lavfi("640x360", "25", "13"),
		"-pix_fmt", "yuv420p10le", "-c:v", "libx265", "-preset", "ultrafast", "-x265-params", params,
		"-colorspace", "bt2020nc", "-color_primaries", "bt2020", "-color_trc", trc, "-color_range", "tv")...)
}

func TestEncodeHDR10Real(t *testing.T) {
	e := encodeEnv(t, nil)
	hdrSource(e, "pq.mkv", true)
	file := filepath.Join(e.root, "pq.mkv")
	starts := uniformPlan(13_000, 6000)
	req := encodeRequest("pq.mkv", starts, 640, 360, 5_000_000, 19, worker.HLSRangePQ)
	f := e.fetchTranscode(testJobID(520), req, []int{1, 0})
	checkEncodeOutput(t, f, req, sourceFrames(t, file), 40, 25)

	// The static metadata, as a player's decoder reports it, is the
	// source's, on the first frame of every segment (in the init's
	// parameter sets, so any segment decoded after the init has it).
	src := parseHDRMetadata(mustOutput(t, "ffprobe", frameSideData(file)...))
	if !src.HasDisplay || !src.HasLight {
		t.Fatalf("fixture without HDR10 metadata: %+v", src)
	}
	for n := range f.segs {
		one := encodeFetchedFile(t, tcFetched{init: f.init, segs: [][]byte{f.segs[n]}})
		got := parseHDRMetadata(mustOutput(t, "ffprobe", frameSideData(one)...))
		if got != src {
			t.Errorf("segment %d: HDR10 metadata %+v, the source's %+v", n, got, src)
		}
	}

	// Asking for another range than the source's is refused.
	bad := encodeRequest("pq.mkv", starts, 640, 360, 5_000_000, 19, worker.HLSRangeSDR)
	wantCode(t, "SDR of a PQ source", e.createJob(testJobID(521), bad), 422, worker.CodeUnsupported)
}

func TestEncodeHLGReal(t *testing.T) {
	e := encodeEnv(t, nil)
	hdrSource(e, "hlg.mp4", false)
	file := filepath.Join(e.root, "hlg.mp4")
	starts := uniformPlan(13_000, 6000)
	req := encodeRequest("hlg.mp4", starts, 640, 360, 5_000_000, 19, worker.HLSRangeHLG)
	f := e.fetchTranscode(testJobID(530), req, nil)
	checkEncodeOutput(t, f, req, sourceFrames(t, file), 40, 25)
	md := parseHDRMetadata(mustOutput(t, "ffprobe", frameSideData(encodeFetchedFile(t, f))...))
	if md != (hdrMetadata{}) {
		t.Errorf("HLG output carries HDR10 metadata: %+v", md)
	}
}

// TestEncodeSharedTimeline: an encoded video job and a converted audio job
// of one grant cut on the same plan start their segments at the same
// times.
func TestEncodeSharedTimeline(t *testing.T) {
	e := encodeEnv(t, nil)
	e.genFile("av.mp4", append(append(x3Lavfi("640x360", "25", "13"), "-f", "lavfi", "-i", "sine=frequency=440:duration=13"),
		"-pix_fmt", "yuv420p", "-c:v", "libx264", "-preset", "ultrafast", "-c:a", "aac", "-shortest")...)
	starts := uniformPlan(13_000, 6000)
	group := testJobID(549)
	vreq := encodeRequest("av.mp4", starts, 640, 360, 5_000_000, 19, worker.HLSRangeSDR)
	vreq.Group = group
	areq := worker.HLSJobRequest{Root: "films", Path: "av.mp4", Kind: worker.HLSKindAudio, Stream: 1, SegmentStartsMS: starts,
		Download: true, Group: group, Audio: &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}}
	vf := e.fetchTranscode(testJobID(540), vreq, nil)
	af := e.fetchTranscode(testJobID(541), areq, nil)
	vt, at := isoTrackOf(t, vf.init), isoTrackOf(t, af.init)
	for n := range starts {
		vs, _ := isoSpan(isoSamples(t, vt, vf.segs[n]))
		as := isoSamples(t, at, af.segs[n])
		if math.Abs(vs-float64(starts[n])) > 40.5 || math.Abs(as[0].pts-float64(starts[n])) > 25 {
			t.Errorf("segment %d: video at %.3f, audio at %.3f, planned %d", n, vs, as[0].pts, starts[n])
		}
	}
}

// TestEncodeSlowSegmentIsBusy: an encoded segment not finished within the
// segment wait is answered busy (the encode goes on; cuemarkd holds the
// downloader and asks again), never a timeout verdict, and the encode is
// not counted as stuck by the player's no-progress limit.
func TestEncodeSlowSegmentIsBusy(t *testing.T) {
	e := encodeEnv(t, func(c *Config) { c.HLSSegmentWait = 20 * time.Millisecond })
	encodeSource(e, "slow.mp4", "1920x1080", "13")
	req := encodeRequest("slow.mp4", uniformPlan(13_000, 6000), 1920, 1080, 10_000_000, 19, worker.HLSRangeSDR)
	id := testJobID(540)
	if r := e.jsonDo(http.MethodPut, worker.PathHLSJobs+"/"+id, req); r.Code != http.StatusCreated && r.Code != http.StatusOK {
		t.Fatalf("create: %d %s", r.Code, r.Body)
	}
	r := e.do(http.MethodGet, worker.PathHLSJobs+"/"+id+"/segments/1", "", nil)
	if r.Code != http.StatusServiceUnavailable || r.errCode() != worker.CodeBusy || !strings.Contains(string(r.Body), "still encoding") {
		t.Fatalf("first ask: %d %s", r.Code, r.Body)
	}
	if runtime.GOOS == "linux" {
		// The encode runs below live transcodes' priority.
		nices := childNices(t, "ffmpeg")
		if len(nices) == 0 {
			t.Fatal("no ffmpeg child while the segment is encoding")
		}
		for _, n := range nices {
			if n != encodeNice {
				t.Errorf("encode ffmpeg nice %d, want %d", n, encodeNice)
			}
		}
	}
	deadline := time.Now().Add(5 * time.Minute)
	for {
		r = e.do(http.MethodGet, worker.PathHLSJobs+"/"+id+"/segments/1", "", nil)
		if r.Code == http.StatusOK {
			break
		}
		if r.errCode() != worker.CodeBusy || time.Now().After(deadline) {
			t.Fatalf("asking again: %d %s", r.Code, r.Body)
		}
		time.Sleep(200 * time.Millisecond)
	}
	if len(r.Body) == 0 {
		t.Error("empty segment")
	}
}

// childNices is the nice value of each child of the test process named
// comm, read from /proc (Linux).
func childNices(t *testing.T, comm string) []int {
	t.Helper()
	dirs, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var nices []int
	for _, d := range dirs {
		b, err := os.ReadFile(filepath.Join("/proc", d.Name(), "stat"))
		if err != nil {
			continue
		}
		// pid (comm) state ppid ...; comm may hold spaces, so split after
		// its closing parenthesis.
		st := string(b)
		open, end := strings.IndexByte(st, '('), strings.LastIndexByte(st, ')')
		if open < 0 || end < open || st[open+1:end] != comm {
			continue
		}
		f := strings.Fields(st[end+1:])
		// f[0] is state, f[1] ppid, f[16] nice (field 19 of stat).
		if len(f) < 17 || f[1] != strconv.Itoa(os.Getpid()) {
			continue
		}
		n, err := strconv.Atoi(f[16])
		if err != nil {
			t.Fatal(err)
		}
		nices = append(nices, n)
	}
	return nices
}
