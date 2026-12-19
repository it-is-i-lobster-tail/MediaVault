package mediaworker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"image/jpeg"
	"net/http"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

func TestRequestValidation(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.MaxRequestBytes = 2048 })
	e.genMKV("a.mkv", "1")
	j := "application/json"
	cases := []struct {
		name, method, route, ctype, body string
		code                             int
		errc                             string
	}{
		{"unknown field", "POST", "/v1/probe", j, `{"root":"films","path":"a.mkv","extra":1}`, 400, "bad_request"},
		{"unknown field image", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","widths":[64],"cmd":"x"}`, 400, "bad_request"},
		{"wrong type root", "POST", "/v1/probe", j, `{"root":1,"path":"a.mkv"}`, 400, "bad_request"},
		{"wrong type path", "POST", "/v1/probe", j, `{"root":"films","path":["a.mkv"]}`, 400, "bad_request"},
		{"wrong type widths", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","widths":"64"}`, 400, "bad_request"},
		{"float width", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","widths":[64.5]}`, 400, "bad_request"},
		{"huge width number", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","widths":[99999999999999999999]}`, 400, "bad_request"},
		{"frame_at string", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","frame_at_ms":"5","widths":[64]}`, 400, "bad_request"},
		{"not json", "POST", "/v1/probe", j, `hello`, 400, "bad_request"},
		{"empty body", "POST", "/v1/probe", j, ``, 400, "bad_request"},
		{"null body", "POST", "/v1/probe", j, `null`, 404, "not_found"}, // decodes to the zero request
		{"array body", "POST", "/v1/probe", j, `[]`, 400, "bad_request"},
		{"trailing garbage", "POST", "/v1/probe", j, `{"root":"films","path":"a.mkv"} x`, 400, "bad_request"},
		{"two objects", "POST", "/v1/probe", j, `{"root":"films","path":"a.mkv"}{"root":"films","path":"a.mkv"}`, 400, "bad_request"},
		{"oversize body", "POST", "/v1/probe", j, `{"root":"films","path":"` + strings.Repeat("a", 4096) + `"}`, 400, "bad_request"},
		{"oversize body 1MiB", "POST", "/v1/probe", j, `{"root":"films","path":"` + strings.Repeat("a", 1<<20) + `"}`, 400, "bad_request"},
		{"get on probe", "GET", "/v1/probe", "", ``, 405, ""},
		{"put on probe", "PUT", "/v1/probe", j, `{}`, 405, ""},
		{"delete image", "DELETE", "/v1/image", j, `{}`, 405, ""},
		{"post healthz", "POST", "/healthz", j, `{}`, 405, ""},
		{"unknown route", "POST", "/v1/nope", j, `{}`, 404, "not_found"},
		{"root route", "GET", "/", "", ``, 404, "not_found"},
		{"traversal route", "POST", "/v1/../v1/probe", j, `{}`, -1, ""},
		{"bad source", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"evil","widths":[64]}`, 400, "bad_request"},
		{"empty source", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","widths":[64]}`, 400, "bad_request"},
		{"no widths", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame"}`, 400, "bad_request"},
		{"null widths", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","widths":null}`, 400, "bad_request"},
		{"empty widths", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","widths":[]}`, 400, "bad_request"},
		{"frame_at negative", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","frame_at_ms":-1,"widths":[64]}`, 400, "bad_request"},
		{"frame_at huge", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","frame_at_ms":9223372036854775807,"widths":[64]}`, 400, "bad_request"},
		{"frame_at over a week", "POST", "/v1/image", j, `{"root":"films","path":"a.mkv","source":"frame","frame_at_ms":604800001,"widths":[64]}`, 400, "bad_request"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := e.do(c.method, c.route, c.ctype, []byte(c.body))
			if c.code == -1 {
				if r.Code == 200 {
					t.Errorf("200")
				}
				return
			}
			if r.Code != c.code {
				t.Errorf("code = %d %.200s, want %d", r.Code, r.Body, c.code)
			}
			if c.errc != "" && r.errCode() != c.errc {
				t.Errorf("error code = %q, want %q (%s)", r.errCode(), c.errc, r.Body)
			}
			if r.Code >= 400 && r.Code != 405 {
				var eb worker.ErrorBody
				if json.Unmarshal(r.Body, &eb) != nil || eb.Code == "" {
					t.Errorf("not a typed error body: %.200s", r.Body)
				}
			}
		})
	}
	// Content type is not enforced: record that.
	for _, ct := range []string{"", "text/plain", "application/x-www-form-urlencoded", "multipart/form-data"} {
		r := e.do("POST", "/v1/probe", ct, []byte(`{"root":"films","path":"a.mkv"}`))
		if r.Code != 200 {
			t.Errorf("content type %q: %d", ct, r.Code)
		} else if ct != "application/json" {
			t.Logf("NOTE: Content-Type %q accepted; the worker does not check it", ct)
		}
	}
	e.assertScratchEmpty()
}

func TestWidthsValidation(t *testing.T) {
	e := newEnv(t, nil)
	e.genMKV("a.mkv", "1")
	bad := [][]int{{0}, {15}, {-16}, {3841}, {1 << 30}, {64, 0}, {16, 32, 64, 128, 256}, {16, 32, 64, 128, 256, 512}, nil, {}}
	for _, w := range bad {
		if r := e.frame("a.mkv", w...); r.Code != 400 {
			t.Errorf("widths %v: %d %.100s, want 400", w, r.Code, r.Body)
		}
	}
	// Boundaries; never upscaled to 3840 from a 160-wide source.
	for _, w := range [][]int{{16}, {160}, {3840}} {
		r := e.frame("a.mkv", w...)
		if r.Code != 200 {
			t.Errorf("widths %v: %d %.200s", w, r.Code, r.Body)
		}
	}
	// 4 entries ok, duplicates and unsorted keep request order.
	r := e.frame("a.mkv", 100, 40, 100, 3840)
	if r.Code != 200 {
		t.Fatalf("%d %.200s", r.Code, r.Body)
	}
	var res worker.ImageResult
	if err := json.Unmarshal(r.Body, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Images) != 4 {
		t.Fatalf("%d images, want 4", len(res.Images))
	}
	want := []int{100, 40, 100, 160}
	for i, im := range res.Images {
		if im.Width != want[i] {
			t.Errorf("image %d width %d, want %d", i, im.Width, want[i])
		}
		cfg, err := jpeg.DecodeConfig(bytes.NewReader(im.JPEG))
		if err != nil {
			t.Fatalf("image %d does not decode: %v", i, err)
		}
		if cfg.Width != im.Width || cfg.Height != im.Height {
			t.Errorf("image %d reports %dx%d, JPEG is %dx%d", i, im.Width, im.Height, cfg.Width, cfg.Height)
		}
		if im.Width > res.SourceWidth {
			t.Errorf("upscaled: %d > source %d", im.Width, res.SourceWidth)
		}
		full, err := jpeg.Decode(bytes.NewReader(im.JPEG))
		if err != nil || full.Bounds().Dx() != im.Width {
			t.Errorf("full decode: %v", err)
		}
	}
	// 100 and the clamp-to-160 differ from each other; the duplicate 100s share a render.
	if string(res.Images[0].JPEG) != string(res.Images[2].JPEG) {
		t.Error("duplicate widths gave different JPEGs")
	}
	e.assertScratchEmpty()
}

func TestOddWidthsAreEvened(t *testing.T) {
	e := newEnv(t, nil)
	e.genMKV("a.mkv", "1")
	r := e.frame("a.mkv", 101)
	var res worker.ImageResult
	_ = json.Unmarshal(r.Body, &res)
	if r.Code != 200 || len(res.Images) != 1 {
		t.Fatalf("%d %.200s", r.Code, r.Body)
	}
	t.Logf("NOTE: requested width 101 -> %dx%d (rounded down to even)", res.Images[0].Width, res.Images[0].Height)
	if res.Images[0].Width%2 != 0 {
		t.Error("odd width")
	}
}

func TestFrameAt(t *testing.T) {
	e := newEnv(t, nil)
	e.genMKV("v.mkv", "2")
	for _, at := range []int64{0, 1, 500, 1000, 1999, 2000, 5000, 3600000, 604800000} {
		r := e.image(worker.ImageRequest{Root: "films", Path: "v.mkv", Source: worker.SourceFrame, FrameAtMS: at, Widths: []int{64}})
		if r.Code != 200 {
			t.Errorf("frame_at_ms=%d: %d %.200s", at, r.Code, r.Body)
			continue
		}
		var res worker.ImageResult
		_ = json.Unmarshal(r.Body, &res)
		if _, err := jpeg.Decode(bytes.NewReader(res.Images[0].JPEG)); err != nil {
			t.Errorf("frame_at_ms=%d: %v", at, err)
		}
	}
	// A frame later in the clip differs from the first one.
	a := e.image(worker.ImageRequest{Root: "films", Path: "v.mkv", Source: worker.SourceFrame, FrameAtMS: 1, Widths: []int{64}})
	b := e.image(worker.ImageRequest{Root: "films", Path: "v.mkv", Source: worker.SourceFrame, FrameAtMS: 1500, Widths: []int{64}})
	var ra, rb worker.ImageResult
	_ = json.Unmarshal(a.Body, &ra)
	_ = json.Unmarshal(b.Body, &rb)
	if len(ra.Images) == 1 && len(rb.Images) == 1 && bytes.Equal(ra.Images[0].JPEG, rb.Images[0].JPEG) {
		t.Error("frame_at_ms has no effect")
	}
	e.assertScratchEmpty()
}

func TestNoVideoAndImageSources(t *testing.T) {
	e := newEnv(t, nil)
	e.genFile("audio.mka", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "mp2")
	e.genFile("audio.mkv", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "mp2", "-f", "matroska")
	e.genFile("audio.mp3", "-f", "lavfi", "-i", "sine=frequency=440:duration=1")
	e.genFile("audio.flac", "-f", "lavfi", "-i", "sine=frequency=440:duration=1")
	e.genFile("audio.m4a", "-f", "lavfi", "-i", "sine=frequency=440:duration=1", "-c:a", "aac")
	e.genFile("p.png", "-f", "lavfi", "-i", "testsrc2=size=100x80", "-frames:v", "1")
	e.genFile("p.jpg", "-f", "lavfi", "-i", "testsrc2=size=100x80", "-frames:v", "1")
	pictures := []string{"p.png", "p.jpg", "p.bmp", "p.tiff", "p.gif"}
	// WebP output needs libwebp, which not every ffmpeg build has (the
	// worker only decodes WebP, natively); the fixture is skipped then.
	if out, err := exec.Command("ffmpeg", "-hide_banner", "-encoders").Output(); err == nil && parseComponentList(out)["libwebp"] {
		e.genFile("p.webp", "-f", "lavfi", "-i", "testsrc2=size=100x80", "-frames:v", "1")
		pictures = append(pictures, "p.webp")
	} else {
		t.Log("ffmpeg has no WebP encoder; WebP source not tested")
	}
	e.genFile("p.bmp", "-f", "lavfi", "-i", "testsrc2=size=100x80", "-frames:v", "1")
	e.genFile("p.tiff", "-f", "lavfi", "-i", "testsrc2=size=100x80", "-frames:v", "1")
	e.genFile("p.gif", "-f", "lavfi", "-i", "testsrc2=size=100x80", "-frames:v", "1")
	e.genMKV("v.mkv", "1")

	for _, n := range []string{"audio.mka", "audio.mkv"} {
		for _, src := range []string{worker.SourceFrame, worker.SourceEmbedded} {
			r := e.image(worker.ImageRequest{Root: "films", Path: n, Source: src, Widths: []int{64}})
			want := 422
			if src == worker.SourceEmbedded {
				want = 404
			}
			if r.Code != want {
				t.Errorf("%s %s: %d %.150s, want %d", n, src, r.Code, r.Body, want)
			}
		}
		if r := e.probe("films", n); r.Code != 200 {
			t.Errorf("probe %s: %d %.150s", n, r.Code, r.Body)
		}
	}
	// Audio-only containers outside the demuxer allowlist (mp3, flac) are
	// unsupported by design: MediaVault is a video server. m4a is the mov
	// demuxer, which is allowed.
	if r := e.probe("films", "audio.m4a"); r.Code != 200 {
		t.Errorf("probe audio.m4a: %d %.150s", r.Code, r.Body)
	}
	for _, n := range []string{"audio.mp3", "audio.flac"} {
		if r := e.probe("films", n); r.Code != 422 || r.errCode() != worker.CodeUnsupported {
			t.Errorf("probe %s: %d %q, want 422 %q", n, r.Code, r.errCode(), worker.CodeUnsupported)
		}
	}
	// Images as picture sources.
	for _, n := range pictures {
		r := e.image(worker.ImageRequest{Root: "films", Path: n, Source: worker.SourceFile, Widths: []int{50, 2000}})
		if r.Code != 200 {
			t.Errorf("source=file %s: %d %.150s", n, r.Code, r.Body)
			continue
		}
		var res worker.ImageResult
		_ = json.Unmarshal(r.Body, &res)
		if res.SourceWidth != 100 || res.SourceHeight != 80 || res.Images[0].Width != 50 || res.Images[0].Height != 40 || res.Images[1].Width != 100 {
			t.Errorf("%s: source %dx%d images %d,%d", n, res.SourceWidth, res.SourceHeight, res.Images[0].Width, res.Images[1].Width)
		}
		for _, im := range res.Images {
			if c, err := jpeg.DecodeConfig(bytes.NewReader(im.JPEG)); err != nil || c.Width != im.Width || c.Height != im.Height {
				t.Errorf("%s: %v", n, err)
			}
		}
	}
	// frame / embedded on an image file: images are not media containers.
	for _, src := range []string{worker.SourceFrame, worker.SourceEmbedded} {
		r := e.image(worker.ImageRequest{Root: "films", Path: "p.png", Source: src, Widths: []int{64}})
		if r.Code == 200 {
			t.Errorf("source=%s on png: 200", src)
		}
	}
	// Probing an image: unsupported.
	if r := e.probe("films", "p.png"); r.Code != 422 {
		t.Errorf("probe png: %d", r.Code)
	}
	// source=file on a video file is refused.
	if r := e.image(worker.ImageRequest{Root: "films", Path: "v.mkv", Source: worker.SourceFile, Widths: []int{64}}); r.Code != 422 {
		t.Errorf("source=file on mkv: %d", r.Code)
	}
	e.assertScratchEmpty()
}

func TestEmbeddedCoverAndProbeFlags(t *testing.T) {
	e := newEnv(t, nil)
	e.genFile("cover.jpg", "-f", "lavfi", "-i", "testsrc2=size=200x300", "-frames:v", "1")
	e.genFile("tmp.png", "-f", "lavfi", "-i", "testsrc2=size=100x100", "-frames:v", "1")
	e.genFile("cov.mp4", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=1", "-i", e.root+"/cover.jpg",
		"-map", "0", "-map", "1", "-c:v", "mpeg4", "-c:v:1", "mjpeg", "-disposition:v:1", "attached_pic", "-movflags", "+faststart")
	e.genFile("nofast.mp4", "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration=1", "-c:v", "mpeg4")
	r := e.probe("films", "cov.mp4")
	var p worker.ProbeResult
	if err := json.Unmarshal(r.Body, &p); err != nil || r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Body)
	}
	if !p.HasCover || len(p.Video) != 1 {
		t.Errorf("attached picture must count as cover, not as a video stream: cover=%v video=%d", p.HasCover, len(p.Video))
	}
	if p.Container != "mp4" || p.FastStart == nil || !*p.FastStart {
		t.Errorf("container %q faststart %v", p.Container, p.FastStart)
	}
	r = e.image(worker.ImageRequest{Root: "films", Path: "cov.mp4", Source: worker.SourceEmbedded, Widths: []int{100}})
	var res worker.ImageResult
	_ = json.Unmarshal(r.Body, &res)
	if r.Code != 200 || res.SourceWidth != 200 || res.SourceHeight != 300 || res.Images[0].Width != 100 || res.Images[0].Height != 150 {
		t.Errorf("cover %d %.200s", r.Code, r.Body)
	}
	// Frame must skip the cover and use the video.
	r = e.frame("cov.mp4", 64)
	_ = json.Unmarshal(r.Body, &res)
	if r.Code != 200 || res.SourceWidth != 160 {
		t.Errorf("frame %d, source width %d", r.Code, res.SourceWidth)
	}
	r = e.probe("films", "nofast.mp4")
	_ = json.Unmarshal(r.Body, &p)
	if p.FastStart == nil || *p.FastStart {
		t.Errorf("faststart for default mp4 = %v, want false", p.FastStart)
	}
	if r := e.image(worker.ImageRequest{Root: "films", Path: "nofast.mp4", Source: worker.SourceEmbedded, Widths: []int{64}}); r.Code != 404 {
		t.Errorf("embedded on file without cover: %d", r.Code)
	}
	e.assertScratchEmpty()
}

func TestHealth(t *testing.T) {
	e := newEnv(t, nil)
	r := e.do("GET", "/healthz", "", nil)
	var h worker.HealthInfo
	if err := json.Unmarshal(r.Body, &h); err != nil || h.FFmpegVersion == "" || h.FFprobeVersion == "" || len(h.Roots) != 1 {
		t.Errorf("%d %s", r.Code, r.Body)
	}
	if strings.Contains(string(r.Body), e.root) {
		t.Error("health discloses the root directory")
	}
	_ = http.StatusOK
	_ = fmt.Sprint
	_ = time.Second
}

func TestNewValidation(t *testing.T) {
	needTools(t)
	dir := t.TempDir()
	mk := func(mod func(*Config)) error {
		cfg := Config{Roots: map[string]string{"a": dir}, ScratchDir: t.TempDir(), ScratchOnDisk: true}
		mod(&cfg)
		s, err := New(t.Context(), cfg)
		if err == nil {
			s.Close()
		}
		return err
	}
	if err := mk(func(c *Config) {}); err != nil {
		t.Errorf("valid config: %v", err)
	}
	for name, mod := range map[string]func(*Config){
		"no roots":       func(c *Config) { c.Roots = nil },
		"empty name":     func(c *Config) { c.Roots = map[string]string{"": dir} },
		"relative root":  func(c *Config) { c.Roots = map[string]string{"a": "rel/dir"} },
		"missing root":   func(c *Config) { c.Roots = map[string]string{"a": dir + "/nope"} },
		"no scratch":     func(c *Config) { c.ScratchDir = "" },
		"bad ffmpeg":     func(c *Config) { c.FFmpegPath = "/nonexistent/ffmpeg" },
		"bad ffprobe":    func(c *Config) { c.FFprobePath = "/nonexistent/ffprobe" },
		"ffmpeg is true": func(c *Config) { c.FFmpegPath = "/bin/true" },
	} {
		if err := mk(mod); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}
