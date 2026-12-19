package main

import (
	"bytes"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// mainRun runs main in a process of its own with only env set.
func mainRun(t *testing.T, env []string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^$", "--"}, args...)...)
	cmd.Env = append([]string{asMain + "=1"}, env...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	code = 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return o.String(), e.String(), code
}

// TestMainDispatchesEdgeAndTheServerCommands: `mediavault edge` reaches the
// edge node (its own settings, its own prefix, exit 2 for a missing
// setting) and every other word still goes to the server's command line
// under servercmd.Main (MV-103).
func TestMainDispatchesEdgeAndTheServerCommands(t *testing.T) {
	_, stderr, code := mainRun(t, nil, "edge")
	if code != 2 || !strings.Contains(stderr, "mediavault edge: MEDIAVAULT_EDGE_CORE_URL: ") {
		t.Errorf("edge with no settings: exit %d, stderr %q", code, stderr)
	}
	stdout, stderr, code := mainRun(t, nil, "version")
	if code != 0 || strings.TrimSpace(stdout) == "" || stderr != "" {
		t.Errorf("version: exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	_, stderr, code = mainRun(t, nil, "frobnicate")
	if code != 2 || !strings.Contains(stderr, `mediavault: unknown command "frobnicate"`) {
		t.Errorf("unknown command: exit %d, stderr %q", code, stderr)
	}
	// edge is the first word only: later it is an argument like any other.
	_, stderr, code = mainRun(t, nil, "serve", "edge")
	if code != 2 || !strings.Contains(stderr, "serve takes no arguments") {
		t.Errorf("serve edge: exit %d, stderr %q", code, stderr)
	}
}
