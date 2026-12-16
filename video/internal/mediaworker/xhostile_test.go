package mediaworker

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// xLeakMarkers must never appear in an error message: they are what a
// path, a file name or ffmpeg's stderr looks like.
var xLeakMarkers = []string{
	"/", "\\", "dev/fd", "proc/self", ".mkv", ".mp4", ".ts", ".srt", "hls-", "job-", "run-", "seg-",
	"Invalid data", "moov", "atom", "ffmpeg version", "libav", "Error while", "Unknown", "Stream #", "Input #",
	"matroska", "mov,mp4", "Segmentation", "signal", "exit status", "0x",
}

// xCheckErrorBody: a non-2xx answer has a stable code and a short fixed
// message that carries nothing from the file, the paths or the child.
func xCheckErrorBody(t *testing.T, e *env, what string, r resp, seen map[string]bool) {
	t.Helper()
	if r.Code/100 == 2 {
		return
	}
	var eb worker.ErrorBody
	if err := json.Unmarshal(r.Body, &eb); err != nil || eb.Code == "" {
		t.Errorf("%s: %d body is not an error body: %.200s", what, r.Code, r.Body)
		return
	}
	seen[strconv.Itoa(r.Code)+" "+eb.Code+": "+eb.Message] = true
	for _, bad := range append([]string{e.root, e.scratch, e.outside}, xLeakMarkers...) {
		if strings.Contains(eb.Message, bad) {
			t.Errorf("%s: error message %q contains %q", what, eb.Message, bad)
		}
	}
	if len(eb.Message) > 200 {
		t.Errorf("%s: error message is %d bytes", what, len(eb.Message))
	}
	if r.Code == 500 || r.Code == 504 {
		t.Errorf("%s: %d %s %q: a verdict on the file should not be internal or timeout", what, r.Code, eb.Code, eb.Message)
	}
}

// xFixtures writes hostile files into the root and returns their names.
func xFixtures(t *testing.T, e *env) []string {
	t.Helper()
	var names []string
	add := func(rel string, data []byte) {
		e.write(rel, data)
		names = append(names, rel)
	}
	e.genAV("good.mkv", 12)
	e.genAV("good.mp4", 12)
	e.genAV("good.ts", 12)
	for _, ext := range []string{"mkv", "mp4", "ts"} {
		b, _ := os.ReadFile(filepath.Join(e.root, "good."+ext))
		for _, pct := range []int{1, 10, 50, 90, 99} {
			add("trunc"+strconv.Itoa(pct)+"."+ext, b[:len(b)*pct/100])
		}
		// Corrupt the middle: a run of garbage over the packets.
		c := append([]byte{}, b...)
		for i := len(c) / 3; i < len(c)/3+len(c)/10; i++ {
			c[i] = byte(i * 7)
		}
		add("garbled."+ext, c)
	}
	add("empty.mkv", nil)
	add("empty.mp4", nil)
	add("one.mkv", []byte{0x1a})
	add("text.mp4", []byte("this is not a video\n"))
	add("random.mkv", bytes.Repeat([]byte{0x5a, 0xa5, 0x13, 0x37}, 4096))
	// Huge declared sizes.
	be := binary.BigEndian
	ftyp := []byte{0, 0, 0, 16, 'f', 't', 'y', 'p', 'i', 's', 'o', 'm', 0, 0, 2, 0}
	hugeMoov := append(append([]byte{}, ftyp...), 0xff, 0xff, 0xff, 0xff, 'm', 'o', 'o', 'v', 0, 0, 0, 0)
	add("hugemoov.mp4", hugeMoov)
	big := make([]byte, 16)
	be.PutUint32(big, 1)
	copy(big[4:], "moov")
	be.PutUint64(big[8:], 1<<62)
	add("hugemoov64.mp4", append(append([]byte{}, ftyp...), big...))
	big2 := make([]byte, 16)
	be.PutUint32(big2, 1)
	copy(big2[4:], "mdat")
	be.PutUint64(big2[8:], 1<<62)
	add("hugemdat.mp4", append(append([]byte{}, ftyp...), big2...))
	// Nested box recursion: moov of moovs.
	nest := []byte{0, 0, 0, 8, 'm', 'o', 'o', 'v'}
	for i := 0; i < 2000; i++ {
		n := make([]byte, 8)
		be.PutUint32(n, uint32(len(nest)+8))
		copy(n[4:], "moov")
		nest = append(n, nest...)
	}
	add("nested.mp4", append(append([]byte{}, ftyp...), nest...))
	// No video at all, audio only, subtitle only, cover art only.
	e.genFile("audio.mka", "-f", "lavfi", "-i", "sine=frequency=440:duration=3", "-c:a", "flac")
	names = append(names, "audio.mka")
	e.write("only.srt", []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n\n"))
	e.genFile("subonly.mkv", "-i", filepath.Join(e.root, "only.srt"), "-c:s", "srt")
	names = append(names, "subonly.mkv")
	e.genFile("cover.mp3", "-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-f", "lavfi", "-i", "testsrc2=size=64x64:duration=1:rate=1",
		"-map", "0:a", "-map", "1:v", "-c:a", "libmp3lame", "-c:v", "mjpeg", "-disposition:v", "attached_pic", "-frames:v", "1")
	names = append(names, "cover.mp3")
	// Demuxer-in-disguise: playlists and scripts that name other files and
	// hosts.
	add("playlist.mkv", []byte("#EXTM3U\n#EXT-X-VERSION:3\n#EXTINF:1,\nfile:///etc/passwd\n#EXTINF:1,\nhttp://127.0.0.1:1/x.ts\n"))
	add("concat.mkv", []byte("ffconcat version 1.0\nfile '/etc/passwd'\nfile 'good.mkv'\n"))
	add("sdp.mp4", []byte("v=0\no=- 0 0 IN IP4 127.0.0.1\ns=x\nm=video 5004 RTP/AVP 96\nc=IN IP4 127.0.0.1\n"))
	return names
}

// TestXHostileMediaAllEndpoints runs every phase-2 endpoint over truncated,
// garbled, empty, oversized-declaration, stream-less and disguised files.
// Whatever happens: a bounded time, a verdict code that is not internal or
// timeout, a fixed message, no process and no scratch left, and no job
// left once deleted.
func TestXHostileMediaAllEndpoints(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	needEncoders(t, "libx264", "aac", "ac3", "libmp3lame", "mjpeg")
	e := newEnv(t, func(c *Config) { c.HLSSegmentWait = 10 * time.Second; c.ProbeTimeout = 20 * time.Second })
	url, hits := tripwire(t)
	_ = url
	names := xFixtures(t, e)
	seen := map[string]bool{}
	for _, name := range names {
		t0 := time.Now()
		for _, stream := range []int{0, 1} {
			what := name + " stream " + strconv.Itoa(stream)
			xCheckErrorBody(t, e, "keyframes "+what, e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: name, Stream: stream}), seen)
			xCheckErrorBody(t, e, "subtitle "+what, e.subtitle(name, intp(stream)), seen)
			for i, req := range []worker.HLSJobRequest{
				{Root: "films", Path: name, Kind: worker.HLSKindVideo, Stream: stream, SegmentStartsMS: []int64{0, 2000, 4000}},
				{Root: "films", Path: name, Kind: worker.HLSKindAudio, Stream: stream, Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}, SegmentStartsMS: []int64{0, 2000, 4000}},
				{Root: "films", Path: name, Kind: worker.HLSKindAudio, Stream: stream, Audio: &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}, SegmentStartsMS: []int64{0}},
			} {
				id := testJobID(100 + i)
				cr := e.createJob(id, req)
				xCheckErrorBody(t, e, "create "+what, cr, seen)
				if cr.Code == 200 {
					xCheckErrorBody(t, e, "init "+what, e.initSeg(id), seen)
					for n := range req.SegmentStartsMS {
						xCheckErrorBody(t, e, "segment "+what+" "+strconv.Itoa(n), e.segment(id, n), seen)
					}
				}
				e.do("DELETE", jobPath(id), "", nil)
			}
		}
		if d := time.Since(t0); d > 40*time.Second {
			t.Errorf("%s took %v for all endpoints", name, d)
		}
		e.assertScratchEmpty()
		if left := xChildren(t); len(left) > 0 {
			t.Errorf("%s: children left: %v", name, left)
		}
	}
	e.subtitle("only.srt", nil) // keep the helper used
	if n := hits.Load(); n != 0 {
		t.Errorf("worker connected to the tripwire %d times", n)
	}
	var msgs []string
	for m := range seen {
		msgs = append(msgs, m)
	}
	sort.Strings(msgs)
	t.Logf("distinct error answers over %d files:\n  %s", len(names), strings.Join(msgs, "\n  "))
}

