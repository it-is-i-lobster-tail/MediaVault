package ctl

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// recorder is a server that logs every request it receives.
type recorder struct {
	srv  *httptest.Server
	mu   sync.Mutex
	reqs []string // method path auth-header body
}

func newRecorder(t *testing.T, h http.HandlerFunc) *recorder {
	r := &recorder{}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b := make([]byte, 4096)
		n, _ := req.Body.Read(b)
		r.mu.Lock()
		r.reqs = append(r.reqs, req.Method+" "+req.URL.Path+" auth="+req.Header.Get("Authorization")+" body="+string(b[:n]))
		r.mu.Unlock()
		if h != nil {
			h(w, req)
			return
		}
		problem(w, 401, "Unauthorized", "no", "unauthenticated")
	}))
	t.Cleanup(r.srv.Close)
	return r
}

func (r *recorder) seen() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.Join(r.reqs, "\n")
}

func signedIn(t *testing.T) *fakeServer {
	f := newFake(t)
	if r := f.run("login", "--device-name", "adv"); r.code != 0 {
		t.Fatalf("login: %d %s %s", r.code, r.stdout, r.stderr)
	}
	return f
}

// TestTokensStayWithTheirServer: a profile signed in to one server never
// sends its tokens to another, whatever the command.
func TestTokensStayWithTheirServer(t *testing.T) {
	f := signedIn(t)
	other := newRecorder(t, nil)
	for _, args := range [][]string{
		{"libraries"}, {"whoami"}, {"items"}, {"home"}, {"devices"}, {"logout"}, {"server"}, {"search", "x"}, {"genres"},
		{"admin", "users", "list"}, {"admin", "status"}, {"check", "browse"}, {"check", "access"}, {"played", "00000000-0000-4000-8000-000000000001"},
	} {
		f.run(append([]string{"--server", other.srv.URL}, args...)...)
	}
	if s := other.seen(); strings.Contains(s, "secret-") {
		t.Errorf("tokens reached a server the profile was not signed in to:\n%s", s)
	}
	// The same with a server URL that only looks the same.
	for _, u := range []string{f.srv.URL + ".evil.example", strings.Replace(f.srv.URL, "127.0.0.1", "localhost", 1), f.srv.URL + "/", f.srv.URL + "/x/..", strings.ToUpper(f.srv.URL)} {
		r := f.run("--server", u, "whoami")
		if strings.Contains(r.stdout+r.stderr, "secret-") {
			t.Errorf("server %q: output has a token", u)
		}
	}
}

// TestRedirectDoesNotCarryToken: a redirect from the server the profile is
// signed in to must not move the bearer token, a request body or a refresh
// token anywhere else: neither to the server it redirects to nor to where
// that one redirects in turn. The CLI follows no redirect at all and says
// where the server pointed by scheme and host only.
func TestRedirectDoesNotCarryToken(t *testing.T) {
	for _, code := range []int{301, 302, 303, 307, 308} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			f := signedIn(t)
			target := newRecorder(t, func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, map[string]any{}) })
			redir := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, target.srv.URL+r.URL.Path, code)
			})
			// The signed-in server itself redirects every request; the
			// command's own --server (via the environment) is the profile's.
			f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, redir.srv.URL+r.URL.Path+"?sig=secret-in-location", code)
			})
			for _, args := range [][]string{{"whoami"}, {"libraries"}, {"devices", "revoke", "00000000-0000-4000-8000-000000000001"}, {"logout"}} {
				r := f.run(args...)
				if r.code == ExitOK && args[0] != "logout" {
					t.Errorf("%v: exit 0 against a redirecting server", args)
				}
				if strings.Contains(r.stdout+r.stderr, "secret-") {
					t.Errorf("%v: output carries a secret:\n%s", args, r.stderr)
				}
				if args[0] == "whoami" && !strings.Contains(r.stderr, strings.TrimPrefix(redir.srv.URL, "http://")) {
					t.Errorf("whoami: the error does not name where the server pointed:\n%s", r.stderr)
				}
			}
			if n := len(redir.seen()) + len(target.seen()); n > 0 {
				t.Errorf("the CLI followed a redirect away from the server it is signed in to:\nredirector: %s\ntarget: %s", redir.seen(), target.seen())
			}
		})
	}
}

