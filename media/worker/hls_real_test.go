package worker_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/media/mediaworker"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// realWorker serves the real media worker over a root holding a short
// H.264/AAC clip and an SRT file.
func realWorker(t *testing.T) *worker.Client {
	t.Helper()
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
	gen := exec.Command("ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=8",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=8",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a", "aac", "-ac", "2", filepath.Join(root, "clip.mkv"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generating clip: %v\n%s", err, out)
	}
	os.WriteFile(filepath.Join(root, "clip.srt"), []byte("1\n00:00:01,000 --> 00:00:02,000\nhi\n\n"), 0o644)
	s, err := mediaworker.New(context.Background(), mediaworker.Config{
		Roots: map[string]string{"films": root}, ScratchDir: scratch, ScratchOnDisk: true,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s)
	t.Cleanup(func() { hs.Close(); s.Close() })
	return worker.NewClient(hs.URL, hs.Client())
}

func TestClientAgainstRealWorker(t *testing.T) {
	cl := realWorker(t)
	ctx := context.Background()
	kf, err := cl.Keyframes(ctx, worker.KeyframesRequest{Root: "films", Path: "clip.mkv"})
	if err != nil || len(kf.TimesMS) != 4 || kf.TimesMS[0] != 0 || kf.TimesMS[1] != 2000 {
		t.Fatalf("keyframes: %+v %v", kf, err)
	}
	if _, err := cl.Keyframes(ctx, worker.KeyframesRequest{Root: "films", Path: "../x"}); err == nil {
		t.Error("keyframes accepted a path escape")
	}
	st, err := cl.Subtitle(ctx, worker.SubtitleRequest{Root: "films", Path: "clip.srt"})
	if err != nil || !strings.Contains(st.VTT, "00:01.000 --> 00:02.000") {
		t.Errorf("subtitle: %+v %v", st, err)
	}

	id := "6f1c1d3e-8a6b-4c1e-9f7a-3b2d1e0c9a8b"
	plan := []int64{0, 4000}
	req := worker.HLSJobRequest{Root: "films", Path: "clip.mkv", Kind: worker.HLSKindVideo, SegmentStartsMS: plan}
	info, err := cl.HLSCreate(ctx, id, req)
	if err != nil || info.Segments != 2 {
		t.Fatalf("create: %+v %v", info, err)
	}
	if _, err := cl.HLSCreate(ctx, id, req); err != nil {
		t.Errorf("idempotent create: %v", err)
	}
	other := req
	other.SegmentStartsMS = []int64{0}
	var we *worker.Error
	if _, err := cl.HLSCreate(ctx, id, other); !errors.As(err, &we) || we.Code != worker.CodeConflict {
		t.Errorf("conflicting create: %v", err)
	}
	init, err := cl.HLSInit(ctx, id)
	if err != nil || !bytes.Equal(init[4:8], []byte("ftyp")) {
		t.Fatalf("init: %v", err)
	}
	for n := range plan {
		body, size, err := cl.HLSSegment(ctx, id, n)
		if err != nil {
			t.Fatalf("segment %d: %v", n, err)
		}
		b, err := io.ReadAll(body)
		body.Close()
		if err != nil || int64(len(b)) != size || !bytes.Equal(b[4:8], []byte("moof")) {
			t.Errorf("segment %d: %d of %d bytes, %v", n, len(b), size, err)
		}
	}
	if _, _, err := cl.HLSSegment(ctx, id, 2); err == nil {
		t.Error("segment past the plan served")
	}
	if err := cl.HLSDelete(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := cl.HLSDelete(ctx, id); err != nil {
		t.Errorf("second delete: %v", err)
	}
	if _, err := cl.HLSInit(ctx, id); !worker.IsJobNotFound(err) {
		t.Errorf("init after delete: %v", err)
	}
	if _, _, err := cl.HLSSegment(ctx, id, 0); !worker.IsJobNotFound(err) {
		t.Errorf("segment after delete: %v", err)
	}
}
