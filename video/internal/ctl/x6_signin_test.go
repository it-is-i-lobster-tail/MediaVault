package ctl

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func x6Files(t *testing.T, dir string) []string {
	t.Helper()
	es, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

func x6SignedWithKey(t *testing.T) *signinFake {
	t.Helper()
	s := newSigninFake(t)
	if r := s.runIn(goodCode+"\n", "login", "--email", "ann@example.com"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if r := s.runIn("", "passkey", "register"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	return s
}

func TestX6PasskeyStateFilePermsAndNoLeftovers(t *testing.T) {
	s := x6SignedWithKey(t)
	dir := filepath.Join(s.cfg, "mediavaultctl")
	for i := range 3 {
		if r := s.runIn("", "login", "--passkey"); r.code != 0 {
			t.Fatalf("sign-in %d: %s", i, r.stderr)
		}
	}
	for _, n := range []string{"default.json", "default.passkey.json"} {
		fi, err := os.Stat(filepath.Join(dir, n))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v", n, fi, err)
		}
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("profile directory mode %v", fi.Mode().Perm())
	}
	for _, n := range x6Files(t, dir) {
		if strings.HasPrefix(n, ".profile-") {
			t.Errorf("temporary file %s left behind", n)
		}
	}
	// The key file keeps its mode even if a loose one was there before.
	kp := filepath.Join(dir, "default.passkey.json")
	if err := os.Chmod(kp, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := s.runIn("", "login", "--passkey"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if fi, _ := os.Stat(kp); fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v after a rewrite over a loose one", fi.Mode().Perm())
	}
}

func TestX6PasskeyCorruptStateFile(t *testing.T) {
	s := x6SignedWithKey(t)
	kp := filepath.Join(s.cfg, "mediavaultctl", "default.passkey.json")
	good, err := os.ReadFile(kp)
	if err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{
		"empty": "", "garbage": "\x00\x01not json", "null": "null", "array": "[]",
		"no authenticator": `{"server":"x","passkey_id":"y"}`, "null authenticator": `{"authenticator":null}`,
		"truncated":   string(good[:len(good)/2]),
		"wrong types": `{"server":1,"authenticator":"x"}`,
		"huge":        `{"server":"` + strings.Repeat("a", 4<<20) + `"}`,
	} {
		if err := os.WriteFile(kp, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"login", "--passkey"}, {"passkey", "list"}} {
			r := s.runIn("", args...)
			if args[0] == "login" && (r.code == 0 || r.code == ExitUsage) {
				t.Errorf("%s: login --passkey exit %d", name, r.code)
			}
			if strings.Contains(r.stderr, "panic") || strings.Contains(r.stderr, "goroutine") {
				t.Errorf("%s: %v panicked:\n%s", name, args, r.stderr)
			}
			noSecrets(t, r)
		}
		// The unreadable key is not silently replaced by a login: it stays as it was.
		got, _ := os.ReadFile(kp)
		if string(got) != content {
			t.Errorf("%s: a failed sign-in rewrote the key file", name)
		}
	}
	// A directory where the file should be.
	os.Remove(kp)
	if err := os.Mkdir(kp, 0o700); err != nil {
		t.Fatal(err)
	}
	if r := s.runIn("", "login", "--passkey"); r.code == 0 {
		t.Errorf("a directory as key file: exit 0")
	}
}

// A corrupt key file must not be an obstacle to registering a new one...
// or if it is, the error names the file so it can be removed.
func TestX6PasskeyRegisterOverCorruptFileSaysWhere(t *testing.T) {
	s := x6SignedWithKey(t)
	kp := filepath.Join(s.cfg, "mediavaultctl", "default.passkey.json")
	if err := os.WriteFile(kp, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := s.runIn("", "passkey", "register")
	if r.code != 0 && !strings.Contains(r.stderr, "default.passkey.json") {
		t.Errorf("register over a corrupt file: exit %d without naming the file:\n%s", r.code, r.stderr)
	}
}

func TestX6ProfilesAreIsolated(t *testing.T) {
	s := x6SignedWithKey(t)
	// Another profile on the same server holds no passkey and no tokens.
	r := s.runIn("", "--profile", "other", "login", "--passkey")
	if r.code != ExitAuth || !strings.Contains(r.stderr, "holds no passkey") {
		t.Errorf("other profile used the default's passkey: %d %s", r.code, r.stderr)
	}
	if r := s.runIn("", "--profile", "other", "whoami"); r.code == 0 {
		t.Errorf("other profile is signed in")
	}
	if r := s.runIn(goodCode+"\n", "--profile", "other", "login", "--email", "ann@example.com"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if r := s.runIn("", "--profile", "other", "logout"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	// Logging the other profile out leaves the first one's tokens and key.
	if _, err := os.Stat(filepath.Join(s.cfg, "mediavaultctl", "default.passkey.json")); err != nil {
		t.Errorf("default's key: %v", err)
	}
	if p := s.readProfile(); p.RefreshToken == "" {
		t.Errorf("default profile lost its tokens")
	}
}

// Profile names are file names: none may reach outside the directory, and
// one profile's file must never be another's. "a.passkey" is the name of
// profile "a"'s passkey file.
func TestX6ProfileNamesCannotCollideWithKeyFiles(t *testing.T) {
	s := x6SignedWithKey(t)
	dir := filepath.Join(s.cfg, "mediavaultctl")
	keyBefore, err := os.ReadFile(filepath.Join(dir, "default.passkey.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../evil", "a/b", `a\b`, ".hidden", "", "..", "x/../../y"} {
		r := s.runIn("", "--profile", name, "whoami")
		if r.code != ExitUsage {
			t.Errorf("profile %q: exit %d, want usage error", name, r.code)
		}
	}
	// Sign in under the colliding name, then log out of it.
	r := s.runIn(goodCode+"\n", "--profile", "default.passkey", "login", "--email", "ann@example.com")
	if r.code == 0 {
		if got, _ := os.ReadFile(filepath.Join(dir, "default.passkey.json")); string(got) != string(keyBefore) {
			t.Errorf("profile \"default.passkey\" overwrote the passkey file of profile \"default\"")
		}
	}
	s.runIn("", "--profile", "default.passkey", "logout")
	if got, err := os.ReadFile(filepath.Join(dir, "default.passkey.json")); err != nil || string(got) != string(keyBefore) {
		t.Errorf("the passkey file of profile \"default\" was changed or deleted through profile \"default.passkey\" (%v)", err)
	}
	if r := s.runIn("", "login", "--passkey"); r.code != 0 {
		t.Errorf("the default profile's passkey no longer works: %d %s", r.code, r.stderr)
	}
}

func TestX6NoSecretsInAnyOutput(t *testing.T) {
	s := x6SignedWithKey(t)
	var all []result
	for _, args := range [][]string{
		{"login", "--passkey"}, {"login", "--passkey", "--json", "--verbose"}, {"whoami"}, {"whoami", "--json", "--verbose"},
		{"passkey", "list", "--verbose"}, {"passkey", "register", "--verbose"}, {"devices", "--json"},
		{"pair", "lookup", "ABCD-EFGH", "--verbose"}, {"pair", "approve", "ABCDEFGH", "--yes", "--json", "--verbose"}, {"pair", "deny", "ABCD-EFGH"},
	} {
		all = append(all, s.runIn("", args...))
	}
	s.mu.Lock()
	s.pairStatus = "approved"
	s.mu.Unlock()
	all = append(all, s.runIn("", "--verbose", "pair", "start", "--timeout", "10s"))
	all = append(all, s.runIn("", "--json", "--verbose", "pair", "start", "--timeout", "10s"))
	s.mu.Lock()
	s.pairStatus = "denied"
	s.mu.Unlock()
	all = append(all, s.runIn("", "--verbose", "pair", "start", "--timeout", "10s"))
	// A failed email verify with the code on the command line.
	all = append(all, s.runIn("", "login", "--email", "ann@example.com", "--request-id", fakeRequestID, "--code", "87654321", "--verbose"))
	for i, r := range all {
		noSecrets(t, r)
		out := r.stdout + r.stderr
		for _, secret := range []string{deviceCode, goodCode, "87654321", "register-challenge", "login-challenge"} {
			if strings.Contains(out, secret) {
				t.Errorf("run %d printed %q:\n%s", i, secret, out)
			}
		}
	}
	// The key file's private key is never printed by a listing either.
	kb, _ := os.ReadFile(filepath.Join(s.cfg, "mediavaultctl", "default.passkey.json"))
	for _, r := range all {
		for _, line := range strings.Fields(string(kb)) {
			if len(line) > 40 && strings.Contains(r.stdout+r.stderr, strings.Trim(line, `",`)) {
				t.Errorf("part of the key file printed: %.40s...", line)
			}
		}
	}
}

// Whatever the server sends reaches the terminal without control bytes.
func TestX6ServerTextIsFilteredInOutput(t *testing.T) {
	f := newFake(t)
	evil := "Ann\x1b]0;pwned\x07\x1b[2J\u0085\x00\rX"
	f.mux.HandleFunc("POST /core/v1/auth/pair/lookup", f.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"device_name": evil, "device_platform": "tvos", "app_version": evil, "requested_at": 1, "expires_at": 2})
	}))
	f.mux.HandleFunc("GET /core/v1/auth/passkeys", f.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"items": []any{map[string]any{"id": "44444444-4444-4444-8444-444444444444", "name": evil, "created_at": 1,
			"user_verified": true, "backup_eligible": false, "backup_state": false, "transports": []string{evil}}}, "next_cursor": nil})
	}))
	f.mux.HandleFunc("POST /core/v1/auth/pair/start", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"device_code": "dc-secret", "user_code": "AB" + evil, "expires_in_ms": 600000, "interval_ms": 1000})
	})
	f.mux.HandleFunc("POST /core/v1/auth/pair/poll", func(w http.ResponseWriter, r *http.Request) {
		problem(w, 400, "Bad\x1b[31m", "bad "+evil, "invalid_request")
	})
	if r := f.run("login"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	for _, args := range [][]string{{"pair", "lookup", "ABCDEFGH"}, {"passkey", "list"}, {"pair", "start", "--timeout", "5s"}} {
		r := f.run(args...)
		for _, out := range []string{r.stdout, r.stderr} {
			for _, bad := range []string{"\x1b", "\x07", "\x00", "\r", "\u0085"} {
				if strings.Contains(out, bad) {
					t.Errorf("%v: output holds %q:\n%q", args, bad, out)
				}
			}
		}
		noSecrets(t, r)
		if strings.Contains(r.stdout+r.stderr, "dc-secret") {
			t.Errorf("%v printed the device code", args)
		}
	}
}