// TestXManyStreams: a file with thousands of streams neither hangs nor
// blows up any endpoint; requests that name a stream still resolve.
func TestXManyStreams(t *testing.T) {
	if testing.Short() {
		t.Skip("-short")
	}
	needEncoders(t, "aac")
	e := newEnv(t, func(c *Config) { c.ProbeTimeout = 30 * time.Second; c.HLSSegmentWait = 20 * time.Second })
	const n = 990
	args := []string{"-f", "lavfi", "-i", "sine=frequency=440:duration=2", "-f", "lavfi", "-i", "testsrc2=size=64x64:rate=10:duration=2", "-map", "1:v"}
	for i := 0; i < n; i++ {
		args = append(args, "-map", "0:a")
	}
	args = append(args, "-c:v", "mpeg4", "-c:a", "aac", "-b:a", "8k")
	t0 := time.Now()
	e.genFile("many.mkv", args...)
	t.Logf("generated in %v", time.Since(t0))
	p := e.probe("films", "many.mkv")
	t.Logf("probe: %d (%d bytes) %.100s", p.Code, len(p.Body), p.Body)
	seen := map[string]bool{}
	for _, stream := range []int{0, 1, n / 2, n, n + 5, 100_000} {
		xCheckErrorBody(t, e, "keyframes "+strconv.Itoa(stream), e.jsonDo("POST", worker.PathKeyframes, worker.KeyframesRequest{Root: "films", Path: "many.mkv", Stream: stream}), seen)
		id := testJobID(1)
		r := e.createJob(id, worker.HLSJobRequest{Root: "films", Path: "many.mkv", Kind: worker.HLSKindAudio, Stream: stream,
			Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}, SegmentStartsMS: []int64{0}})
		xCheckErrorBody(t, e, "create "+strconv.Itoa(stream), r, seen)
		if r.Code == 200 {
			if s := e.segment(id, 0); s.Code != 200 {
				t.Errorf("stream %d segment: %d %.100s", stream, s.Code, s.Body)
			}
		}
		e.do("DELETE", jobPath(id), "", nil)
	}
	e.assertScratchEmpty()
	xNoChildren(t, "many streams")
}
