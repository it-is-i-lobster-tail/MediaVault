package mediaworker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

const okProbeJSON = `{"format":{"format_name":"matroska,webm","duration":"1.0"},"streams":[]}`

func readPid(t *testing.T, p string) int {
	t.Helper()
	var n int
	eventually(t, 5*time.Second, "pid file "+filepath.Base(p), func() bool {
		b, err := os.ReadFile(p)
		if err != nil {
			return false
		}
		v, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil {
			return false
		}
		n = v
		return true
	})
	return n
}

func realFile(t *testing.T, e *env) {
	t.Helper()
	e.write("any.mkv", []byte("x")) // content is irrelevant to a fake ffprobe
}

func TestTimeoutKillsProcessGroup(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	pids := filepath.Join(bins, "pids")
	os.MkdirAll(pids, 0o755)
	body := `echo $$ > ` + pids + `/self
sleep 300 &
echo $! > ` + pids + `/child
(sleep 301 & echo $! > ` + pids + `/grandchild; wait) &
wait
`
	e := newEnv(t, func(c *Config) {
		c.FFprobePath = fakeFFprobe(t, bins, body)
		c.ProbeTimeout = 700 * time.Millisecond
	})
	realFile(t, e)
	start := time.Now()
	r := e.probe("films", "any.mkv")
	d := time.Since(start)
	if r.Code != 504 || r.errCode() != worker.CodeTimeout {
		t.Fatalf("got %d %s, want 504 timeout", r.Code, r.Body)
	}
	if d > 4*time.Second {
		t.Errorf("timeout took %v", d)
	}
	for _, n := range []string{"self", "child", "grandchild"} {
		pid := readPid(t, filepath.Join(pids, n))
		eventually(t, 3*time.Second, n+" to be killed", func() bool { return !pidAlive(pid) })
	}
	e.assertScratchEmpty()
	// The slot is free again.
	if r := e.probe("films", "nope.mkv"); r.Code != 404 {
		t.Errorf("after timeout: %d", r.Code)
	}
}

func TestImageTimeoutKillsFFmpeg(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	body := `echo $$ > ` + bins + `/self
sleep 300 &
echo $! > ` + bins + `/child
wait
`
	e := newEnv(t, func(c *Config) {
		c.FFmpegPath = fakeFFmpeg(t, bins, body)
		c.ImageTimeout = 800 * time.Millisecond
	})
	e.genMKV("v.mkv", "1")
	r := e.frame("v.mkv", 64)
	if r.Code != 504 || r.errCode() != worker.CodeTimeout {
		t.Fatalf("got %d %s", r.Code, r.Body)
	}
	for _, n := range []string{"self", "child"} {
		pid := readPid(t, filepath.Join(bins, n))
		eventually(t, 3*time.Second, n+" killed", func() bool { return !pidAlive(pid) })
	}
	e.assertScratchEmpty()
}

func TestClientCancelKillsJob(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	body := `echo $$ > ` + bins + `/self
sleep 300 &
echo $! > ` + bins + `/child
wait
`
	e := newEnv(t, func(c *Config) {
		c.FFprobePath = fakeFFprobe(t, bins, body)
		c.MaxConcurrent = 1
		c.QueueWait = 200 * time.Millisecond
	})
	realFile(t, e)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan resp, 1)
	go func() {
		done <- e.doCtx(ctx, "POST", worker.PathProbe, "application/json", []byte(`{"root":"films","path":"any.mkv"}`))
	}()
	self := readPid(t, bins+"/self")
	child := readPid(t, bins+"/child")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after cancellation")
	}
	eventually(t, 3*time.Second, "self killed", func() bool { return !pidAlive(self) })
	eventually(t, 3*time.Second, "child killed", func() bool { return !pidAlive(child) })
	e.assertScratchEmpty()
	// Slot released.
	if r := e.probe("films", "nope.mkv"); r.Code != 404 {
		t.Errorf("after cancel: %d", r.Code)
	}
}

func TestClientCancelDuringImage(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	e := newEnv(t, func(c *Config) {
		c.FFmpegPath = fakeFFmpeg(t, bins, "echo $$ > "+bins+"/self\nsleep 300 &\nwait\n")
	})
	e.genMKV("v.mkv", "1")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan resp, 1)
	go func() {
		done <- e.doCtx(ctx, "POST", worker.PathImage, "application/json", []byte(`{"root":"films","path":"v.mkv","source":"frame","widths":[64]}`))
	}()
	self := readPid(t, bins+"/self")
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after cancellation")
	}
	eventually(t, 3*time.Second, "ffmpeg killed", func() bool { return !pidAlive(self) })
	e.assertScratchEmpty()
}

