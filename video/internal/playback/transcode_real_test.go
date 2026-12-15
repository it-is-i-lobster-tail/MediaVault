package playback

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/mediaworker"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// Transcodes through the real media worker: what the decision plans (sizes,
// CODECS, the plan's end) is what the worker's ffmpeg writes. The sources
// are MPEG-2 (fast to make, never copied for an H.264-only client) showing
// a white top-left quadrant on black, so that orientation can be checked.

type realRig struct {
	cl   *worker.Client
	root string
}

func newRealRig(t *testing.T) *realRig {
	t.Helper()
	if testing.Short() {
		t.Skip("-short: no real transcodes")
	}
	for _, b := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); err != nil || !bytes.Contains(out, []byte("libx264")) {
		t.Skip("ffmpeg has no libx264 encoder")
	}
	base := t.TempDir()
	root, scratch := filepath.Join(base, "root"), filepath.Join(base, "scratch")
	os.MkdirAll(root, 0o755)
	os.MkdirAll(scratch, 0o755)
	s, err := mediaworker.New(context.Background(), mediaworker.Config{
		Roots: map[string]string{"r": root}, ScratchDir: scratch,
		MaxTranscodes: 4, MaxHLSJobs: 64, X264Preset: "ultrafast",
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s)
	t.Cleanup(func() { hs.Close(); s.Close() })
	return &realRig{cl: worker.NewClient(hs.URL, hs.Client()), root: root}
}