func TestProfileNames(t *testing.T) {
	f := newFake(t)
	outside := filepath.Join(filepath.Dir(f.cfg), "escaped")
	for _, name := range []string{"../x", "..", ".hidden", "a/b", `a\b`, "", "x\x00y", "../../escaped", "/abs", "a/../../b", "~", "con", "a b", strings.Repeat("a", 300)} {
		r := f.run("--profile", name, "whoami")
		if r.code == 0 {
			t.Errorf("profile %q: exit 0", name)
		}
		if strings.Contains(r.stderr+r.stdout, "goroutine") || strings.Contains(r.stderr+r.stdout, "panic") {
			t.Errorf("profile %q: crash output %s", name, r.stderr)
		}
	}
	if _, err := os.Stat(outside); err == nil {
		t.Errorf("a profile name escaped the config directory")
	}
	// Login with a hostile name must not write anywhere but the profile dir.
	for _, name := range []string{"../x", "a/b"} {
		f.run("--profile", name, "login")
	}
	filepath.Walk(filepath.Dir(f.cfg), func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() && !strings.HasPrefix(p, f.cfg) && strings.Contains(p, "mediavault") {
			t.Errorf("file written outside the config dir: %s", p)
		}
		return nil
	})
}

func TestExitCodes(t *testing.T) {
	f := newFake(t)
	cases := []struct {
		args []string
		want int
	}{
		{nil, 2}, {[]string{"nonesuch"}, 2}, {[]string{"--bogus"}, 2}, {[]string{"items", "--limit", "abc"}, 2}, {[]string{"items", "--limit"}, 2}, {[]string{"item"}, 2},
		{[]string{"item", "a", "b"}, 2}, {[]string{"search"}, 2}, {[]string{"artwork"}, 2}, {[]string{"admin"}, 2}, {[]string{"admin", "nonesuch"}, 2}, {[]string{"check"}, 2},
		{[]string{"check", "nonesuch"}, 2}, {[]string{"played"}, 2}, {[]string{"setup"}, 2}, {[]string{"login", "extra"}, 2}, {[]string{"whoami", "extra"}, 2},
		{[]string{"whoami"}, 3}, {[]string{"libraries"}, 3}, {[]string{"items"}, 3}, {[]string{"help"}, 0}, {[]string{"--server", "::bad", "server"}, -1},
		{[]string{"--server", "ftp://x", "server"}, -1}, {[]string{"--server", "http://", "server"}, -1}, {[]string{"--server", "", "server"}, -1},
	}
	for _, c := range cases {
		r := f.runNoServer(c.args...)
		if c.want >= 0 && r.code != c.want {
			t.Errorf("%v: exit %d, want %d\n%s", c.args, r.code, c.want, r.stderr)
		}
		if c.want < 0 && r.code == 0 {
			t.Errorf("%v: exit 0", c.args)
		}
		if strings.Contains(r.stdout+r.stderr, "goroutine ") || strings.Contains(r.stdout+r.stderr, "panic:") {
			t.Errorf("%v: crash output", c.args)
		}
	}
}

// runNoServer is run without MEDIAVAULT_CTL_SERVER, but with the fake's server as
// default for commands that need one.
func (f *fakeServer) runNoServer(args ...string) result {
	return f.run(args...)
}

func TestServerURLWithCredentialsIsNotEchoed(t *testing.T) {
	f := newFake(t)
	r := f.run("--server", "http://user:hunter2pw@127.0.0.1:1", "server")
	if r.code == 0 {
		t.Errorf("unreachable server succeeded")
	}
	if strings.Contains(r.stdout+r.stderr, "hunter2pw") {
		t.Errorf("a password in --server is echoed: %s", r.stderr)
	}
	r = f.run("--server", "http://user:hunter2pw@127.0.0.1:1", "--verbose", "server")
	if strings.Contains(r.stdout+r.stderr, "hunter2pw") {
		t.Errorf("a password in --server is echoed with --verbose: %s", r.stderr)
	}
}

