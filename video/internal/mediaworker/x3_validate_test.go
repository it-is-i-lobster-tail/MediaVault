package mediaworker

import (
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

func x3Good() worker.HLSJobRequest {
	return transcodeRequest("a.mkv", []int64{0, 6000, 12000}, 1280, 720, 4_000_000, false)
}

// TestX3ValidateBounds: the edges of every number in HLSVideo.
func TestX3ValidateBounds(t *testing.T) {
	ok := func(name string, mod func(*worker.HLSJobRequest)) {
		r := x3Good()
		mod(&r)
		if err := validateHLSRequest(&r); err != nil {
			t.Errorf("%s: refused: %v", name, err)
		}
	}
	bad := func(name string, mod func(*worker.HLSJobRequest)) {
		r := x3Good()
		mod(&r)
		err := validateHLSRequest(&r)
		if err == nil {
			t.Errorf("%s: accepted", name)
			return
		}
		if c := asJobError(err).code; c != worker.CodeBadRequest {
			t.Errorf("%s: code %q, want bad_request", name, c)
		}
	}
	ok("smallest picture", func(r *worker.HLSJobRequest) { r.Video.Width, r.Video.Height = 2, 2 })
	ok("largest picture", func(r *worker.HLSJobRequest) {
		r.Video.Width, r.Video.Height = worker.MaxHLSVideoWidth, worker.MaxHLSVideoHeight
	})
	ok("lowest bit rate", func(r *worker.HLSJobRequest) { r.Video.BitRate, r.Video.MaxRate = minTranscodeRate, minTranscodeRate })
	ok("highest bit rate", func(r *worker.HLSJobRequest) { r.Video.BitRate, r.Video.MaxRate = maxTranscodeRate, maxTranscodeRate })
	ok("max rate equal to the bit rate", func(r *worker.HLSJobRequest) { r.Video.MaxRate = r.Video.BitRate })
	ok("step 2 s", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 2000, 4000} })
	ok("step 10 s", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 10000, 20000} })
	ok("two segments", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 6000} })
	ok("deinterlace", func(r *worker.HLSJobRequest) { r.Video.Deinterlace = true })
	ok("the longest plan cuemarkd makes", func(r *worker.HLSJobRequest) {
		r.SegmentStartsMS = make([]int64, worker.MaxHLSSegments)
		for i := range r.SegmentStartsMS {
			r.SegmentStartsMS[i] = int64(i) * 6000
		}
	})
	ok("copy with the hvc1 tag", func(r *worker.HLSJobRequest) { r.Video = &worker.HLSVideo{Mode: worker.HLSVideoCopy}; r.TagHVC1 = true })

	bad("bit rate under the floor", func(r *worker.HLSJobRequest) { r.Video.BitRate = minTranscodeRate - 1 })
	bad("negative bit rate", func(r *worker.HLSJobRequest) { r.Video.BitRate = -4_000_000 })
	bad("negative max rate", func(r *worker.HLSJobRequest) { r.Video.MaxRate = -1 })
	bad("int max bit rate", func(r *worker.HLSJobRequest) { r.Video.BitRate, r.Video.MaxRate = math.MaxInt, math.MaxInt })
	bad("int min bit rate", func(r *worker.HLSJobRequest) { r.Video.BitRate = math.MinInt })
	bad("max rate over the ceiling", func(r *worker.HLSJobRequest) { r.Video.MaxRate = maxTranscodeRate + 1 })
	bad("int max width", func(r *worker.HLSJobRequest) { r.Video.Width = math.MaxInt })
	bad("int min height", func(r *worker.HLSJobRequest) { r.Video.Height = math.MinInt })
	bad("width 1", func(r *worker.HLSJobRequest) { r.Video.Width = 1 })
	bad("width 4095", func(r *worker.HLSJobRequest) { r.Video.Width = 4095 })
	bad("height 2303", func(r *worker.HLSJobRequest) { r.Video.Height = 2303 })
	bad("h264 in capitals", func(r *worker.HLSJobRequest) { r.Video.Mode = "H264" })
	bad("h264 with a space", func(r *worker.HLSJobRequest) { r.Video.Mode = "h264 " })
	bad("h264 with a nul", func(r *worker.HLSJobRequest) { r.Video.Mode = "h264\x00" })
	bad("hevc mode", func(r *worker.HLSJobRequest) { r.Video.Mode = "hevc" })
	bad("flac as a video mode", func(r *worker.HLSJobRequest) { r.Video.Mode = worker.HLSAudioFLAC })
	bad("step 1999", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 1999} })
	bad("step 10001", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 10001} })
	bad("step int max", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, math.MaxInt64} })
	bad("last start jittered", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 6000, 12000, 18001} })
	bad("middle start jittered", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = []int64{0, 6000, 11999, 18000} })
	bad("a plan for 10 s steps that passes a week", func(r *worker.HLSJobRequest) {
		r.SegmentStartsMS = make([]int64, worker.MaxHLSSegments)
		for i := range r.SegmentStartsMS {
			r.SegmentStartsMS[i] = int64(i) * 10_000
		}
	})
	bad("more segments than the cap", func(r *worker.HLSJobRequest) {
		r.SegmentStartsMS = make([]int64, worker.MaxHLSSegments+1)
		for i := range r.SegmentStartsMS {
			r.SegmentStartsMS[i] = int64(i) * 2000
		}
	})
	bad("no segments", func(r *worker.HLSJobRequest) { r.SegmentStartsMS = nil })
	bad("a transcode with an audio part", func(r *worker.HLSJobRequest) { r.Audio = &worker.HLSAudio{Mode: worker.HLSAudioAAC} })
	bad("copy video with a deinterlace flag", func(r *worker.HLSJobRequest) {
		r.Video = &worker.HLSVideo{Mode: worker.HLSVideoCopy, Deinterlace: true}
	})
	bad("copy video with a bit rate", func(r *worker.HLSJobRequest) {
		r.Video = &worker.HLSVideo{Mode: worker.HLSVideoCopy, BitRate: 1}
	})
	bad("copy video with max_rate", func(r *worker.HLSJobRequest) {
		r.Video = &worker.HLSVideo{Mode: worker.HLSVideoCopy, MaxRate: 1}
	})
	bad("audio job with a copy video part", func(r *worker.HLSJobRequest) {
		r.Kind, r.Stream, r.Audio, r.Video = worker.HLSKindAudio, 1, &worker.HLSAudio{Mode: worker.HLSAudioCopy}, &worker.HLSVideo{Mode: worker.HLSVideoCopy}
	})
	bad("a kind of neither", func(r *worker.HLSJobRequest) { r.Kind = "subtitle" })
}

