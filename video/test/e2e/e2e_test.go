package e2e

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"
)

func skipIfNeeded(t *testing.T) {
	t.Helper()
	if skipWhy != "" {
		t.Skip(skipWhy)
	}
}

type user struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	IsAdmin     bool   `json:"is_admin"`
}

// TestE2E is one story told in order; each step is a subtest and reads the
// state the earlier ones left behind.
func TestE2E(t *testing.T) {
	skipIfNeeded(t)
	st := newStack(t)
	st.startWorker()
	st.startServer()

	steps := []struct {
		name string
		fn   func(t *testing.T, st *stack)
	}{
		{"01_first_run", stepFirstRun},
		{"02_libraries_and_scans", stepLibraries},
		{"03_manifest_compare", stepManifest},
		{"04_check_flows", stepChecks},
		{"05_library_access", stepAccess},
		{"06_user_data", stepUserData},
		{"07_tokens", stepTokens},
		{"08_restarts", stepRestarts},
		{"09_operator_errors", stepOperatorErrors},
		{"10_playback", stepPlayback},
		{"11_progress", stepProgress},
		{"12_email_codes", stepEmailCodes},
		{"13_passkeys", stepPasskeys},
		{"14_pairing", stepPairing},
		{"15_watcher", stepWatcher},
		{"16_email_only_server", stepEmailOnly},
		{"17_hygiene", stepHygiene},
		{"18_log_shape", stepLogShape},
	}
	for _, s := range steps {
		if !t.Run(s.name, func(t *testing.T) { s.fn(t, st) }) {
			// keep going: later steps are written to cope, except where a
			// prerequisite is missing, which they check themselves.
			t.Logf("step %s failed", s.name)
		}
	}
}

func stepFirstRun(t *testing.T, st *stack) {
	var info struct {
		SetupRequired bool     `json:"setup_required"`
		Services      []string `json:"services"`
		Search        map[string]struct {
			At string `json:"at"`
		} `json:"search"`
	}
	r := st.mustCtl("anon", "--json", "server")
	if err := json.Unmarshal([]byte(r.out), &info); err != nil || !info.SetupRequired {
		t.Fatalf("server info before setup: %s", r.out)
	}
	// The suite runs mediavault without an audio configuration or a web
	// build, so video is the whole list, searched at the core.
	if len(info.Services) != 1 || info.Services[0] != "video" || len(info.Search) != 1 || info.Search["video"].At != "core" {
		t.Errorf("server info lists services %v, search %v; want video alone, at core", info.Services, info.Search)
	}
	// The setup code is on the server's stderr.
	var code string
	for i := 0; i < 50 && code == ""; i++ {
		if m := setupCodeRE.FindStringSubmatch(st.server.log.String()); m != nil {
			code = m[1]
		}
		time.Sleep(100 * time.Millisecond)
	}
	if code == "" {
		t.Fatalf("no setup code in the server log:\n%s", st.server.log.String())
	}
	st.setupCode = code

	// User A signs in.
	r = st.login("a", "sub-alice", "Alice Admin", "alice laptop")
	if r.code != 0 || !strings.Contains(r.out, "Alice Admin") {
		t.Fatalf("login A: %s", r)
	}
	if st.mustCtl("a", "--json", "whoami"); true {
		var me user
		st.ctlJSON("a", &me, "whoami")
		st.ids["A"] = me.ID
		if me.IsAdmin {
			t.Fatal("A is admin before claiming")
		}
	}
	// Admin routes are closed to A.
	if r := st.ctl("a", "admin", "status"); r.code == 0 {
		t.Fatalf("non-admin got admin status: %s", r)
	}

	wrong := "wrongcode-" + randHex(6)
	st.addSecret("wrong setup code attempt", wrong)
	r = st.ctl("a", "setup", "claim", wrong)
	if r.code == 0 || !strings.Contains(r.err, "invalid_setup_code") {
		t.Errorf("wrong setup code: %s", r)
	}
	r = st.ctl("a", "setup", "claim", st.setupCode)
	if r.code != 0 {
		t.Fatalf("claim with the right code: %s", r)
	}
	var me user
	st.ctlJSON("a", &me, "whoami")
	if !me.IsAdmin {
		t.Fatal("A is not admin after a successful claim")
	}
	// Single use: B (signed in) tries the same code.
	r = st.login("b", "sub-bob", "Bob Viewer", "bob phone")
	if r.code != 0 {
		t.Fatalf("login B: %s", r)
	}
	var b user
	st.ctlJSON("b", &b, "whoami")
	st.ids["B"] = b.ID
	if b.IsAdmin {
		t.Fatal("B is admin")
	}
	r = st.ctl("b", "setup", "claim", st.setupCode)
	if r.code == 0 {
		t.Fatalf("setup code worked a second time for B: %s", r)
	}
	var libs struct {
		Items []json.RawMessage `json:"items"`
	}
	st.ctlJSON("b", &libs, "libraries")
	if len(libs.Items) != 0 {
		t.Errorf("a new user sees %d libraries", len(libs.Items))
	}
	var info2 struct {
		SetupRequired bool `json:"setup_required"`
	}
	st.ctlJSON("anon", &info2, "server")
	if info2.SetupRequired {
		t.Error("server still says setup_required after the claim")
	}
	_ = os.Stdout
}
