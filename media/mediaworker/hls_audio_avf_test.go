package mediaworker

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// Audio renditions with gaps, read back by ffprobe and played by
// AVFoundation. The clip's audio starts late (3 s, inside segment 0), stops
// at 7 s, resumes at 19 s (inside segment 3) and ends at 21 s, so with 6 s
// segments it has a partial first segment, a segment without audio in the
// middle, a resumption inside a segment and an empty last segment.
//
// What AVFoundation accepts (macOS 27, checked with test/e2e/avcheck):
// converted renditions filled with silence play through; a copied
// rendition with any fragment without samples does not (an empty first
// segment fails to load with CoreMedia -16042 or -16171; one in the middle
// or at the end fails once playback reaches it). So a copy job with an
// empty first or last segment is refused at create, and the copy case
// below plays a clip whose audio covers the video.
var avfFullClip = gapClip{
	name:    "full.mkv",
	args:    []string{"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=30"},
	audioMS: [][2]float64{{0, 30000}},
}
var avfGapClip = gapClip{
	name: "holes.mkv",
	args: []string{"-itsoffset", "3", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=6",
		"-af", "asetpts='if(gte(T,7),PTS+12/TB,PTS)'"},
	empty:   []int{2, 4},
	audioMS: [][2]float64{{3000, 7000}, {19000, 21000}},
}

// hlsRendition is one job of a test session, with its playlist.
type hlsRendition struct {
	id     string
	starts []int64
	durMS  int64
	// bandwidth is the variant's BANDWIDTH (video renditions); 0 means
	// 600000.
	bandwidth int
}

func (r hlsRendition) playlist() string {
	var b strings.Builder
	b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:7\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PLAYLIST-TYPE:VOD\n#EXT-X-INDEPENDENT-SEGMENTS\n#EXT-X-MAP:URI=\"init.mp4\"\n")
	for n, s := range r.starts {
		end := r.durMS
		if n+1 < len(r.starts) {
			end = r.starts[n+1]
		}
		fmt.Fprintf(&b, "#EXTINF:%.3f,\n%d.m4s\n", float64(end-s)/1000, n)
	}
	b.WriteString("#EXT-X-ENDLIST\n")
	return b.String()
}

