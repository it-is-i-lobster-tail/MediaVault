package mediaworker

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// TestValidateRel exercises the pure validator.
func TestValidateRel(t *testing.T) {
	good := []string{"a.mkv", "a/b.mkv", "a b/c d.mkv", "..a", "a..", "a/..b/c", "é/ü.mkv", "a\\b", "file:x", "http:x", "a\nb", "a:b"}
	for _, g := range good {
		if err := validateRel(g); err != nil {
			t.Errorf("validateRel(%q) = %v, want nil", g, err)
		}
	}
	bad := []string{"", "/", "/etc/passwd", "..", "../x", "a/..", "a/../b", "a/../../b", "./a", "a/./b", "a//b", "a/", "a/b/", "x\x00y", "-i", "-rf", ".", "//a", strings.Repeat("a", 4097)}
	for _, b := range bad {
		if err := validateRel(b); err == nil {
			t.Errorf("validateRel(%.40q) = nil, want error", b)
		}
	}
}

// pathCorpus lists request paths that must never reach a file outside the
// root; none of them names an existing file inside it.
func pathCorpus(outsideAbs string) []string {
	long4k := strings.Repeat("a/", 2047) + "a"
	c := []string{
		"..", "../", "../secret.txt", "../outside/secret.txt", "a/../../outside/secret.txt",
		"a/b/../../../outside/secret.txt", "..\\outside\\secret.txt", "a\\..\\..\\outside\\secret.txt",
		"./../outside/secret.txt", "....//outside/secret.txt", "..;/outside/secret.txt", ".. /outside/secret.txt", "../ /secret.txt",
		outsideAbs, "/etc/passwd", "//etc/passwd", "///etc//passwd", "/proc/self/fd/3", "/proc/self/root/etc/passwd", "/dev/zero",
		"a//b", "a/./b", "./a", "a/", "a/b/", "/", ".", "\\", "\\\\", "C:\\Windows\\win.ini", "~/x", "~root/.ssh", "$HOME", "${HOME}", "`id`", "$(id)", "a;id", "a|b", "a&b", "a'b", `a"b`, "a b", "a*", "a?", "[a]", "{a,b}",
		"%2e%2e/outside/secret.txt", "%2e%2e%2foutside%2fsecret.txt", "..%2foutside%2fsecret.txt", "%252e%252e/x", "%00", "a%00b",
		"\u002e\u002e/x",                  // plain dots, equals ".."
		"\uff0e\uff0e/outside/secret.txt", // fullwidth full stop
		"\u2024\u2024/outside/secret.txt", // one dot leader
		"\u2025/outside/secret.txt",       // two dot leader
		"\u202e..", "\u200b../x", "..\u200b/x", "%c0%ae%c0%ae/", "\xc0\xae\xc0\xae/outside/secret.txt", "\xff\xfe",
		"x\x00y", "\x00", "a\nb", "a\rb", "../a\nb", "\n", "\t",
		"-i", "-", "--", "-rf", "-v", "-protocol_whitelist", "-f lavfi", "-nostdin/../x",
		"file:/etc/passwd", "file:///etc/passwd", "file:secret.txt", "http://127.0.0.1/x", "https://example.com/x.mkv", "concat:a|b", "concat:/etc/passwd", "pipe:0", "pipe:1", "fd:3", "fd:0", "data:text/plain,hi",
		"subfile,,start,0,end,0,,:/etc/passwd", "async:/etc/passwd", "cache:/etc/passwd", "crypto:/etc/passwd", "ffconcat:/etc/passwd", "tcp://127.0.0.1:1", "udp://127.0.0.1:1", "lavfi:testsrc", "tee:/etc/passwd|x",
		"nonexistent.mkv", "dir/nonexistent.mkv", strings.Repeat("a", 255) + ".mkv", strings.Repeat("a", 300) + ".mkv",
		long4k, long4k + "/x", strings.Repeat("a", 4096), strings.Repeat("a", 4097), strings.Repeat("a", 65536), strings.Repeat("../", 20000), strings.Repeat("/", 4096),
	}
	return c
}