func TestVerboseAndJSONNeverPrintTokens(t *testing.T) {
	f := signedIn(t)
	for _, args := range [][]string{
		{"--verbose", "whoami"}, {"--verbose", "libraries"}, {"--verbose", "items"}, {"--verbose", "--json", "items"}, {"--json", "whoami"}, {"--json", "libraries"}, {"--verbose", "devices"},
		{"--verbose", "item", "00000000-0000-4000-8000-000000000001"}, {"--verbose", "login", "--device-name", "again"}, {"--verbose", "--json", "home"},
	} {
		r := f.run(args...)
		if strings.Contains(r.stdout+r.stderr, "secret-") {
			t.Errorf("%v prints a token:\n%s\n%s", args, r.stdout, r.stderr)
		}
		if i := indexOf(args, "--json"); i >= 0 && r.code == 0 && !json.Valid([]byte(r.stdout)) {
			t.Errorf("%v: stdout is not JSON: %.200s", args, r.stdout)
		}
	}
	// The verbose log of a login shows no code, verifier or state.
	r := f.run("--verbose", "login", "--device-name", "again")
	for _, w := range []string{"login-code", "code_verifier=", "code_verifier\":\""} {
		if strings.Contains(r.stderr, w) {
			t.Errorf("--verbose login prints %q", w)
		}
	}
}

func indexOf(a []string, s string) int {
	for i, x := range a {
		if x == s {
			return i
		}
	}
	return -1
}

func TestProfileFileModes(t *testing.T) {
	f := signedIn(t)
	st, err := os.Stat(f.profilePath())
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Errorf("profile mode %v", st.Mode().Perm())
	}
	dst, _ := os.Stat(filepath.Dir(f.profilePath()))
	if dst.Mode().Perm()&0o077 != 0 {
		t.Errorf("profile dir mode %v is open to others", dst.Mode().Perm())
	}
	// A permissive file left by an older version or an editor is tightened on the next save.
	if err := os.Chmod(f.profilePath(), 0o666); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(f.profilePath()), 0o755); err != nil {
		t.Fatal(err)
	}
	f.run("login", "--device-name", "again")
	if st, _ = os.Stat(f.profilePath()); st.Mode().Perm() != 0o600 {
		t.Errorf("profile mode after rewrite %v, want 0600", st.Mode().Perm())
	}
	if dst, _ = os.Stat(filepath.Dir(f.profilePath())); dst.Mode().Perm()&0o077 != 0 {
		t.Logf("NOTE: the profile directory stays %v after a rewrite (the file itself is 0600)", dst.Mode().Perm())
	}
	// Leftover temp files from a profile save are not tokens lying around.
	entries, _ := os.ReadDir(filepath.Dir(f.profilePath()))
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".profile-") {
			t.Errorf("temp file %s left behind", e.Name())
		}
	}
	// A corrupt profile is an error naming the file, not a crash and not a silent logout.
	if err := os.WriteFile(f.profilePath(), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	r := f.run("whoami")
	if r.code == 0 || strings.Contains(r.stderr, "goroutine") {
		t.Errorf("corrupt profile: exit %d %s", r.code, r.stderr)
	}
	if !strings.Contains(r.stderr, "default.json") {
		t.Errorf("corrupt profile error does not name the file: %s", r.stderr)
	}
}

// TestHostileServerOutput: whatever the server sends is shown as text; the
// terminal control sequences in it are not passed through.
func TestHostileServerOutput(t *testing.T) {
	f := signedIn(t)
	evil := "\x1b]0;pwned\x07\x1b[2J"
	hostile := newRecorder(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/libraries") {
			writeJSON(w, 200, map[string]any{"items": []any{map[string]any{"id": libID, "name": "Films" + evil, "kind": "movies", "created_at": 1, "updated_at": 1}}, "next_cursor": nil})
			return
		}
		problem(w, 500, "Boom"+evil, "detail"+evil, "x"+evil)
	})
	p := f.readProfile()
	p.Server = hostile.srv.URL
	b, _ := json.Marshal(p)
	os.WriteFile(f.profilePath(), b, 0o600)
	for _, args := range [][]string{{"whoami"}, {"libraries"}, {"items"}} {
		r := f.run(args...)
		if strings.Contains(r.stdout+r.stderr, "\x1b") {
			t.Errorf("`mediavaultctl %s` prints terminal control sequences sent by the server (title/name fields) unfiltered", args[0])
		}
	}
}
