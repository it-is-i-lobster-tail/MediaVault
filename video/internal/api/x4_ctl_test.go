package api_test

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/ctl"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/worker"
)

// x4Ctl signs cuemarkdctl in as Alice against the test server.
func x4Ctl(t *testing.T) (*env, func(args ...string) (int, string, string)) {
	t.Helper()
	e := newEnv(t, envOpts{limits: noLimits()})
	e.makePlayable()
	e.personas()
	cfgDir := t.TempDir()
	browser := func(authURL string) error {
		cb, err := e.is.Authorize(authURL)
		if err != nil {
			return err
		}
		resp, err := noRedirect.Get(cb.String())
		if err != nil {
			return err
		}
		resp.Body.Close()
		resp, err = http.Get(resp.Header.Get("Location"))
		if err != nil {
			return err
		}
		resp.Body.Close()
		return nil
	}
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		env := ctl.Env{Stdout: &out, Stderr: &errb, ConfigDir: cfgDir, OpenBrowser: browser, Getenv: func(string) string { return "" }}
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		code := ctl.Run(ctx, append([]string{"--server", e.ts.URL}, args...), env)
		return code, out.String(), errb.String()
	}
	e.is.SetIdentity(map[string]any{"sub": "sub-alice", "name": "Alice"})
	if code, out, errOut := run("login", "--device-name", "x4"); code != 0 {
		t.Fatalf("login: exit %d\n%s\n%s", code, out, errOut)
	}
	return e, run
}

// TestX4CtlNewSessionRules: one automatic new session, only for an nvenc
// session whose init is refused as unsupported; a working GPU is
// preflighted once and changes nothing.
func TestX4CtlNewSessionRules(t *testing.T) {
	e, run := x4Ctl(t)
	play := []string{"play", "--media-file", e.f.MatrixFileIDs[0], "--max-video-bit-rate", "4500000", e.f.MatrixID}
	gpu := worker.HealthVideo{NVENC: true, NVENCSlots: 2}

	// An nvenc session whose GPU works: one preflight, no new session.
	e.pw.SetHealth(gpu)
	before := e.pw.Counts().Init
	code, out, errOut := run(play...)
	if code != 0 || !strings.Contains(out, "nvenc") || strings.Contains(errOut, "new session") || e.pw.Counts().Init <= before {
		t.Fatalf("nvenc play: exit %d, %d init fetches\n%s\n%s", code, e.pw.Counts().Init-before, out, errOut)
	}
}