// hlsSession serves a master playlist over a video and an audio job of the
// worker, the way MediaVault does, for a player under test.
func (e *env) hlsSession(t *testing.T, video, audio hlsRendition, audioCodecs string) *httptest.Server {
	t.Helper()
	ir := e.initSeg(video.id)
	if ir.Code != 200 {
		t.Fatalf("video init: %d %s", ir.Code, ir.Body)
	}
	avc1 := mp4Child(mp4Child(mp4Child(mp4Child(mp4Child(mp4Child(ir.Body, "moov"), "trak"), "mdia"), "minf"), "stbl"), "stsd")
	if len(avc1) < 8 {
		t.Fatal("video init has no stsd")
	}
	entry := mp4Child(avc1[8:], "avc1")
	if len(entry) < 78 {
		t.Fatal("video init has no avc1 sample entry")
	}
	avcC := mp4Child(entry[78:], "avcC")
	if len(avcC) < 4 {
		t.Fatal("video init has no avcC")
	}
	codecs := fmt.Sprintf("avc1.%02X%02X%02X,%s", avcC[1], avcC[2], avcC[3], audioCodecs)
	// The visual sample entry's width and height follow 24 bytes of
	// reserved and predefined fields.
	bw := video.bandwidth
	if bw == 0 {
		bw = 600000
	}
	res := fmt.Sprintf("%dx%d", binary.BigEndian.Uint16(entry[24:]), binary.BigEndian.Uint16(entry[26:]))
	master := "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-INDEPENDENT-SEGMENTS\n" +
		"#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"a\",NAME=\"Audio\",LANGUAGE=\"en\",DEFAULT=YES,AUTOSELECT=YES,URI=\"a/media.m3u8\"\n" +
		"#EXT-X-STREAM-INF:BANDWIDTH=" + strconv.Itoa(bw) + ",CODECS=\"" + codecs + "\",RESOLUTION=" + res + ",AUDIO=\"a\"\nv/media.m3u8\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		job := map[string]hlsRendition{"v": video, "a": audio}
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/"), "/")
		switch {
		case r.URL.Path == "/master.m3u8":
			w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
			_, _ = w.Write([]byte(master))
			return
		case len(parts) == 2:
			rend, ok := job[parts[0]]
			if !ok {
				break
			}
			var route string
			switch {
			case parts[1] == "media.m3u8":
				w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
				_, _ = w.Write([]byte(rend.playlist()))
				return
			case parts[1] == "init.mp4":
				route = jobPath(rend.id) + "/init.mp4"
			case strings.HasSuffix(parts[1], ".m4s"):
				route = jobPath(rend.id) + "/segments/" + strings.TrimSuffix(parts[1], ".m4s")
			default:
				http.NotFound(w, r)
				return
			}
			r2 := r.Clone(r.Context())
			r2.URL.Path = route
			e.srv.ServeHTTP(w, r2)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// avcheckBinary builds test/e2e/avcheck (or takes $AVCHECK), skipping
// where AVFoundation is not available.
func avcheckBinary(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("AVFoundation needs macOS")
	}
	if testing.Short() {
		t.Skip("-short: not building the AVFoundation checker")
	}
	if bin := os.Getenv("AVCHECK"); bin != "" {
		return bin
	}
	if _, err := exec.LookPath("swiftc"); err != nil {
		t.Skip("swiftc not installed")
	}
	src, _ := filepath.Abs(filepath.Join("..", "..", "video", "test", "e2e", "avcheck", "avcheck.swift"))
	bin := filepath.Join(t.TempDir(), "avcheck")
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	if out, err := exec.CommandContext(ctx, "swiftc", "-O", src, "-o", bin).CombinedOutput(); err != nil {
		t.Skipf("cannot build avcheck: %v\n%s", err, out)
	}
	return bin
}

// renditionPackets concatenates init and every segment of a job, as a
// player reads them, and lists the packets ffprobe finds (pts and duration
// in ms). ffprobe must read the stream without a complaint. frameMS is the
// codec's frame duration, used for the first packet when ffprobe gives it
// none: ffprobe 6.1 does that for these fragmented renditions, and gives
// FLAC in fragmented MP4 no durations at all; later versions give every
// one. So the first packet alone, or every packet, may lack a duration and
// then counts as one frame; anything else is an error.
func (e *env) renditionPackets(t *testing.T, r hlsRendition, frameMS float64) [][2]float64 {
	t.Helper()
	f := e.renditionFile(t, r)
	cmd := exec.Command("ffprobe", "-v", "error", "-show_entries", "packet=pts_time,duration_time", "-of", "csv=p=0", f)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil || stderr.Len() > 0 {
		t.Fatalf("ffprobe on the rendition: %v\n%s", err, stderr.Bytes())
	}
	var pk [][2]float64
	missing := 0
	for i, line := range strings.Fields(string(out)) {
		fs := strings.Split(line, ",")
		pts, err1 := strconv.ParseFloat(fs[0], 64)
		dur, err2 := strconv.ParseFloat(fs[len(fs)-1], 64)
		if fs[len(fs)-1] == "N/A" {
			missing++
			dur, err2 = frameMS/1000, nil
		}
		if err1 != nil || err2 != nil {
			t.Fatalf("packet line %q", line)
		}
		if missing > 1 && missing != i+1 {
			t.Fatalf("packet %d has no duration, though others do: %q", i, line)
		}
		pk = append(pk, [2]float64{pts * 1000, dur * 1000})
	}
	return pk
}

func TestHLSAudioGapsFFprobeAndAVFoundation(t *testing.T) {
	needEncoders(t, "libx264", "aac", "eac3", "flac")
	e := newEnv(t, nil)
	type clip struct {
		c      gapClip
		starts []int64
		durMS  int64
		pk     int
		vid    hlsRendition
	}
	clips := map[string]*clip{}
	for i, c := range []gapClip{avfGapClip, avfFullClip} {
		e.genGapClip(c)
		kf := e.keyframes(c.name, 0)
		starts := planSegments(kf.TimesMS, 6000)
		if len(starts) != 5 {
			t.Fatalf("%s: plan %v", c.name, starts)
		}
		// Packets before 0 (the AAC encoder's priming, when the audio
		// starts with the video) are before the plan and not served.
		pk := 0
		for _, f := range strings.Fields(string(mustOutput(t, "ffprobe", "-v", "error", "-select_streams", "1",
			"-show_entries", "packet=pts_time", "-of", "csv=p=0", filepath.Join(e.root, c.name)))) {
			if v, err := strconv.ParseFloat(f, 64); err == nil && v >= 0 {
				pk++
			}
		}
		vid := hlsRendition{id: testJobID(1 + i), starts: starts, durMS: kf.DurationMS}
		vreq := worker.HLSJobRequest{Root: "films", Path: c.name, Kind: worker.HLSKindVideo, Stream: 0, SegmentStartsMS: starts}
		if r := e.createJob(vid.id, vreq); r.Code != 200 {
			t.Fatalf("create video: %d %s", r.Code, r.Body)
		}
		clips[c.name] = &clip{c, starts, kf.DurationMS, pk, vid}
	}
	gaps := clips[avfGapClip.name]
	refused := worker.HLSJobRequest{Root: "films", Path: avfGapClip.name, Kind: worker.HLSKindAudio, Stream: 1,
		Audio: &worker.HLSAudio{Mode: worker.HLSAudioCopy}, SegmentStartsMS: gaps.starts}
	wantCode(t, "copy of audio that ends before the last segment", e.createJob(testJobID(9), refused), 422, worker.CodeUnsupported)

	cases := []struct {
		mode, codecs, clip string
	}{
		{worker.HLSAudioCopy, "mp4a.40.2", avfFullClip.name},
		{worker.HLSAudioAAC, "mp4a.40.2", avfGapClip.name},
		{worker.HLSAudioEAC3, "ec-3", avfGapClip.name},
		{worker.HLSAudioFLAC, "fLaC", avfGapClip.name},
	}
	// Built (or skipped) up front: a subtest's temporary directory goes
	// with it.
	avcheck := ""
	if runtime.GOOS == "darwin" && !testing.Short() {
		avcheck = avcheckBinary(t)
	}
	for i, c := range cases {
		t.Run(c.mode+"/"+c.clip, func(t *testing.T) {
			cl := clips[c.clip]
			starts, srcPackets, vid := cl.starts, cl.pk, cl.vid
			aud := hlsRendition{id: testJobID(10 + i), starts: starts, durMS: cl.durMS}
			req := worker.HLSJobRequest{Root: "films", Path: c.clip, Kind: worker.HLSKindAudio, Stream: 1,
				Audio: &worker.HLSAudio{Mode: c.mode, Channels: 2}, SegmentStartsMS: starts}
			if c.mode == worker.HLSAudioCopy {
				req.Audio.Channels = 0
			}
			if r := e.createJob(aud.id, req); r.Code != 200 {
				t.Fatalf("create audio: %d %s", r.Code, r.Body)
			}
			defer e.do("DELETE", jobPath(aud.id), "", nil)

			frame := audioEncoders["aac"].frame // a copy of the source's AAC
			if enc, ok := audioEncoders[c.mode]; ok {
				frame = enc.frame
			}
			pk := e.renditionPackets(t, aud, float64(frame)*1000/hlsAudioRate)
			if c.mode == worker.HLSAudioCopy {
				// Every source packet from 0 on exactly once, nothing else.
				if len(pk) != srcPackets {
					t.Errorf("copy rendition has %d packets, the source %d", len(pk), srcPackets)

				}
			} else {
				// Continuous from 0 to the end of the video.
				for k := 1; k < len(pk); k++ {
					if gap := pk[k][0] - (pk[k-1][0] + pk[k-1][1]); math.Abs(gap) > 0.5 {
						t.Errorf("converted rendition: %.3f ms gap at %.3f", gap, pk[k][0])
						break
					}
				}
				if len(pk) == 0 || pk[0][0] > 1 || pk[len(pk)-1][0]+pk[len(pk)-1][1] < float64(cl.durMS)-40 {
					t.Errorf("converted rendition does not span the video: %d packets", len(pk))
				}
			}

			if avcheck == "" {
				t.Skip("AVFoundation needs macOS (and no -short)")
			}
			srv := e.hlsSession(t, vid, aud, c.codecs)
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()
			out, err := exec.CommandContext(ctx, avcheck, srv.URL+"/master.m3u8").CombinedOutput()
			t.Logf("avcheck %s:\n%s", c.mode, out)
			if err != nil || bytes.Contains(out, []byte("AVCHECK-FAIL")) || !bytes.Contains(out, []byte("AVCHECK-OK")) {
				t.Errorf("AVFoundation rejected the %s rendition: %v", c.mode, err)
			}
		})
	}
}

func mustOutput(t *testing.T, name string, args ...string) []byte {
	t.Helper()
	out, err := exec.Command(name, args...).Output()
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return out
}
