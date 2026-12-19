package main

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestServeWithoutWebDir: with no MEDIAVAULT_WEB_DIR the server is the APIs
// alone. A path outside them is answered (a nil web handler once reached
// ServeHTTP and panicked), and an unknown path under an API is that API's
// own answer.
func TestServeWithoutWebDir(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	cmd := exec.Command(os.Args[0], "-test.run=^$", "--", "serve")
	cmd.Env = []string{
		asServer + "=1",
		"MEDIAVAULT_DATA_DIR=" + t.TempDir(),
		"MEDIAVAULT_KEY_FILE=" + testKeyFile(t),
		"MEDIAVAULT_STORE=fs", "MEDIAVAULT_STORE_DIR=" + t.TempDir(),
		"MEDIAVAULT_MEDIA_ROOTS=films=" + t.TempDir(),
		"MEDIAVAULT_MEDIA_URL=http://127.0.0.1:1",
		"MEDIAVAULT_LISTEN=" + addr,
		"MEDIAVAULT_VIDEO_WATCH=off",
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	up := false
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !up; time.Sleep(50 * time.Millisecond) {
		if res, err := http.Get("http://" + addr + "/api/v1/healthz"); err == nil {
			res.Body.Close()
			up = res.StatusCode == http.StatusOK
		}
	}
	if !up {
		cmd.Process.Kill()
		cmd.Wait()
		t.Fatalf("server did not come up:\n%s", stderr.String())
	}
	for _, path := range []string{"/", "/index.html", "/assets/x.js", "/favicon.ico", "/a/../b", "/api/v1/nothing", "/core/v1/nothing", "/v1/nothing"} {
		req, _ := http.NewRequest("GET", "http://"+addr+path, nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Errorf("GET %s: %v", path, err)
			continue
		}
		io.Copy(io.Discard, res.Body)
		res.Body.Close()
		if res.StatusCode != 401 && res.StatusCode != 404 {
			t.Errorf("GET %s: %d, want 401 or 404", path, res.StatusCode)
		}
		if strings.HasPrefix(path, "/api/v1/") && res.Header.Get("Content-Type") != "application/problem+json" {
			t.Errorf("GET %s: content type %q, want problem+json", path, res.Header.Get("Content-Type"))
		}
	}
	cmd.Process.Signal(syscall.SIGTERM)
	if err := cmd.Wait(); err != nil {
		t.Errorf("exit: %v", err)
	}
	if strings.Contains(stderr.String(), "panic") {
		t.Errorf("a panic in the log:\n%s", stderr.String())
	}
}
