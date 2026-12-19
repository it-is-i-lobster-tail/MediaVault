package mediaworker

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/media/worker"
)

// canary is planted outside every media root; it must never be echoed.
const canary = "MEDIAVAULT-OUTSIDE-CANARY-4f9a1c"

func needTools(t *testing.T) {
	t.Helper()
	for _, b := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s not installed", b)
		}
	}
}

// ff runs the real ffmpeg to generate a fixture.
func ff(t *testing.T, args ...string) {
	t.Helper()
	cmd := exec.Command("ffmpeg", append([]string{"-nostdin", "-hide_banner", "-v", "error", "-y"}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg %v: %v\n%s", args, err, out)
	}
}

// env is a worker under test with a media root and an outside area.
type env struct {
	t       *testing.T
	srv     *Server
	root    string // media root directory
	outside string // sibling directory, holds the canary
	scratch string // the worker's own subdirectory of the configured scratch dir
}

// newEnv builds a server over a fresh root. mod may adjust the config.
func newEnv(t *testing.T, mod func(*Config)) *env {
	t.Helper()
	needTools(t)
	base := t.TempDir()
	e := &env{t: t, root: filepath.Join(base, "root"), outside: filepath.Join(base, "outside"), scratch: filepath.Join(base, "scratch", scratchSubdir)}
	for _, d := range []string{e.root, e.outside, filepath.Dir(e.scratch)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(e.outside, "secret.txt"), []byte(canary+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Roots:      map[string]string{"films": e.root},
		ScratchDir: filepath.Dir(e.scratch), ScratchOnDisk: true,
		// No render node: a GPU test never reaches the machine's own.
		DRIDir: t.TempDir(),
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	if mod != nil {
		mod(&cfg)
	}
	// A fake ffmpeg stands in for a Linux one, whatever runs the tests.
	if cfg.FFmpegPath != "" && cfg.goos == "" {
		cfg.goos = "linux"
	}
	srv, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Close() })
	e.srv = srv
	return e
}

func (e *env) write(rel string, data []byte) string {
	e.t.Helper()
	p := filepath.Join(e.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		e.t.Fatal(err)
	}
	return p
}

// resp is a recorded response.
type resp struct {
	Code   int
	Header http.Header
	Body   []byte
}

func (r resp) errCode() string {
	var eb worker.ErrorBody
	_ = json.Unmarshal(r.Body, &eb)
	return eb.Code
}

func (e *env) do(method, route, ctype string, body []byte) resp {
	return e.doCtx(context.Background(), method, route, ctype, body)
}

func (e *env) doCtx(ctx context.Context, method, route, ctype string, body []byte) resp {
	e.t.Helper()
	req := httptest.NewRequest(method, route, bytes.NewReader(body)).WithContext(ctx)
	if ctype != "" {
		req.Header.Set("Content-Type", ctype)
	}
	rec := httptest.NewRecorder()
	e.srv.ServeHTTP(rec, req)
	return resp{rec.Code, rec.Header(), rec.Body.Bytes()}
}

func (e *env) probe(root, rel string) resp {
	b, _ := json.Marshal(worker.ProbeRequest{Root: root, Path: rel})
	return e.do("POST", worker.PathProbe, "application/json", b)
}

func (e *env) image(req worker.ImageRequest) resp {
	b, _ := json.Marshal(req)
	return e.do("POST", worker.PathImage, "application/json", b)
}

func (e *env) frame(rel string, widths ...int) resp {
	return e.image(worker.ImageRequest{Root: "films", Path: rel, Source: worker.SourceFrame, Widths: widths})
}

// assertNoLeak fails if any canary or /etc/passwd content is in b.
func assertNoLeak(t *testing.T, what string, b []byte) {
	t.Helper()
	if bytes.Contains(b, []byte(canary)) {
		t.Errorf("%s leaked the outside canary: %.300s", what, b)
	}
	if bytes.Contains(b, []byte("root:x:0:0")) || bytes.Contains(b, []byte("/bin/bash")) || bytes.Contains(b, []byte("nologin")) {
		t.Errorf("%s leaked /etc/passwd content: %.300s", what, b)
	}
}

// assertScratchEmpty fails if the scratch dir holds anything.
func (e *env) assertScratchEmpty() {
	e.t.Helper()
	ents, err := os.ReadDir(e.scratch)
	if err != nil {
		e.t.Fatal(err)
	}
	if len(ents) != 0 {
		var names []string
		for _, en := range ents {
			names = append(names, en.Name())
		}
		e.t.Errorf("scratch dir not empty: %v", names)
	}
}

// genMKV writes a tiny mkv (160x90, with audio) into the root.
func (e *env) genMKV(rel string, secs string) string {
	e.t.Helper()
	p := filepath.Join(e.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	ff(e.t, "-f", "lavfi", "-i", "testsrc2=size=160x90:rate=10:duration="+secs,
		"-f", "lavfi", "-i", "sine=frequency=440:duration="+secs,
		"-c:v", "mpeg4", "-c:a", "mp2", p)
	return p
}

// genFile runs ffmpeg with the given args and the output as last argument.
func (e *env) genFile(rel string, args ...string) string {
	e.t.Helper()
	p := filepath.Join(e.root, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		e.t.Fatal(err)
	}
	ff(e.t, append(args, p)...)
	return p
}

// fakeBin writes an executable shell script and returns its path.
func fakeBin(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeFFmpeg returns a script that delegates start-up capability queries
// to the real ffmpeg and runs body for everything else.
func fakeFFmpeg(t *testing.T, dir, body string) string {
	real, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not installed")
	}
	return fakeBin(t, dir, "ffmpeg-fake", `
case "$*" in
  *-version*|*-encoders*|*-decoders*|*-filters*|*-protocols*|*-muxers*|*-demuxers*|*-hwaccels*|*startup-check*) exec `+real+` "$@";;
esac
`+body)
}

func fakeFFprobe(t *testing.T, dir, body string) string {
	real, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not installed")
	}
	return fakeBin(t, dir, "ffprobe-fake", `
case "$*" in
  *-version*) exec `+real+` "$@";;
esac
`+body)
}

// pidAlive reports whether pid is a live process (a zombie, dead but not
// yet reaped, counts as gone).
func pidAlive(pid int) bool {
	if runtime.GOOS != "linux" {
		// No /proc: ask ps for the state; it prints nothing for no such
		// process.
		out, err := exec.Command("/bin/ps", "-o", "stat=", "-p", itoa(pid)).Output()
		st := strings.TrimSpace(string(out))
		return err == nil && st != "" && !strings.HasPrefix(st, "Z")
	}
	b, err := os.ReadFile("/proc/" + itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// field 3 is the state; Z means zombie (dead, not yet reaped).
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	return len(f) > 0 && f[0] != "Z"
}

func TestPidAlive(t *testing.T) {
	if !pidAlive(os.Getpid()) {
		t.Fatal("pidAlive is false for the test process itself; process-kill tests would pass vacuously")
	}
	cmd := exec.Command("sleep", "0")
	if err := cmd.Run(); err != nil {
		t.Skip(err)
	}
	if pidAlive(cmd.Process.Pid) {
		t.Error("pidAlive is true for a reaped process")
	}
}

func eventually(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Errorf("timed out waiting for %s", what)
}
