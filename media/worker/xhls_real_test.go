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
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/mediaworker"
	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

type xRealEnv struct {
	cl      *worker.Client
	root    string
	scratch string
	srv     *mediaworker.Server
}

func xReal(t *testing.T, mod func(*mediaworker.Config)) *xRealEnv {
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
	root, scratch, outside := filepath.Join(base, "root"), filepath.Join(base, "scratch"), filepath.Join(base, "outside")
	for _, d := range []string{root, scratch, outside} {
		os.MkdirAll(d, 0o755)
	}
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("OUTSIDE-CANARY"), 0o644)
	os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(root, "link.mkv"))
	gen := exec.Command("ffmpeg", "-nostdin", "-v", "error",
		"-f", "lavfi", "-i", "testsrc2=size=160x90:rate=24:duration=40",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000:duration=40",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "48", "-keyint_min", "48", "-sc_threshold", "0",
		"-c:a", "aac", "-ac", "2", filepath.Join(root, "clip.mkv"))
	if out, err := gen.CombinedOutput(); err != nil {
		t.Fatalf("generating clip: %v\n%s", err, out)
	}
	b, _ := os.ReadFile(filepath.Join(root, "clip.mkv"))
	os.WriteFile(filepath.Join(root, "cut.mkv"), b[:len(b)/3], 0o644)
	os.WriteFile(filepath.Join(root, "junk.mkv"), bytes.Repeat([]byte{7, 9, 1}, 5000), 0o644)
	cfg := mediaworker.Config{
		Roots: map[string]string{"films": root}, ScratchDir: scratch, ScratchOnDisk: true,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if mod != nil {
		mod(&cfg)
	}
	s, err := mediaworker.New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	hs := httptest.NewServer(s)
	t.Cleanup(func() { hs.Close(); s.Close() })
	// The worker keeps its files in its own subdirectory of the scratch dir.
	own := filepath.Join(scratch, "mediavault-media")
	return &xRealEnv{cl: worker.NewClient(hs.URL, hs.Client()), root: root, scratch: own, srv: s}
}

func xScratchEntries(t *testing.T, dir string) []string {
	ents, _ := os.ReadDir(dir)
	var out []string
	for _, e := range ents {
		out = append(out, e.Name())
	}
	return out
}

func xMediaChildren(t *testing.T) []string {
	t.Helper()
	out, err := exec.Command("/bin/ps", "-A", "-o", "pid=,ppid=,stat=,command=").Output()
	if err != nil {
		t.Skipf("ps: %v", err)
	}
	me := strconv.Itoa(os.Getpid())
	var res []string
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 || f[1] != me || strings.HasPrefix(f[2], "Z") {
			continue
		}
		if cmd := strings.Join(f[3:], " "); strings.Contains(cmd, "ffmpeg") || strings.Contains(cmd, "ffprobe") {
			res = append(res, line)
		}
	}
	return res
}

// TestXClientErrorsAreFixedMessages: whatever the worker is asked to do
// with hostile files, the errors the client hands to MediaVault carry fixed
// messages: no path, no ffmpeg text, no file content.
func TestXClientErrorsAreFixedMessages(t *testing.T) {
	r := xReal(t, nil)
	ctx := context.Background()
	check := func(what string, err error) {
		t.Helper()
		if err == nil {
			return
		}
		var we *worker.Error
		if !errors.As(err, &we) {
			t.Errorf("%s: %v is not a worker error", what, err)
			return
		}
		for _, bad := range []string{r.root, r.scratch, "/", "OUTSIDE-CANARY", "ffmpeg version", "Invalid data", "moov", ".mkv", "libav", "dev/fd"} {
			if strings.Contains(we.Message, bad) {
				t.Errorf("%s: message %q contains %q", what, we.Message, bad)
			}
		}
	}
	for _, p := range []string{"cut.mkv", "junk.mkv", "link.mkv", "../outside/secret.txt", "/etc/passwd", "missing.mkv", "clip.mkv/x", "."} {
		_, err := r.cl.Keyframes(ctx, worker.KeyframesRequest{Root: "films", Path: p})
		check("keyframes "+p, err)
		_, err = r.cl.Subtitle(ctx, worker.SubtitleRequest{Root: "films", Path: p, Stream: new(int)})
		check("subtitle "+p, err)
		for i, kind := range []string{worker.HLSKindVideo, worker.HLSKindAudio} {
			id := "11111111-2222-4333-8444-55555555555" + strconv.Itoa(i)
			req := worker.HLSJobRequest{Root: "films", Path: p, Kind: kind, Stream: i, SegmentStartsMS: []int64{0, 2000}}
			if kind == worker.HLSKindAudio {
				req.Audio = &worker.HLSAudio{Mode: worker.HLSAudioCopy}
			}
			_, err = r.cl.HLSCreate(ctx, id, req)
			check("create "+p, err)
			if err == nil {
				_, err = r.cl.HLSInit(ctx, id)
				check("init "+p, err)
				body, _, err := r.cl.HLSSegment(ctx, id, 1)
				if err == nil {
					body.Close()
				}
				check("segment "+p, err)
			}
			r.cl.HLSDelete(ctx, id)
		}
	}
	if left := xScratchEntries(t, r.scratch); len(left) != 0 {
		t.Errorf("scratch left: %v", left)
	}
}