// TestX3ValidateOverHTTP: hostile JSON shapes in the video part are a 400,
// never a 500 or a panic, and nothing is created.
func TestX3ValidateOverHTTP(t *testing.T) {
	needTools(t)
	e := newEnv(t, nil)
	e.write("a.mkv", []byte("not media"))
	for name, body := range map[string]string{
		"unknown field":      `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":{"mode":"h264","width":64,"height":36,"bit_rate":100000,"max_rate":100000,"preset":"placebo"}}`,
		"unknown extra args": `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":{"mode":"h264","width":64,"height":36,"bit_rate":100000,"max_rate":100000,"args":["-i","/etc/passwd"]}}`,
		"width as a string":  `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":{"mode":"h264","width":"64","height":36,"bit_rate":100000,"max_rate":100000}}`,
		"width as a float":   `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":{"mode":"h264","width":64.5,"height":36,"bit_rate":100000,"max_rate":100000}}`,
		"width too big":      `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":{"mode":"h264","width":99999999999999999999,"height":36,"bit_rate":100000,"max_rate":100000}}`,
		"video as a string":  `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":"h264"}`,
		"video as an array":  `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":[]}`,
		"empty video object": `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":{}}`,
		"mode as a number":   `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":{"mode":264}}`,
		"deinterlace string": `{"root":"films","path":"a.mkv","kind":"video","segment_starts_ms":[0,6000],"video":{"mode":"h264","width":64,"height":36,"bit_rate":100000,"max_rate":100000,"deinterlace":"yes"}}`,
		"audio kind, video":  `{"root":"films","path":"a.mkv","kind":"audio","stream":1,"audio":{"mode":"copy"},"segment_starts_ms":[0,6000],"video":{"mode":"h264","width":64,"height":36,"bit_rate":100000,"max_rate":100000}}`,
	} {
		r := e.do("PUT", jobPath(testJobID(500)), "application/json", []byte(body))
		if r.Code != 400 {
			t.Errorf("%s: %d %.200s, want 400", name, r.Code, r.Body)
		}
		if r.Code >= 500 {
			t.Errorf("%s: a server error", name)
		}
	}
	if d := e.hlsDirs(); len(d) != 0 {
		t.Errorf("job directories left: %v", d)
	}
	if n := e.srv.hls.transcodes.Load(); n != 0 {
		t.Errorf("%d transcode slots held by refused requests", n)
	}
}

// TestX3NoRequestTextInArguments: a transcoding run's argument list holds
// nothing from the request's text (path, root, ids, group), whatever the
// file is called. ffmpeg is a recorder that fails.
func TestX3NoRequestTextInArguments(t *testing.T) {
	needEncoders(t, "libx264")
	bins := t.TempDir()
	log := filepath.Join(bins, "argv.log")
	rec := fakeFFmpeg(t, bins, `printf '%s\n' "$@" >> `+log+"\nexit 1\n")
	e := newEnv(t, func(c *Config) { c.FFmpegPath = rec })
	rel := `-evil;$(touch pwned)'"` + "`id`" + `-i x.mkv`
	e.genFile(rel, append(x3Lavfi("64x36", "10", "14"), "-c:v", "libx264", "-preset", "ultrafast", "-f", "matroska")...)
	group := "77777777-7777-4777-8777-777777777777"
	id := testJobID(510)
	req := transcodeRequest(rel, []int64{0, 6000, 12000}, 64, 36, 100_000, true)
	req.Group = group
	if r := e.createJob(id, req); r.Code != 200 {
		t.Fatalf("create: %d %.200s", r.Code, r.Body)
	}
	if r := e.segment(id, 1); r.Code == 200 {
		t.Fatal("a failing ffmpeg gave a segment")
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatalf("the recorder never ran: %v", err)
	}
	args := strings.Split(strings.TrimSpace(string(b)), "\n")
	for _, a := range args {
		for _, secret := range []string{"evil", "pwned", "x.mkv", group, id, "films", "$(", "`"} {
			if strings.Contains(a, secret) {
				t.Errorf("argument %q holds request text %q", a, secret)
			}
		}
	}
	for _, want := range []string{"libx264", "-forced-idr", "-force_key_frames"} {
		if !slices.Contains(args, want) {
			t.Errorf("argument list lacks %s: %q", want, args)
		}
	}
	if _, err := os.Stat(filepath.Join(e.root, "pwned")); err == nil {
		t.Error("a command in the file name ran")
	}
}