// A pairing the person gives up on (interrupt) or the server refuses must
// leave no profile, no half-written one and no temporary file.
func TestX6PairStartInterruptedLeavesNoProfile(t *testing.T) {
	s := newSigninFake(t)
	dir := filepath.Join(s.cfg, "mediavaultctl")
	ctx, cancel := context.WithCancel(context.Background())
	var out, errb strings.Builder
	env := Env{Stdout: &out, Stderr: &errb, Stdin: strings.NewReader(""), ConfigDir: s.cfg,
		Getenv: func(k string) string {
			if k == "MEDIAVAULT_CTL_SERVER" {
				return s.base()
			}
			return ""
		}}
	done := make(chan int)
	go func() { done <- Run(ctx, []string{"pair", "start"}, env) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		s.mu.Lock()
		p := s.polls
		s.mu.Unlock()
		if p >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("pair start never polled")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Approve while cancelling: whichever wins, nothing half written.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); cancel() }()
	go func() {
		defer wg.Done()
		s.mu.Lock()
		s.pairStatus = "approved"
		s.mu.Unlock()
	}()
	var code int
	select {
	case code = <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("pair start ignored the cancellation")
	}
	wg.Wait()
	_, statErr := os.Stat(filepath.Join(dir, "default.json"))
	if code != 0 && statErr == nil {
		t.Errorf("an interrupted pairing (exit %d) left a profile", code)
	}
	if code == 0 && statErr != nil {
		t.Errorf("an approved pairing wrote no profile: %v", statErr)
	}
	if es, err := os.ReadDir(dir); err == nil {
		for _, e := range es {
			if strings.HasPrefix(e.Name(), ".profile-") {
				t.Errorf("leftover %s", e.Name())
			}
		}
	}
	if strings.Contains(out.String()+errb.String(), deviceCode) {
		t.Error("device code printed")
	}
}