// TestXClientCancelAndCap: through the real client and worker, cancelled
// segment fetches leave no ffmpeg and no scratch behind, the cap answers
// Busy, and Busy is not a file verdict.
func TestXClientCancelAndCap(t *testing.T) {
	r := xReal(t, func(c *mediaworker.Config) { c.MaxHLSJobs = 2 })
	ctx := context.Background()
	plan := []int64{0, 2000, 4000, 6000, 8000, 10000, 12000, 14000, 16000, 18000, 20000, 22000, 24000, 26000, 28000, 30000, 32000, 34000, 36000}
	ids := []string{"aaaaaaaa-0000-4000-8000-000000000001", "aaaaaaaa-0000-4000-8000-000000000002", "aaaaaaaa-0000-4000-8000-000000000003"}
	mk := func(id string) error {
		_, err := r.cl.HLSCreate(ctx, id, worker.HLSJobRequest{Root: "films", Path: "clip.mkv", Kind: worker.HLSKindAudio, Stream: 1,
			Audio: &worker.HLSAudio{Mode: worker.HLSAudioAAC, Channels: 2}, SegmentStartsMS: plan})
		return err
	}
	if err := mk(ids[0]); err != nil {
		t.Fatal(err)
	}
	if err := mk(ids[1]); err != nil {
		t.Fatal(err)
	}
	err := mk(ids[2])
	if !worker.IsBusy(err) || worker.IsFileError(err) {
		t.Errorf("third job at the cap: %v (busy %v, file error %v)", err, worker.IsBusy(err), worker.IsFileError(err))
	}
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c, cancel := context.WithTimeout(ctx, time.Duration(3+i*9)*time.Millisecond)
			defer cancel()
			n := []int{18, 0, 9}[i%3]
			body, _, err := r.cl.HLSSegment(c, ids[i%2], n)
			if err == nil {
				io.Copy(io.Discard, body)
				body.Close()
			}
		}()
	}
	wg.Wait()
	// Both jobs still work after the storm of cancelled requests.
	for _, id := range ids[:2] {
		body, size, err := r.cl.HLSSegment(ctx, id, 5)
		if err != nil {
			t.Errorf("segment after cancels: %v", err)
			continue
		}
		b, _ := io.ReadAll(body)
		body.Close()
		if int64(len(b)) != size {
			t.Errorf("read %d of %d", len(b), size)
		}
	}
	for _, id := range ids {
		if err := r.cl.HLSDelete(ctx, id); err != nil {
			t.Errorf("delete: %v", err)
		}
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(xMediaChildren(t)) > 0 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if left := xMediaChildren(t); len(left) > 0 {
		t.Errorf("children left after delete: %v", left)
	}
	if left := xScratchEntries(t, r.scratch); len(left) != 0 {
		t.Errorf("scratch left: %v", left)
	}
}

// TestXClientWorkerGone: after the worker's server is closed, calls fail
// as transport errors, not as file verdicts or panics.
func TestXClientWorkerGone(t *testing.T) {
	r := xReal(t, nil)
	ctx := context.Background()
	id := "bbbbbbbb-0000-4000-8000-000000000001"
	if _, err := r.cl.HLSCreate(ctx, id, worker.HLSJobRequest{Root: "films", Path: "clip.mkv", Kind: worker.HLSKindVideo, SegmentStartsMS: []int64{0, 2000}}); err != nil {
		t.Fatal(err)
	}
	r.srv.Close()
	// The jobs are gone with the server: job_not_found, so MediaVault re-creates.
	if _, err := r.cl.HLSInit(ctx, id); !worker.IsJobNotFound(err) {
		t.Errorf("init after worker Close: %v", err)
	}
	if left := xScratchEntries(t, r.scratch); len(left) != 0 {
		t.Errorf("scratch left: %v", left)
	}
	if n := len(xMediaChildren(t)); n != 0 {
		t.Errorf("%d children after Close", n)
	}
}