func TestConcurrencyCapBusy(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	body := `echo $$ >> ` + bins + `/started
sleep 1.5
echo '` + okProbeJSON + `'
`
	e := newEnv(t, func(c *Config) {
		c.FFprobePath = fakeFFprobe(t, bins, body)
		c.MaxConcurrent = 1
		c.QueueWait = 300 * time.Millisecond
	})
	realFile(t, e)
	first := make(chan resp, 1)
	go func() { first <- e.probe("films", "any.mkv") }()
	readPid(t, bins+"/started")
	start := time.Now()
	r := e.probe("films", "any.mkv")
	d := time.Since(start)
	if r.Code != 503 || r.errCode() != worker.CodeBusy {
		t.Fatalf("second request: %d %s, want 503 busy", r.Code, r.Body)
	}
	if r.Header.Get("Retry-After") == "" {
		t.Error("no Retry-After header")
	}
	if d < 250*time.Millisecond || d > 1200*time.Millisecond {
		t.Errorf("busy answered after %v, want about QueueWait (300ms)", d)
	}
	// An image job is limited by the same semaphore.
	if r := e.frame("any.mkv", 64); r.Code != 503 {
		t.Errorf("image while busy: %d %s", r.Code, r.Body)
	}
	if r1 := <-first; r1.Code != 200 {
		t.Errorf("first request: %d %s", r1.Code, r1.Body)
	}
	// Slot is free again; a queued request waits instead of failing.
	if r := e.probe("films", "any.mkv"); r.Code != 200 {
		t.Errorf("after: %d %s", r.Code, r.Body)
	}
	// QueueWait lets a short wait succeed.
	var wg sync.WaitGroup
	res := make([]resp, 2)
	for i := range res {
		wg.Add(1)
		go func() { defer wg.Done(); res[i] = e.probe("films", "any.mkv") }()
	}
	wg.Wait()
	busy := 0
	for _, r := range res {
		if r.Code == 503 {
			busy++
		}
	}
	if busy != 1 {
		t.Errorf("two simultaneous requests, cap 1, QueueWait 300ms: %d busy, want exactly 1", busy)
	}
	e.assertScratchEmpty()
}

func TestMaxConcurrentTwo(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	body := "echo $$ >> " + bins + "/started\nsleep 1\necho '" + okProbeJSON + "'\n"
	e := newEnv(t, func(c *Config) {
		c.FFprobePath = fakeFFprobe(t, bins, body)
		c.MaxConcurrent = 2
		c.QueueWait = 100 * time.Millisecond
	})
	realFile(t, e)
	var wg sync.WaitGroup
	codes := make([]int, 3)
	for i := range codes {
		wg.Add(1)
		go func() { defer wg.Done(); codes[i] = e.probe("films", "any.mkv").Code }()
	}
	wg.Wait()
	ok, busy := 0, 0
	for _, c := range codes {
		switch c {
		case 200:
			ok++
		case 503:
			busy++
		}
	}
	if ok != 2 || busy != 1 {
		t.Errorf("codes %v, want two 200 and one 503", codes)
	}
}