func ffmpegRun(t *testing.T, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("ffmpeg", append([]string{"-nostdin", "-v", "error", "-y"}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("ffmpeg %v: %v\n%s", args, err, stderr.String())
	}
	return out
}

// realSource describes a generated clip.
type realSource struct {
	w, h     int
	fps      string // as ffmpeg takes it: 24000/1001
	aspect   string // display aspect ratio, "" for square pixels
	rotation int    // display rotation written into the MP4 (ffmpeg's -display_rotation)
}

func (r *realRig) make(t *testing.T, name string, s realSource) string {
	t.Helper()
	src := fmt.Sprintf("color=black:s=%dx%d:r=%s:d=1,drawbox=x=0:y=0:w=iw/2:h=ih/2:color=white:t=fill", s.w, s.h, s.fps)
	args := []string{"-f", "lavfi", "-i", src, "-c:v", "mpeg2video", "-q:v", "4", "-pix_fmt", "yuv420p"}
	if s.aspect != "" {
		args = append(args, "-aspect", s.aspect)
	}
	plain := filepath.Join(r.root, name+".plain.mp4")
	ffmpegRun(t, append(args, plain)...)
	if s.rotation == 0 {
		os.Rename(plain, filepath.Join(r.root, name+".mp4"))
		return name + ".mp4"
	}
	ffmpegRun(t, "-display_rotation", strconv.Itoa(s.rotation), "-i", plain, "-c", "copy", filepath.Join(r.root, name+".mp4"))
	os.Remove(plain)
	return name + ".mp4"
}

// quadrant is which quadrant of a decoded picture is brightest (0 top-left,
// 1 top-right, 2 bottom-left, 3 bottom-right), ffmpeg applying any display
// rotation as players do.
func quadrant(t *testing.T, path string) int {
	t.Helper()
	px := ffmpegRun(t, "-i", path, "-frames:v", "1", "-vf", "scale=2:2:flags=area,format=gray", "-f", "rawvideo", "-")
	if len(px) != 4 {
		t.Fatalf("%s: %d bytes of 2x2 gray", path, len(px))
	}
	best := 0
	for i := range px {
		if px[i] > px[best] {
			best = i
		}
	}
	return best
}

func boxBody(b []byte, path ...string) []byte {
	for len(b) >= 8 {
		sz := int(binary.BigEndian.Uint32(b))
		if sz < 8 || sz > len(b) {
			return nil
		}
		typ, body := string(b[4:8]), b[8:sz]
		if typ == path[0] {
			if len(path) == 1 {
				return body
			}
			if typ == "stsd" {
				body = body[8:] // version, flags, entry count
			}
			if typ == "avc1" && len(body) >= 78 {
				body = body[78:] // the visual sample entry's fields
			}
			if r := boxBody(body, path[1:]...); r != nil {
				return r
			}
		}
		b = b[sz:]
	}
	return nil
}

// avcOf reads an init segment's H.264 sample entry: picture size, and the
// profile and level from its avcC.
func avcOf(init []byte) (w, h int, profile, level byte, err error) {
	stbl := []string{"moov", "trak", "mdia", "minf", "stbl", "stsd"}
	entry := boxBody(init, append(stbl, "avc1")...)
	avcC := boxBody(init, append(stbl, "avc1", "avcC")...)
	if len(entry) < 28 || len(avcC) < 4 {
		return 0, 0, 0, 0, fmt.Errorf("no avc1 sample entry with an avcC")
	}
	return int(binary.BigEndian.Uint16(entry[24:])), int(binary.BigEndian.Uint16(entry[26:])), avcC[1], avcC[3], nil
}

// fragmentSeconds sums the sample durations of a media segment's fragments.
func fragmentSeconds(init, seg []byte) float64 {
	mdhd := boxBody(init, "moov", "trak", "mdia", "mdhd")
	if len(mdhd) < 16 {
		return 0
	}
	ts := binary.BigEndian.Uint32(mdhd[12:])
	if mdhd[0] == 1 && len(mdhd) >= 24 {
		ts = binary.BigEndian.Uint32(mdhd[20:])
	}
	var def uint32
	if trex := boxBody(init, "moov", "mvex", "trex"); len(trex) >= 16 {
		def = binary.BigEndian.Uint32(trex[12:])
	}
	var total uint64
	for b := seg; len(b) >= 8; {
		sz := int(binary.BigEndian.Uint32(b))
		if sz < 8 || sz > len(b) {
			break
		}
		if string(b[4:8]) == "moof" {
			traf := boxBody(b[8:sz], "traf")
			dd := def
			if tfhd := boxBody(traf, "tfhd"); len(tfhd) >= 8 {
				fl, p := binary.BigEndian.Uint32(tfhd)&0xffffff, 8
				if fl&0x01 != 0 {
					p += 8
				}
				if fl&0x02 != 0 {
					p += 4
				}
				if fl&0x08 != 0 && len(tfhd) >= p+4 {
					dd = binary.BigEndian.Uint32(tfhd[p:])
				}
			}
			if trun := boxBody(traf, "trun"); len(trun) >= 8 {
				fl, n, p := binary.BigEndian.Uint32(trun)&0xffffff, int(binary.BigEndian.Uint32(trun[4:])), 8
				if fl&0x01 != 0 {
					p += 4
				}
				if fl&0x04 != 0 {
					p += 4
				}
				per := 0
				for _, bit := range []uint32{0x100, 0x200, 0x400, 0x800} {
					if fl&bit != 0 {
						per += 4
					}
				}
				for i := 0; i < n && len(trun) >= p+per; i++ {
					d := dd
					if fl&0x100 != 0 {
						d = binary.BigEndian.Uint32(trun[p:])
					}
					total += uint64(d)
					p += per
				}
			}
		}
		b = b[sz:]
	}
	return float64(total) / float64(ts)
}

func (r *realRig) plan(t *testing.T, path string, caps Capabilities) Plan {
	t.Helper()
	probe, err := r.cl.Probe(context.Background(), worker.ProbeRequest{Root: "r", Path: path})
	if err != nil {
		t.Fatalf("probe %s: %v", path, err)
	}
	plan, err := Decide(probe, caps, Options{})
	if err != nil || !plan.Transcoded() {
		t.Fatalf("%s: plan %+v: %v", path, plan.Video, err)
	}
	return plan
}

// job creates the worker job of one variant (or the audio stream) as
// jobRequest would and returns its init segment and segment n.
func (r *realRig) job(t *testing.T, path string, plan Plan, v *VideoVariant, audio int, n int) (init, seg []byte) {
	t.Helper()
	segs, err := FixedSegments(plan.transcodeEndMs())
	if err != nil {
		t.Fatal(err)
	}
	req := worker.HLSJobRequest{Root: "r", Path: path, SegmentStartsMS: segs.StartsMS, Group: "11111111-2222-4333-8444-555555555555"}
	if v != nil {
		req.Kind, req.Stream = worker.HLSKindVideo, plan.Video.Stream
		req.Video = &worker.HLSVideo{Mode: worker.HLSVideoH264, Width: v.Width, Height: v.Height,
			BitRate: int(v.BitRate), MaxRate: int(v.MaxBitRate), Deinterlace: plan.Video.Deinterlace}
	} else {
		req.Kind, req.Stream = worker.HLSKindAudio, audio
		req.Audio = &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	id := db.NewID()
	if _, err := r.cl.HLSCreate(ctx, id, req); err != nil {
		t.Fatalf("create: %v", err)
	}
	defer r.cl.HLSDelete(context.Background(), id)
	for try := 0; ; try++ {
		init, err = r.cl.HLSInit(ctx, id)
		if worker.IsBusy(err) && try < 60 {
			time.Sleep(time.Second)
			continue
		}
		if err != nil {
			t.Fatalf("init: %v", err)
		}
		break
	}
	body, _, err := r.cl.HLSSegment(ctx, id, n)
	if err != nil {
		t.Fatalf("segment %d of %d: %v", n, len(segs.StartsMS), err)
	}
	defer body.Close()
	seg, err = io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return init, seg
}

// TestRealTranscodeMatchesPlan: for each kind of source the ladder
// handles, every rung's init segment carries H.264 High at the variant's
// size and the level its CODECS names, and the picture is upright as a
// player shows the source (a display rotation applied, an anamorphic
// picture not mirrored).
func TestRealTranscodeMatchesPlan(t *testing.T) {
	r := newRealRig(t)
	h264Any := Capabilities{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}}
	capped := h264Any
	capped.MaxVideoBitRate = 500_000
	cases := []struct {
		name  string
		src   realSource
		caps  Capabilities
		sizes string // the ladder's sizes, highest first
	}{
		{"2160p", realSource{3840, 2160, "24000/1001", "", 0}, h264Any, "1920x1080 1280x720 854x480 640x360"},
		{"1080p60", realSource{1920, 1080, "60", "", 0}, h264Any, "1920x1080 1280x720 854x480 640x360"},
		{"720p25", realSource{1280, 720, "25", "", 0}, h264Any, "1280x720 854x480 640x360"},
		{"576p anamorphic", realSource{720, 576, "25", "16:9", 0}, h264Any, "1024x576 854x480 640x360"},
		{"480p anamorphic", realSource{720, 480, "30000/1001", "4:3", 0}, h264Any, "640x480 480x360"},
		{"off-table size", realSource{1278, 718, "30", "", 0}, h264Any, "1278x718 854x480 640x360"},
		{"portrait", realSource{1080, 1920, "30", "", 0}, h264Any, "1080x1920 720x1280 480x854 360x640"},
		{"rotated 90", realSource{1920, 1080, "30", "", 90}, h264Any, "1080x1920 720x1280 480x854 360x640"},
		{"rotated 270", realSource{1280, 720, "30", "", 270}, h264Any, "720x1280 480x854 360x640"},
		{"tiny", realSource{320, 240, "30", "", 0}, h264Any, "320x240"},
		{"capped fallback", realSource{1920, 1080, "24", "", 0}, capped, "640x360"},
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, c := range cases {
		path := r.make(t, fmt.Sprintf("src%d", i), c.src)
		want := quadrant(t, filepath.Join(r.root, path))
		plan := r.plan(t, path, c.caps)
		var sizes []string
		for _, v := range plan.Variants {
			sizes = append(sizes, fmt.Sprintf("%dx%d", v.Width, v.Height))
		}
		if got := strings.Join(sizes, " "); got != c.sizes {
			t.Errorf("%s: ladder %s, want %s", c.name, got, c.sizes)
			continue
		}
		for _, v := range plan.Variants {
			wg.Add(1)
			go func() {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				label := fmt.Sprintf("%s %s %dx%d", c.name, v.Name, v.Width, v.Height)
				init, seg := r.job(t, path, plan, &v, 0, 0)
				w, h, profile, level, err := avcOf(init)
				switch {
				case err != nil:
					t.Errorf("%s: %v", label, err)
					return
				case w != v.Width || h != v.Height:
					t.Errorf("%s: the stream is %dx%d", label, w, h)
				case fmt.Sprintf("avc1.%02X00%02X", profile, level) != v.Codecs:
					t.Errorf("%s: the stream is avc1.%02X00%02X, CODECS says %s", label, profile, level, v.Codecs)
				}
				out := filepath.Join(t.TempDir(), "out.mp4")
				os.WriteFile(out, append(init, seg...), 0o644)
				if got := quadrant(t, out); got != want {
					t.Errorf("%s: bright quadrant %d, the source shows it at %d (not upright)", label, got, want)
				}
			}()
		}
	}
	wg.Wait()
}

// TestRealTranscodePlanEndsWithTheVideo: a file whose audio runs 5 s past
// its video is planned to the video's end; the last planned video segment
// holds frames. Audio past the video's end is not cut by the worker: the
// last audio segment runs to the end of the file (as in copy sessions),
// though the playlists, and so the player's timeline, end with the video.
func TestRealTranscodePlanEndsWithTheVideo(t *testing.T) {
	r := newRealRig(t)
	ffmpegRun(t, "-f", "lavfi", "-i", "testsrc2=s=320x180:r=24:d=15", "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=20",
		"-c:v", "mpeg2video", "-q:v", "6", "-c:a", "aac", "-ac", "2", filepath.Join(r.root, "long_audio.mkv"))
	plan := r.plan(t, "long_audio.mkv", Capabilities{VideoCodecs: []string{"h264"}, AudioCodecs: []string{"aac"}})
	if end := plan.transcodeEndMs(); end < 14_900 || end > 15_100 || plan.DurationMs < 19_900 {
		t.Fatalf("plan ends at %d ms for a file of %d ms; want the video's 15 s", end, plan.DurationMs)
	}
	segs, _ := FixedSegments(plan.transcodeEndMs())
	last := segs.Len() - 1
	if last != 2 {
		t.Fatalf("%d segments, want 3 (the last 3 s)", segs.Len())
	}
	init, seg := r.job(t, "long_audio.mkv", plan, &plan.Variants[0], 0, last)
	if d := fragmentSeconds(init, seg); d < 2.9 || d > 3.1 {
		t.Errorf("last video segment holds %.3f s of frames, want about 3", d)
	}
	ainit, aseg := r.job(t, "long_audio.mkv", plan, nil, plan.Audio[0].Stream, last)
	if d := fragmentSeconds(ainit, aseg); d < 7.9 || d > 8.1 {
		t.Errorf("last audio segment holds %.3f s, want the 8 s to the file's end", d)
	}
}