func TestX6PairStartDeniedExpiredAndTimeoutLeaveNoProfile(t *testing.T) {
	for _, st := range []string{"denied", "expired", "pending"} {
		s := newSigninFake(t)
		s.mu.Lock()
		s.pairStatus = st
		s.mu.Unlock()
		r := s.runIn("", "pair", "start", "--timeout", "2500ms")
		if r.code == 0 {
			t.Errorf("%s: exit 0", st)
		}
		if _, err := os.Stat(filepath.Join(s.cfg, "mediavaultctl", "default.json")); err == nil {
			t.Errorf("%s: a profile was written", st)
		}
		noSecrets(t, r)
		if strings.Contains(r.stdout+r.stderr, deviceCode) {
			t.Errorf("%s: device code printed", st)
		}
	}
}

// An existing session is not lost when a later pairing fails.
func TestX6FailedPairKeepsExistingProfile(t *testing.T) {
	s := newSigninFake(t)
	if r := s.runIn(goodCode+"\n", "login", "--email", "ann@example.com"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	before, _ := os.ReadFile(s.profilePath())
	s.mu.Lock()
	s.pairStatus = "denied"
	s.mu.Unlock()
	if r := s.runIn("", "pair", "start", "--timeout", "3s"); r.code == 0 {
		t.Fatal("denied pairing succeeded")
	}
	after, _ := os.ReadFile(s.profilePath())
	if string(before) != string(after) {
		t.Errorf("a denied pairing changed the signed-in profile")
	}
}