func TestOutputCaps(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	mode := filepath.Join(bins, "mode")
	body := `m=$(cat ` + mode + `)
case "$m" in
  stdout20m) head -c 20000000 /dev/zero | tr '\0' 'a'; exit 0;;
  stdoutflood) yes aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa; exit 0;;
  stderrflood) head -c 5000000 /dev/zero | tr '\0' 'E' >&2; exit 1;;
  stderrsecret) echo "` + canary + ` /etc/passwd" >&2; exit 1;;
  segv) kill -SEGV $$; sleep 1;;
  garbage) echo 'not json'; exit 0;;
  jsonbomb) printf '{"streams":['; i=0; while [ $i -lt 3000 ]; do printf '{"codec_type":"audio"},'; i=$((i+1)); done; printf '{"codec_type":"audio"}],"format":{}}';;
esac
`
	e := newEnv(t, func(c *Config) {
		c.FFprobePath = fakeFFprobe(t, bins, body)
		c.ProbeTimeout = 3 * time.Second
	})
	realFile(t, e)
	set := func(m string) { os.WriteFile(mode, []byte(m), 0o644) }

	set("stdout20m")
	if r := e.probe("films", "any.mkv"); r.Code != 422 || r.errCode() != worker.CodeUnsupported {
		t.Errorf("stdout over cap: %d %.200s", r.Code, r.Body)
	}
	set("stderrflood")
	r := e.probe("films", "any.mkv")
	if r.Code != 422 && r.Code != 500 {
		t.Errorf("stderr flood: %d", r.Code)
	}
	if len(r.Body) > 2000 {
		t.Errorf("error body is %d bytes; stderr must be capped", len(r.Body))
	}
	set("stderrsecret")
	r = e.probe("films", "any.mkv")
	t.Logf("NOTE: child stderr is echoed (up to 512 bytes) into the error message: %.120s", r.Body)
	set("segv")
	if r := e.probe("films", "any.mkv"); r.Code != 422 || r.errCode() != worker.CodeFailed {
		t.Errorf("crash: %d %.200s", r.Code, r.Body)
	}
	set("garbage")
	if r := e.probe("films", "any.mkv"); r.Code != 422 || r.errCode() != worker.CodeFailed {
		t.Errorf("garbage: %d %.200s", r.Code, r.Body)
	}
	set("jsonbomb")
	r = e.probe("films", "any.mkv")
	if r.Code != 200 || strings.Count(string(r.Body), `"codec"`) > maxStreamsPerKind {
		t.Errorf("stream count cap: %d, %d codecs", r.Code, strings.Count(string(r.Body), `"codec"`))
	}

	// Endless stdout: the worker must stop it at the time limit at the latest.
	set("stdoutflood")
	start := time.Now()
	r = e.probe("films", "any.mkv")
	d := time.Since(start)
	if r.Code != 504 && r.Code != 422 {
		t.Errorf("endless stdout: %d %.100s", r.Code, r.Body)
	}
	if d > 6*time.Second {
		t.Errorf("endless stdout took %v", d)
	}
	if d > 2500*time.Millisecond {
		t.Logf("NOTE: after the 8 MiB stdout cap the child is not killed; it runs until the %v timeout (took %v)", e.srv.cfg.ProbeTimeout, d)
	}
	e.assertScratchEmpty()
}

