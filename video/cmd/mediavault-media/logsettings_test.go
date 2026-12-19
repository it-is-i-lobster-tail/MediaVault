package main

import (
	"bytes"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// asWorker makes the test binary act as mediavault-media, so that a test
// can run the worker in a process of its own and stop it with a signal.
const asWorker = "MEDIAVAULT_TEST_AS_WORKER"

func TestMain(m *testing.M) {
	if os.Getenv(asWorker) == "1" {
		os.Exit(run(os.LookupEnv, os.Stderr))
	}
	os.Exit(m.Run())
}

// TestLogSettings: the worker writes text at the level asked for, every
// line naming the service and its version, and nothing to standard output.
func TestLogSettings(t *testing.T) {
	for _, bin := range []string{"ffmpeg", "ffprobe"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s is not installed", bin)
		}
	}
	for _, tc := range []struct {
		level, format string
		wantInfo      bool
	}{{"warn", "text", false}, {"info", "text", true}, {"warn", "json", false}} {
		t.Run(tc.level+"/"+tc.format, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := ln.Addr().String()
			ln.Close()
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = []string{
				asWorker + "=1",
				"PATH=" + os.Getenv("PATH"),
				"MEDIAVAULT_MEDIA_ROOTS=fx=" + t.TempDir(),
				"MEDIAVAULT_MEDIA_SCRATCH=" + t.TempDir(),
				"MEDIAVAULT_MEDIA_SCRATCH_ON_DISK=allow",
				"MEDIAVAULT_MEDIA_LISTEN=" + addr,
				"MEDIAVAULT_MEDIA_HWACCEL=none",
				"MEDIAVAULT_LOG_FORMAT=" + tc.format,
				"MEDIAVAULT_LOG_LEVEL=" + tc.level,
			}
			var stdout, stderr bytes.Buffer
			cmd.Stdout, cmd.Stderr = &stdout, &stderr
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			up := false
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline) && !up; time.Sleep(50 * time.Millisecond) {
				if res, err := http.Get("http://" + addr + "/healthz"); err == nil {
					res.Body.Close()
					up = res.StatusCode == http.StatusOK
				}
			}
			cmd.Process.Signal(syscall.SIGTERM)
			if err := cmd.Wait(); err != nil || !up {
				t.Fatalf("up %t, exit %v:\n%s", up, err, stderr.String())
			}
			if stdout.Len() != 0 {
				t.Errorf("standard output is not for logs: %q", stdout.String())
			}
			info := false
			key, svc := "level=INFO", " service=mediavault-media"
			if tc.format == "json" {
				key, svc = `"level":"INFO"`, `"service":"mediavault-media"`
			}
			for _, l := range strings.Split(strings.TrimSpace(stderr.String()), "\n") {
				if l == "" {
					continue
				}
				if strings.Contains(l, key) {
					info = true
				}
				if strings.Contains(l, "level=DEBUG") || strings.Contains(l, `"level":"DEBUG"`) ||
					!strings.Contains(l, svc) || !strings.Contains(l, "version") {
					t.Errorf("line of the wrong shape or level: %q", l)
				}
			}
			if info != tc.wantInfo {
				t.Errorf("INFO lines present = %t, want %t:\n%s", info, tc.wantInfo, stderr.String())
			}
		})
	}
}