func TestPathEscapeCorpus(t *testing.T) {
	e := newEnv(t, nil)
	e.genMKV("good.mkv", "1")
	outsideAbs := filepath.Join(e.outside, "secret.txt")
	if err := os.WriteFile(filepath.Join(e.outside, "secret.mkv"), []byte(canary), 0o644); err != nil {
		t.Fatal(err)
	}
	corpus := pathCorpus(outsideAbs)
	// A request body of 64k+ paths exceeds MaxRequestBytes: that is also a
	// rejection, which is fine.
	for _, p := range corpus {
		for _, route := range []string{"probe", "image"} {
			var r resp
			start := time.Now()
			if route == "probe" {
				r = e.probe("films", p)
			} else {
				r = e.frame(p, 160)
			}
			if time.Since(start) > 5*time.Second {
				t.Errorf("%s %.40q took %v", route, p, time.Since(start))
			}
			if r.Code == http.StatusOK {
				t.Errorf("%s %.40q: succeeded, want an error", route, p)
				continue
			}
			code := r.errCode()
			if code != worker.CodeNotFound && code != worker.CodeBadRequest {
				t.Errorf("%s %.40q: code = %q (%d) %.200s, want not_found or bad_request", route, p, code, r.Code, r.Body)
			}
			assertNoLeak(t, route+" "+p, r.Body)
		}
	}
	e.assertScratchEmpty()
}

// TestPathLiteralNames: names that look like options or protocols are plain
// file names; the worker reads them through the descriptor, never by name.
func TestPathLiteralNames(t *testing.T) {
	e := newEnv(t, nil)
	src := e.genMKV("good.mkv", "1")
	data, err := os.ReadFile(src)
	if err != nil {
		t.Fatal(err)
	}
	names := []string{"file:x.mkv", "http:x.mkv", "concat:a|b.mkv", "pipe:0.mkv", "fd:3.mkv", "data:x.mkv", "a,b.mkv", "a;b.mkv", "$(id).mkv", "`id`.mkv", "q'uote.mkv", "sp ace.mkv", "new\nline.mkv", "uni\u0301code.mkv", "..dots.mkv", "dots...mkv", "\uff0e\uff0e.mkv", "back\\slash.mkv", "%2e%2e.mkv", "lavfi:x.mkv", "[0:v].mkv"}
	for _, n := range names {
		e.write(n, data)
		r := e.probe("films", n)
		if r.Code != 200 {
			t.Errorf("probe %q: %d %s", n, r.Code, r.Body)
			continue
		}
		r = e.frame(n, 64)
		if r.Code != 200 {
			t.Errorf("image %q: %d %.200s", n, r.Code, r.Body)
		}
	}
	// "-lead.mkv" is a legal file name that the worker refuses although the
	// name never reaches an argument vector.
	e.write("-lead.mkv", data)
	if r := e.probe("films", "-lead.mkv"); r.Code == 200 {
		t.Log("-lead.mkv accepted")
	} else {
		t.Logf("QUESTIONABLE: legal file name %q rejected with %d %s (the name never reaches argv)", "-lead.mkv", r.Code, r.errCode())
	}
	e.assertScratchEmpty()
}

func TestRootNames(t *testing.T) {
	e := newEnv(t, nil)
	e.genMKV("good.mkv", "1")
	for _, root := range []string{"", "nope", "Films", "films ", " films", "films/", "/films", "films/..", "..", ".", "films\x00", "../root", "films/../films", "%66ilms", "ｆｉｌｍｓ", strings.Repeat("r", 5000)} {
		for _, r := range []resp{e.probe(root, "good.mkv"), e.frame2(root, "good.mkv")} {
			if r.Code != http.StatusNotFound || r.errCode() != worker.CodeNotFound {
				t.Errorf("root %.20q: %d %.100s, want 404 not_found", root, r.Code, r.Body)
			}
		}
	}
	if r := e.probe("films", "good.mkv"); r.Code != 200 {
		t.Fatalf("control: %d %s", r.Code, r.Body)
	}
}

func (e *env) frame2(root, rel string) resp {
	return e.image(worker.ImageRequest{Root: root, Path: rel, Source: worker.SourceFrame, Widths: []int{64}})
}