// TestChildEnvironment checks what a child inherits: a minimal
// environment, only fd 0-3, its own process group, the scratch cwd. Linux
// reads /proc; other systems (macOS) ask lsof and ps.
func TestChildEnvironment(t *testing.T) {
	needTools(t)
	linux := runtime.GOOS == "linux"
	if !linux {
		if _, err := os.Stat("/usr/sbin/lsof"); err != nil {
			t.Skip("no /proc and no /usr/sbin/lsof to inspect the child's descriptors")
		}
	}
	t.Setenv("CUEMARKD_SECRET_CANARY", "super-secret")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:9")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "xyz")
	t.Setenv("LD_PRELOAD", "/nonexistent.so")
	t.Setenv("DYLD_INSERT_LIBRARIES", "/nonexistent.dylib")
	bins := t.TempDir()
	dump := filepath.Join(bins, "dump")
	os.MkdirAll(dump, 0o755)
	// fds holds "fd:target" words; pgid the child's process group.
	inspect := `fds=""; for f in /proc/$$/fd/*; do fds="$fds ${f##*/}:$(readlink $f)"; done
echo $fds > ` + dump + `/fds
cat /proc/$$/stat | sed 's/.*) //' | cut -d' ' -f3 > ` + dump + `/pgid
`
	if !linux {
		inspect = `/usr/sbin/lsof -a -p $$ -d 0-255 -F fn 2>/dev/null | awk '/^f/{fd=substr($0,2)} /^n/{printf " %s:%s", fd, substr($0,2)}' > ` + dump + `/fds
/bin/ps -o pgid= -p $$ | tr -d ' ' > ` + dump + `/pgid
`
	}
	body := inspect + `env > ` + dump + `/env
pwd -P > ` + dump + `/cwd
echo $$ > ` + dump + `/pid
for a in "$@"; do printf '%s\n' "$a"; done > ` + dump + `/args
echo '` + okProbeJSON + `'
`
	e := newEnv(t, func(c *Config) { c.FFprobePath = fakeFFprobe(t, bins, body) })
	realFile(t, e)
	if r := e.probe("films", "any.mkv"); r.Code != 200 {
		t.Fatalf("%d %s", r.Code, r.Body)
	}
	rd := func(n string) string {
		b, err := os.ReadFile(filepath.Join(dump, n))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	envs := strings.Split(strings.TrimSpace(rd("env")), "\n")
	allowed := map[string]bool{"PATH": true, "HOME": true, "TMPDIR": true, "LC_ALL": true, "PWD": true, "SHLVL": true, "_": true, "OLDPWD": true}
	for _, kv := range envs {
		k, _, _ := strings.Cut(kv, "=")
		if !allowed[k] {
			t.Errorf("unexpected variable in child environment: %q", kv)
		}
	}
	if strings.Contains(rd("env"), "super-secret") || strings.Contains(rd("env"), "xyz") {
		t.Error("SECURITY: parent environment leaked to the child")
	}
	fds := map[int]string{}
	for _, f := range strings.Fields(rd("fds")) {
		n, target, _ := strings.Cut(f, ":")
		k, err := strconv.Atoi(n)
		if err != nil {
			continue
		}
		fds[k] = target
		if k > 3 && !strings.HasSuffix(target, "ffprobe-fake") && !strings.HasPrefix(target, "/proc/") && !strings.HasPrefix(target, "pipe:") {
			t.Errorf("child has extra descriptor %s", f)
		}
	}
	t.Logf("child descriptors: %s", strings.TrimSpace(rd("fds")))
	if !strings.HasSuffix(fds[3], "/root/any.mkv") {
		t.Errorf("fd 3 = %q, want the media file", fds[3])
	}
	if fds[0] != "/dev/null" {
		t.Errorf("stdin = %q, want /dev/null", fds[0])
	}
	scratch, err := filepath.EvalSymlinks(e.scratch)
	if err != nil {
		t.Fatal(err)
	}
	if cwd := strings.TrimSpace(rd("cwd")); filepath.Dir(cwd) != scratch || cwd == scratch {
		t.Errorf("cwd %q, want a per-job directory under scratch %q", cwd, scratch)
	}
	if pid, pgid := strings.TrimSpace(rd("pid")), strings.TrimSpace(rd("pgid")); pid == "" || pgid != pid {
		t.Errorf("child is not its own process group leader: pid %q pgid %q", pid, pgid)
	}
	args := strings.Split(strings.TrimSpace(rd("args")), "\n")
	if args[len(args)-1] != inputURL || args[len(args)-2] != "-i" {
		t.Errorf("args tail = %q", args[len(args)-2:])
	}
}

// TestImageFallbackAndOutputLimits drives the image job with a fake ffmpeg.
func TestImageFakeFFmpeg(t *testing.T) {
	needTools(t)
	bins := t.TempDir()
	mode := filepath.Join(bins, "mode")
	calls := filepath.Join(bins, "calls")
	body := `echo "$*" >> ` + calls + `
m=$(cat ` + mode + `)
out=""
prev=""
for a in "$@"; do
  if [ "$prev" = "-y" ]; then out="${a#file:}"; fi
  prev="$a"
done
case "$m" in
  none) exit 0;;
  empty) : > "$out"; exit 0;;
  huge) head -c 40000000 /dev/zero > "$out"; exit 0;;
  fail) echo "boom" >&2; exit 1;;
  ok) printf '\377\330\377\340fake' > "$out"; exit 0;;
esac
`
	e := newEnv(t, func(c *Config) { c.FFmpegPath = fakeFFmpeg(t, bins, body) })
	e.genMKV("v.mkv", "2")
	set := func(m string) { os.WriteFile(mode, []byte(m), 0o644); os.Remove(calls) }
	count := func() int {
		b, _ := os.ReadFile(calls)
		return strings.Count(string(b), "\n")
	}
	req := worker.ImageRequest{Root: "films", Path: "v.mkv", Source: worker.SourceFrame, FrameAtMS: 1000, Widths: []int{64}}

	set("none")
	if r := e.image(req); r.Code != 422 || r.errCode() != worker.CodeFailed {
		t.Errorf("no output: %d %.200s", r.Code, r.Body)
	}
	if n := count(); n != 2 {
		t.Errorf("ffmpeg invoked %d times, want 2 (seeked, then from the start)", n)
	}
	set("empty")
	if r := e.image(req); r.Code != 422 {
		t.Errorf("empty output: %d", r.Code)
	}
	set("huge")
	r := e.image(req)
	if r.Code == 200 {
		t.Errorf("40 MB output accepted")
	}
	if r.Code != 422 {
		t.Logf("NOTE: oversized ffmpeg output is reported as %d %s", r.Code, r.errCode())
	}
	set("fail")
	if r := e.image(req); r.Code != 422 || r.errCode() != worker.CodeFailed {
		t.Errorf("fail: %d %.200s", r.Code, r.Body)
	}
	set("ok")
	if r := e.image(req); r.Code != 200 {
		t.Errorf("ok: %d %.200s", r.Code, r.Body)
	}
	e.assertScratchEmpty()
}
