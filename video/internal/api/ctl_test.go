package api_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/ctl"
)

// TestCtlLoginAndLibraries runs mediavaultctl in-process against the real
// handler: login through the fake issuer, then list libraries.
func TestCtlLoginAndLibraries(t *testing.T) {
	e := newEnv(t, envOpts{limits: noLimits()})
	e.is.SetIdentity(map[string]any{"sub": "sub-ctl", "name": "Ctl User"})
	browser := func(authURL string) error {
		cb, err := e.is.Authorize(authURL)
		if err != nil {
			return err
		}
		resp, err := noRedirect.Get(cb.String()) // MediaVault's callback
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusFound {
			return fmt.Errorf("callback: %s", resp.Status)
		}
		resp, err = http.Get(resp.Header.Get("Location")) // the CLI's loopback
		if err != nil {
			return err
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("loopback page: %s", resp.Status)
		}
		return nil
	}
	cfgDir := t.TempDir()
	run := func(args ...string) (int, string, string) {
		var out, errb bytes.Buffer
		env := ctl.Env{Stdout: &out, Stderr: &errb, ConfigDir: cfgDir, OpenBrowser: browser,
			Getenv: func(string) string { return "" }}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		code := ctl.Run(ctx, append([]string{"--server", e.ts.URL}, args...), env)
		return code, out.String(), errb.String()
	}

	code, out, errOut := run("login", "--device-name", "ctl test")
	if code != 0 || !strings.Contains(out, "Ctl User") {
		t.Fatalf("login: exit %d\nstdout %s\nstderr %s", code, out, errOut)
	}
	code, out, errOut = run("libraries")
	if code != 0 {
		t.Fatalf("libraries: exit %d\nstdout %s\nstderr %s", code, out, errOut)
	}
	if strings.Contains(out, "Films") {
		t.Fatalf("a new user sees libraries: %s", out)
	}

	// Grant access; the CLI then lists the library.
	var uid string
	if err := e.f.DB.QueryRow(`SELECT id FROM users WHERE display_name = 'Ctl User'`).Scan(&uid); err != nil {
		t.Fatal(err)
	}
	if err := e.auth.SetLibraryAccess(context.Background(), uid, false, []string{e.f.Films.ID}); err != nil {
		t.Fatal(err)
	}
	code, out, errOut = run("libraries")
	if code != 0 || !strings.Contains(out, "Films") || strings.Contains(out, "Tube") {
		t.Fatalf("libraries: exit %d\nstdout %s\nstderr %s", code, out, errOut)
	}
}
