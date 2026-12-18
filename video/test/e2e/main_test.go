// Package e2e runs the real MediaVault, mediavault-media and mediavaultctl binaries
// together against the generated fixture library, with a fake OIDC issuer in
// the test process. Skipped with -short or without ffmpeg.
package e2e

import (
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

var (
	binDir  string // mediavault-video, mediavault-media, mediavaultctl
	fxDir   string // the fixture library
	skipWhy string
)

func repoRoot() string {
	wd, _ := os.Getwd() // test/e2e
	return filepath.Clean(filepath.Join(wd, "..", ".."))
}

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		skipWhy = "-short"
	} else if _, err := exec.LookPath("ffmpeg"); err != nil {
		skipWhy = "ffmpeg not installed"
	} else if _, err := exec.LookPath("ffprobe"); err != nil {
		skipWhy = "ffprobe not installed"
	}
	if skipWhy != "" {
		os.Exit(m.Run())
	}
	tmp, err := os.MkdirTemp("", "mediavault-e2e-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "e2e:", err)
		os.Exit(1)
	}
	code := func() int {
		binDir = filepath.Join(tmp, "bin")
		fxDir = filepath.Join(tmp, "fixtures")
		if pre := os.Getenv("E2E_BINDIR"); pre != "" {
			// Development shortcut: binaries built earlier (MediaVault,
			// mediavault-media, mediavaultctl, fixtures).
			binDir = pre
		} else {
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				fmt.Fprintln(os.Stderr, "e2e:", err)
				return 1
			}
			build := exec.Command("go", "build", "-o", binDir, "./cmd/mediavault-video", "./cmd/mediavault-media", "./cmd/mediavaultctl", "./tools/fixtures")
			build.Dir = repoRoot()
			build.Env = append(os.Environ(), "CGO_ENABLED=0")
			if out, err := build.CombinedOutput(); err != nil {
				fmt.Fprintf(os.Stderr, "e2e: go build: %v\n%s", err, out)
				return 1
			}
		}
		gen := exec.Command(filepath.Join(binDir, "fixtures"), "-out", fxDir)
		if out, err := gen.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "e2e: fixtures: %v\n%s", err, out)
			return 1
		}
		return m.Run()
	}()
	os.RemoveAll(tmp)
	dropSchemas()
	os.Exit(code)
}