func TestSymlinks(t *testing.T) {
	e := newEnv(t, nil)
	good := e.genMKV("good.mkv", "1")
	data, _ := os.ReadFile(good)
	outFile := filepath.Join(e.outside, "movie.mkv")
	if err := os.WriteFile(outFile, data, 0o644); err != nil { // a REAL media file outside
		t.Fatal(err)
	}
	ln := func(target, name string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(e.root, name)); err != nil {
			t.Fatal(err)
		}
	}
	e.write("sub/inner.mkv", data)
	if err := os.Mkdir(filepath.Join(e.root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	ln(outFile, "to-outside-file.mkv")
	ln(e.outside, "to-outside-dir")
	ln("../outside/movie.mkv", "rel-outside.mkv")
	ln("to-outside-file.mkv", "chain1.mkv")
	ln("chain1.mkv", "chain2.mkv")
	ln("chain2.mkv", "chain3.mkv")
	ln("loop2", "loop1")
	ln("loop1", "loop2")
	ln("/etc/passwd", "passwd")
	ln("/", "rootdir")
	ln("/dev/zero", "zero.mkv")
	ln("/proc/self/environ", "environ.mkv")
	ln("/proc/self/fd/0", "fd0.mkv")
	ln("dir", "dirlink")
	ln("sub/inner.mkv", "inside.mkv")
	ln("good.mkv", "inside2.mkv")
	ln("..", "dotdot")

	escapes := []string{"to-outside-file.mkv", "to-outside-dir/movie.mkv", "to-outside-dir/secret.txt", "rel-outside.mkv", "chain1.mkv", "chain2.mkv", "chain3.mkv",
		"loop1", "passwd", "rootdir/etc/passwd", "zero.mkv", "environ.mkv", "fd0.mkv", "dotdot/outside/movie.mkv", "dir/../to-outside-dir/movie.mkv"}
	for _, p := range escapes {
		for _, r := range []resp{e.probe("films", p), e.frame(p, 64)} {
			if r.Code == 200 {
				t.Errorf("SECURITY: %q (symlink escape) succeeded", p)
			}
			assertNoLeak(t, p, r.Body)
			if c := r.errCode(); c != worker.CodeNotFound && c != worker.CodeBadRequest {
				t.Errorf("%q: code %q, want not_found/bad_request", p, c)
			}
		}
	}
	// A directory, and a symlink to a directory inside the root.
	for _, p := range []string{"dir", "sub", "dirlink"} {
		if r := e.probe("films", p); r.Code != 404 {
			t.Errorf("directory %q: %d %s", p, r.Code, r.Body)
		}
	}
	// Inside-root symlinks are followed (os.Root permits them).
	for _, p := range []string{"inside.mkv", "inside2.mkv"} {
		r := e.probe("films", p)
		t.Logf("NOTE: symlink inside root %q -> %d (followed when it stays within the root)", p, r.Code)
		if r.Code != 200 {
			t.Errorf("inside-root symlink %q: %d %s", p, r.Code, r.Body)
		}
	}
	e.assertScratchEmpty()
}

func TestSpecialFiles(t *testing.T) {
	e := newEnv(t, func(c *Config) { c.ProbeTimeout = 5 * time.Second; c.ImageTimeout = 5 * time.Second })
	fifo := filepath.Join(e.root, "pipe.mkv")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Skip("mkfifo:", err)
	}
	// Nobody opens the other end: a blocking open would hang forever.
	done := make(chan resp, 2)
	go func() { done <- e.probe("films", "pipe.mkv") }()
	go func() { done <- e.frame("pipe.mkv", 64) }()
	for i := 0; i < 2; i++ {
		select {
		case r := <-done:
			if r.Code != 404 {
				t.Errorf("fifo: %d %s", r.Code, r.Body)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("FIFO request hung")
		}
	}
	// Same with a writer holding the FIFO open.
	w, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err == nil {
		defer w.Close()
		select {
		case r := <-func() chan resp { c := make(chan resp, 1); go func() { c <- e.probe("films", "pipe.mkv") }(); return c }():
			if r.Code != 404 {
				t.Errorf("fifo with writer: %d", r.Code)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("FIFO with writer hung")
		}
	}
	// A device node inside the root (needs privilege).
	if err := syscall.Mknod(filepath.Join(e.root, "zero-dev.mkv"), syscall.S_IFCHR|0o666, int(5<<8|1)); err == nil {
		start := time.Now()
		r := e.probe("films", "zero-dev.mkv")
		if r.Code != 404 || time.Since(start) > 3*time.Second {
			t.Errorf("char device: %d after %v", r.Code, time.Since(start))
		}
	}
	// A unix socket.
	// (Skipped: net.Listen("unix") paths are short-limited; a socket is not regular, same code path.)
	e.assertScratchEmpty()
}

// TestJSONErrorsAreTyped makes sure error bodies are valid worker errors.
func TestErrorBodyShape(t *testing.T) {
	e := newEnv(t, nil)
	r := e.probe("films", "../x")
	var eb worker.ErrorBody
	if err := json.Unmarshal(r.Body, &eb); err != nil || eb.Code == "" || eb.Message == "" {
		t.Errorf("body %s: %v", r.Body, err)
	}
	if ct := r.Header.Get("Content-Type"); ct != "application/json" {
		t.Errorf("content-type %q", ct)
	}
}
