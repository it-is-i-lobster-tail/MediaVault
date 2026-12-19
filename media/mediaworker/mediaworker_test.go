package mediaworker_test

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/media/mediaworker"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

func needFFmpeg(t *testing.T) {
	t.Helper()
	for _, b := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
}

// makeLibrary generates a small library: a 2 s mkv with audio, an SRT
// subtitle, a title tag and a cover attachment, plus a PNG.
func makeLibrary(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	if err := os.MkdirAll(filepath.Join(lib, "Films"), 0o755); err != nil {
		t.Fatal(err)
	}
	srt := filepath.Join(dir, "subs.srt")
	if err := os.WriteFile(srt, []byte("1\n00:00:00,000 --> 00:00:01,000\nHello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cover := filepath.Join(dir, "cover.jpg")
	ff := func(args ...string) {
		t.Helper()
		cmd := exec.Command("ffmpeg", append([]string{"-nostdin", "-hide_banner", "-v", "error", "-y"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("ffmpeg %v: %v\n%s", args, err, out)
		}
	}
	ff("-f", "lavfi", "-i", "testsrc2=size=200x300", "-frames:v", "1", cover)
	ff("-f", "lavfi", "-i", "testsrc2=size=320x240:rate=25:duration=2",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=2",
		"-i", srt,
		"-map", "0", "-map", "1", "-map", "2",
		"-c:v", "mpeg4", "-c:a", "mp2", "-c:s", "srt",
		"-metadata", "title=Test Clip",
		"-metadata:s:a:0", "language=eng",
		"-metadata:s:s:0", "language=und",
		"-attach", cover, "-metadata:s:t", "mimetype=image/jpeg", "-metadata:s:t", "filename=cover.jpg",
		filepath.Join(lib, "Films", "clip.mkv"))
	ff("-f", "lavfi", "-i", "testsrc2=size=100x80", "-frames:v", "1", filepath.Join(lib, "poster.png"))
	return lib
}

func newWorker(t *testing.T, lib string) *worker.Client {
	t.Helper()
	srv, err := mediaworker.New(context.Background(), mediaworker.Config{
		Roots:      map[string]string{"films": lib},
		ScratchDir: t.TempDir(), ScratchOnDisk: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	hs := httptest.NewServer(srv)
	t.Cleanup(hs.Close)
	return worker.NewClient(hs.URL, hs.Client())
}

func TestProbeAndImages(t *testing.T) {
	needFFmpeg(t)
	lib := makeLibrary(t)
	c := newWorker(t, lib)
	ctx := context.Background()

	h, err := c.Health(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if h.FFmpegVersion == "" || len(h.Roots) != 1 || h.Roots[0] != "films" {
		t.Errorf("health = %+v", h)
	}

	p, err := c.Probe(ctx, worker.ProbeRequest{Root: "films", Path: "Films/clip.mkv"})
	if err != nil {
		t.Fatal(err)
	}
	if p.Container != "mkv" {
		t.Errorf("container = %q", p.Container)
	}
	if p.DurationMS < 1900 || p.DurationMS > 2100 {
		t.Errorf("duration = %d", p.DurationMS)
	}
	if len(p.Video) != 1 || p.Video[0].Width != 320 || p.Video[0].Height != 240 || p.Video[0].Codec != "mpeg4" {
		t.Errorf("video = %+v", p.Video)
	} else if p.Video[0].FrameRate != 25 || p.Video[0].HDR != worker.HDRNone || p.Video[0].BitDepth != 8 {
		t.Errorf("video details = %+v", p.Video[0])
	}
	if len(p.Audio) != 1 || p.Audio[0].Codec != "mp2" || p.Audio[0].Language != "eng" || p.Audio[0].Channels != 1 {
		t.Errorf("audio = %+v", p.Audio)
	}
	if len(p.Subtitles) != 1 || p.Subtitles[0].Codec != "subrip" || !p.Subtitles[0].Text || p.Subtitles[0].Language != "" {
		t.Errorf("subtitles = %+v", p.Subtitles)
	}
	if p.Tags["title"] != "Test Clip" {
		t.Errorf("tags = %v", p.Tags)
	}
	if !p.HasCover {
		t.Error("has_cover = false")
	}
	if p.FastStart != nil {
		t.Error("fast_start set for mkv")
	}

	img, err := c.Image(ctx, worker.ImageRequest{Root: "films", Path: "Films/clip.mkv", Source: worker.SourceFrame, Widths: []int{160, 64}})
	if err != nil {
		t.Fatal(err)
	}
	if img.SourceWidth != 320 || img.SourceHeight != 240 || len(img.Images) != 2 {
		t.Fatalf("image = %dx%d, %d images", img.SourceWidth, img.SourceHeight, len(img.Images))
	}
	for i, want := range [][2]int{{160, 120}, {64, 48}} {
		im := img.Images[i]
		if im.Width != want[0] || im.Height != want[1] || !bytes.HasPrefix(im.JPEG, []byte{0xFF, 0xD8, 0xFF}) {
			t.Errorf("image %d = %dx%d, %d bytes", i, im.Width, im.Height, len(im.JPEG))
		}
	}

	// Never upscaled: 1000 on a 200-wide cover yields 200.
	img, err = c.Image(ctx, worker.ImageRequest{Root: "films", Path: "Films/clip.mkv", Source: worker.SourceEmbedded, Widths: []int{1000}})
	if err != nil {
		t.Fatal(err)
	}
	if img.Images[0].Width != 200 || img.Images[0].Height != 300 {
		t.Errorf("cover = %dx%d", img.Images[0].Width, img.Images[0].Height)
	}

	img, err = c.Image(ctx, worker.ImageRequest{Root: "films", Path: "poster.png", Source: worker.SourceFile, Widths: []int{50}})
	if err != nil {
		t.Fatal(err)
	}
	if img.Images[0].Width != 50 || img.Images[0].Height != 40 {
		t.Errorf("poster = %dx%d", img.Images[0].Width, img.Images[0].Height)
	}

	// A PNG is not a media container: the demuxer allowlist refuses it.
	_, err = c.Probe(ctx, worker.ProbeRequest{Root: "films", Path: "poster.png"})
	if !worker.IsFileError(err) {
		t.Errorf("probe png: err = %v, want a file error", err)
	}
}

func TestPathEscape(t *testing.T) {
	needFFmpeg(t)
	dir := t.TempDir()
	lib := filepath.Join(dir, "lib")
	if err := os.Mkdir(lib, 0o755); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(dir, "outside.mkv")
	if err := os.WriteFile(secret, []byte("not media"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(lib, "link.mkv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(lib, "up")); err != nil {
		t.Fatal(err)
	}
	c := newWorker(t, lib)

	for _, p := range []string{
		"../outside.mkv",
		secret,
		"link.mkv",
		"up/outside.mkv",
		"./link.mkv",
		"a/../../outside.mkv",
		"-i",
		"x\x00y",
		"",
	} {
		_, err := c.Probe(context.Background(), worker.ProbeRequest{Root: "films", Path: p})
		var we *worker.Error
		if !errors.As(err, &we) || (we.Code != worker.CodeNotFound && we.Code != worker.CodeBadRequest) {
			t.Errorf("probe %q: err = %v, want not_found or bad_request", p, err)
		}
	}
	_, err := c.Probe(context.Background(), worker.ProbeRequest{Root: "nope", Path: "link.mkv"})
	var we *worker.Error
	if !errors.As(err, &we) || we.Code != worker.CodeNotFound {
		t.Errorf("unknown root: err = %v", err)
	}
}
