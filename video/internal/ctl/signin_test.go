package ctl

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// runIn is fakeServer.run with stdin and a profile.
func (f *fakeServer) runIn(stdin string, args ...string) result {
	var out, errb bytes.Buffer
	env := Env{
		Stdout: &out, Stderr: &errb, Stdin: strings.NewReader(stdin), ConfigDir: f.cfg,
		Getenv: func(k string) string {
			if k == "MEDIAVAULT_CTL_SERVER" {
				return f.base()
			}
			return ""
		},
		OpenBrowser: func(string) error { return fmt.Errorf("no browser in this test") },
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	code := Run(ctx, args, env)
	return result{code, out.String(), errb.String()}
}

// signinFake adds the email, passkey and pairing routes to the fake. The
// passkey routes check what a server can check without the WebAuthn
// library: the client data (type, challenge, origin), the credential id,
// the user handle and that the signature counter moves forward.
type signinFake struct {
	*fakeServer
	mu sync.Mutex

	emailStarts []string
	verifies    []map[string]any

	challenge  string
	credential string
	counter    uint32
	registered bool
	passkeyID  string

	pairStatus string
	pairCodes  []string // user codes seen by lookup/approve/deny
	polls      int
}

const (
	goodCode      = "12345678"
	fakeRequestID = "cmVxdWVzdC1pZC1mb3ItdGhlLWZha2Utc2VydmVyLTE"
	userHandle    = "user-handle-bytes"
	deviceCode    = "secret-device-code-0123456789"
)

func newSigninFake(t *testing.T) *signinFake {
	s := &signinFake{fakeServer: newFake(t), pairStatus: "pending", passkeyID: "44444444-4444-4444-8444-444444444444"}
	m := s.mux
	m.HandleFunc("POST /core/v1/auth/email/start", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		decode(r, &req)
		s.mu.Lock()
		s.emailStarts = append(s.emailStarts, fmt.Sprint(req["email"]))
		s.mu.Unlock()
		writeJSON(w, 202, map[string]any{"request_id": fakeRequestID, "code_length": 8, "expires_in_ms": 600000})
	})
	m.HandleFunc("POST /core/v1/auth/email/verify", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		decode(r, &req)
		s.mu.Lock()
		s.verifies = append(s.verifies, req)
		s.mu.Unlock()
		if req["code"] != goodCode || req["request_id"] != fakeRequestID || req["email"] != "ann@example.com" || req["device_platform"] != "cli" || req["device_name"] == "" {
			problem(w, 401, "Unauthorized", "the code was not accepted", "invalid_email_code")
			return
		}
		s.fakeServer.mu.Lock()
		defer s.fakeServer.mu.Unlock()
		writeJSON(w, 200, s.issueLocked())
	})
	m.HandleFunc("POST /core/v1/auth/passkeys/register/start", s.authed(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.challenge = b64("register-challenge-" + randHexT())
		var exclude []any
		if s.registered {
			exclude = append(exclude, map[string]any{"id": s.credential, "transports": []string{"internal"}})
		}
		ch := s.challenge
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ceremony_id": "c1", "options": map[string]any{
			"challenge": ch, "rp_id": "127.0.0.1", "rp_name": "fake", "user_id": b64(userHandle),
			"user_name": "ann", "user_display_name": "Ann", "algorithms": []int{-7}, "timeout_ms": 300000,
			"exclude_credentials": exclude, "resident_key": "required", "user_verification": "preferred", "attestation": "none",
		}})
	}))
	m.HandleFunc("POST /core/v1/auth/passkeys/register/finish", s.authed(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			CeremonyID string `json:"ceremony_id"`
			Name       string `json:"name"`
			Credential struct {
				ID             string `json:"id"`
				ClientDataJSON string `json:"client_data_json"`
				Attestation    string `json:"attestation_object"`
			} `json:"credential"`
		}
		decode(r, &req)
		if !s.clientDataOK(req.Credential.ClientDataJSON, "webauthn.create") || req.Credential.Attestation == "" {
			problem(w, 401, "Unauthorized", "not accepted", "passkey_failed")
			return
		}
		s.mu.Lock()
		s.credential, s.registered, s.counter = req.Credential.ID, true, 0
		s.mu.Unlock()
		writeJSON(w, 201, map[string]any{"id": s.passkeyID, "name": req.Name, "created_at": 1, "last_used_at": nil,
			"user_verified": true, "backup_eligible": false, "backup_state": false, "transports": []string{"internal"}})
	}))
	m.HandleFunc("GET /core/v1/auth/passkeys", s.authed(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"items": []any{map[string]any{"id": s.passkeyID, "name": "laptop", "created_at": 1, "last_used_at": nil,
			"user_verified": true, "backup_eligible": false, "backup_state": false, "transports": []string{"internal"}}}, "next_cursor": nil})
	}))
	m.HandleFunc("DELETE /core/v1/auth/passkeys/{id}", s.authed(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r.PathValue("id") != s.passkeyID || !s.registered {
			problem(w, 404, "Not found", "no such passkey", "not_found")
			return
		}
		s.registered = false
		w.WriteHeader(204)
	}))
	m.HandleFunc("POST /core/v1/auth/passkey/start", func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.challenge = b64("login-challenge-" + randHexT())
		ch := s.challenge
		s.mu.Unlock()
		writeJSON(w, 200, map[string]any{"ceremony_id": "c2", "options": map[string]any{
			"challenge": ch, "rp_id": "127.0.0.1", "timeout_ms": 300000, "user_verification": "preferred"}})
	})
	m.HandleFunc("POST /core/v1/auth/passkey/finish", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Credential struct {
				ID                string `json:"id"`
				ClientDataJSON    string `json:"client_data_json"`
				AuthenticatorData string `json:"authenticator_data"`
				Signature         string `json:"signature"`
				UserHandle        string `json:"user_handle"`
			} `json:"credential"`
			DevicePlatform string `json:"device_platform"`
		}
		decode(r, &req)
		ad, _ := base64.RawURLEncoding.DecodeString(req.Credential.AuthenticatorData)
		s.mu.Lock()
		ok := s.registered && req.Credential.ID == s.credential && req.Credential.UserHandle == b64(userHandle) &&
			len(ad) >= 37 && binary.BigEndian.Uint32(ad[33:37]) > s.counter && req.Credential.Signature != "" && req.DevicePlatform == "cli"
		if ok {
			s.counter = binary.BigEndian.Uint32(ad[33:37])
		}
		s.mu.Unlock()
		if !ok || !s.clientDataOK(req.Credential.ClientDataJSON, "webauthn.get") {
			problem(w, 401, "Unauthorized", "not accepted", "passkey_failed")
			return
		}
		s.fakeServer.mu.Lock()
		defer s.fakeServer.mu.Unlock()
		writeJSON(w, 200, s.issueLocked())
	})
	m.HandleFunc("POST /core/v1/auth/pair/start", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"device_code": deviceCode, "user_code": "ABCDEFGH", "expires_in_ms": 600000, "interval_ms": 1000})
	})
	m.HandleFunc("POST /core/v1/auth/pair/poll", func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		decode(r, &req)
		s.mu.Lock()
		s.polls++
		st := s.pairStatus
		s.mu.Unlock()
		if req["device_code"] != deviceCode {
			problem(w, 400, "Bad request", "bad device code", "invalid_request")
			return
		}
		if st == "approved" {
			s.fakeServer.mu.Lock()
			defer s.fakeServer.mu.Unlock()
			writeJSON(w, 200, map[string]any{"status": "approved", "tokens": s.issueLocked()})
			return
		}
		writeJSON(w, 200, map[string]any{"status": st})
	})
	for _, verb := range []string{"lookup", "approve", "deny"} {
		m.HandleFunc("POST /core/v1/auth/pair/"+verb, s.authed(func(w http.ResponseWriter, r *http.Request) {
			var req map[string]any
			decode(r, &req)
			s.mu.Lock()
			s.pairCodes = append(s.pairCodes, verb+" "+fmt.Sprint(req["user_code"]))
			s.mu.Unlock()
			if verb == "lookup" {
				writeJSON(w, 200, map[string]any{"device_name": "Living room", "device_platform": "tvos", "requested_at": 1, "expires_at": 2})
				return
			}
			w.WriteHeader(204)
		}))
	}
	return s
}

func b64(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }

var hexN int

func randHexT() string { hexN++; return fmt.Sprint(hexN) }

func (s *signinFake) clientDataOK(cdB64, typ string) bool {
	b, err := base64.RawURLEncoding.DecodeString(cdB64)
	if err != nil {
		return false
	}
	var cd struct {
		Type, Challenge, Origin string
	}
	if json.Unmarshal(b, &cd) != nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return cd.Type == typ && cd.Challenge == s.challenge && cd.Origin == s.srv.URL
}

func TestLoginEmailAsksForTheCode(t *testing.T) {
	s := newSigninFake(t)
	r := s.runIn(goodCode+"\n", "login", "--email", "ann@example.com", "--device-name", "laptop")
	if r.code != 0 {
		t.Fatalf("login --email: %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	noSecrets(t, r)
	if len(s.emailStarts) != 1 || s.emailStarts[0] != "ann@example.com" {
		t.Errorf("starts %v", s.emailStarts)
	}
	if !strings.Contains(r.stderr, "a code of 8 digits, valid for 10m0s") || !strings.Contains(r.stdout, "Signed in to") {
		t.Errorf("output:\n%s\n%s", r.stdout, r.stderr)
	}
	if strings.Contains(r.stdout+r.stderr, goodCode) {
		t.Errorf("the code was printed back")
	}
	if p := s.readProfile(); p.RefreshToken == "" || p.DeviceID == "" {
		t.Errorf("profile %+v", p)
	}

	// The start's request id is printed, for a code entered later.
	if !strings.Contains(r.stderr, "Request id: "+fakeRequestID) {
		t.Errorf("the request id was not printed:\n%s", r.stderr)
	}
	if v := s.verifies[len(s.verifies)-1]; v["request_id"] != fakeRequestID {
		t.Errorf("verify sent request id %v, want the start's", v["request_id"])
	}

	// --code with --request-id verifies without sending a new code, and
	// keeps the device.
	r = s.runIn("", "login", "--email", "ann@example.com", "--request-id", fakeRequestID, "--code", "1234 5678")
	if r.code != 0 || len(s.emailStarts) != 1 {
		t.Fatalf("login --code: %d starts=%d %s", r.code, len(s.emailStarts), r.stderr)
	}
	if last := s.verifies[len(s.verifies)-1]; last["device_id"] != "33333333-3333-4333-8333-333333333333" || last["code"] != goodCode {
		t.Errorf("second verify sent %v", last)
	}

	r = s.runIn("", "login", "--email", "ann@example.com", "--request-id", fakeRequestID, "--code", "00000000")
	if r.code != ExitAuth || !strings.Contains(r.stderr, "invalid_email_code") || strings.Contains(r.stderr, "run `mediavaultctl login`") {
		t.Errorf("wrong code: %d %s", r.code, r.stderr)
	}
	r = s.runIn("\n", "login", "--email", "ann@example.com")
	if r.code != ExitAuth || !strings.Contains(r.stderr, "no code entered") {
		t.Errorf("empty code: %d %s", r.code, r.stderr)
	}
	// --code needs --email and --request-id (a code works only with its
	// start's id), and --request-id needs --code.
	for _, args := range [][]string{{"login", "--code", "1"}, {"login", "--email", "a@b", "--passkey"},
		{"login", "--email", "ann@example.com", "--code", "1"}, {"login", "--email", "ann@example.com", "--request-id", fakeRequestID}} {
		if r := s.runIn("", args...); r.code != ExitUsage {
			t.Errorf("%v: exit %d", args, r.code)
		}
	}
}

func TestPasskeyRegisterAndLogin(t *testing.T) {
	s := newSigninFake(t)
	if r := s.runIn("", "login", "--passkey"); r.code != ExitAuth || !strings.Contains(r.stderr, "holds no passkey") {
		t.Fatalf("login --passkey without a key: %d %s", r.code, r.stderr)
	}
	if r := s.runIn(goodCode+"\n", "login", "--email", "ann@example.com"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	r := s.runIn("", "passkey", "register", "--name", "laptop")
	if r.code != 0 || !strings.Contains(r.stdout, s.passkeyID) || !strings.Contains(r.stderr, "software test authenticator") {
		t.Fatalf("register: %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	keyPath := filepath.Join(s.cfg, "mediavaultctl", "default.passkey.json")
	if fi, err := os.Stat(keyPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("key file: %v %v", fi, err)
	}
	if r := s.runIn("", "passkey", "register"); r.code == 0 || !strings.Contains(r.stderr, "already registered") {
		t.Errorf("second register: %d %s", r.code, r.stderr)
	}
	if r := s.runIn("", "passkey", "list"); r.code != 0 || !strings.Contains(r.stdout, "THIS PROFILE") || !strings.Contains(r.stdout, "*") {
		t.Errorf("list: %d %s", r.code, r.stdout)
	}
	if r := s.runIn("", "logout"); r.code != 0 {
		t.Fatal(r.stderr)
	}
	// Two sign-ins: the counter is kept on disk between runs.
	for i := 0; i < 2; i++ {
		r = s.runIn("", "login", "--passkey")
		if r.code != 0 || !strings.Contains(r.stdout, "Signed in") {
			t.Fatalf("login --passkey %d: %d %s", i, r.code, r.stderr)
		}
		noSecrets(t, r)
	}
	if s.counter != 2 {
		t.Errorf("counter %d after two sign-ins", s.counter)
	}
	if r := s.runIn("", "passkey", "remove", s.passkeyID); r.code != 0 {
		t.Fatal(r.stderr)
	}
	if r := s.runIn("", "login", "--passkey"); r.code != ExitAuth || !strings.Contains(r.stderr, "passkey_failed") {
		t.Errorf("login with a removed passkey: %d %s", r.code, r.stderr)
	}
	// A new registration replaces the dead key.
	if r := s.runIn("", "passkey", "register"); r.code != 0 {
		t.Errorf("register after remove: %d %s", r.code, r.stderr)
	}
	// Another server: refused locally, nothing sent.
	if r := s.runIn("", "--server", "http://127.0.0.1:1", "login", "--passkey"); r.code != ExitAuth || !strings.Contains(r.stderr, "belongs to") {
		t.Errorf("other server: %d %s", r.code, r.stderr)
	}
}

func TestPairStartPollsAndSaves(t *testing.T) {
	s := newSigninFake(t)
	done := make(chan result, 1)
	go func() { done <- s.runIn("", "--profile", "tv", "pair", "start", "--device-name", "Living room") }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.mu.Lock()
		n := s.polls
		s.mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	s.mu.Lock()
	s.pairStatus = "approved"
	s.mu.Unlock()
	r := <-done
	if r.code != 0 || !strings.Contains(r.stderr, "ABCD-EFGH") || !strings.Contains(r.stdout, "Signed in") {
		t.Fatalf("pair start: %d\n%s\n%s", r.code, r.stdout, r.stderr)
	}
	if strings.Contains(r.stdout+r.stderr, deviceCode) {
		t.Errorf("the device code was printed")
	}
	noSecrets(t, r)
	if _, err := os.Stat(filepath.Join(s.cfg, "mediavaultctl", "tv.json")); err != nil {
		t.Errorf("tv profile: %v", err)
	}
	if s.polls < 2 {
		t.Errorf("%d polls", s.polls)
	}

	s.pairStatus = "denied"
	if r := s.runIn("", "--profile", "tv2", "pair", "start"); r.code != ExitAuth || !strings.Contains(r.stderr, "denied") {
		t.Errorf("denied: %d %s", r.code, r.stderr)
	}
	s.pairStatus = "expired"
	if r := s.runIn("", "--profile", "tv3", "pair", "start"); r.code != ExitAuth || !strings.Contains(r.stderr, "expired") {
		t.Errorf("expired: %d %s", r.code, r.stderr)
	}
	if r := s.runIn("", "pair", "start", "--platform", "toaster"); r.code != ExitUsage {
		t.Errorf("bad platform: %d", r.code)
	}
}

func TestPairApproverCommands(t *testing.T) {
	s := newSigninFake(t)
	if r := s.run("login"); r.code != 0 {
		// OpenBrowser of run follows the fake issuer.
		t.Fatal(r.stderr)
	}
	r := s.run("pair", "lookup", "abcd-efgh")
	if r.code != 0 || !strings.Contains(r.stdout, "Living room") || !strings.Contains(r.stdout, "tvos") {
		t.Errorf("lookup: %d %s", r.code, r.stdout)
	}
	if r := s.run("pair", "approve", "ABCD-EFGH", "--yes"); r.code != 0 || !strings.Contains(r.stdout, "Approved") {
		t.Errorf("approve: %d %q", r.code, r.stderr)
	}
	if r := s.run("pair", "deny", "ABCD-EFGH"); r.code != 0 || !strings.Contains(r.stdout, "Denied") {
		t.Errorf("deny: %d %s", r.code, r.stderr)
	}
	// approve shows what it approves first (a lookup), then approves.
	want := "lookup abcd-efgh|lookup ABCD-EFGH|approve ABCD-EFGH|deny ABCD-EFGH"
	if got := strings.Join(s.pairCodes, "|"); got != want {
		t.Errorf("codes sent: %s", got)
	}
	if r := s.run("pair", "approve"); r.code != ExitUsage {
		t.Errorf("approve without a code: %d", r.code)
	}
}

func TestServerInfoShowsSignInMethods(t *testing.T) {
	f := newFake(t)
	f.mux.HandleFunc("GET /core/v1/server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"name": "x", "version": "v", "api_version": "1", "setup_required": false,
			"sign_in": map[string]any{"oidc": false, "email": true, "passkey": true}})
	})
	// The download settings come from the video API.
	f.mux.HandleFunc("GET /api/v1/server", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"name": "x", "version": "v", "api_version": "1", "setup_required": false,
			"sign_in":   map[string]any{"oidc": false, "email": true, "passkey": true},
			"downloads": map[string]any{"enabled": false}})
	})
	for _, args := range [][]string{{"server"}, {"server", "info"}} {
		r := f.run(args...)
		if r.code != 0 || !strings.Contains(r.stdout, "email sign-in:") || !strings.Contains(r.stdout, "passkey sign-in:") {
			t.Errorf("%v: %d %s", args, r.code, r.stdout)
		}
	}
	if r := f.run("server", "bogus"); r.code != ExitUsage {
		t.Errorf("server bogus: %d", r.code)
	}
}

// TestMediavaultctlDoesNotImportWebAuthn walks every package of this module
// that mediavaultctl imports, directly or not: none may be core/passkey
// (which wraps the WebAuthn library) or import the library or the modules
// it brings. The software authenticator mediavaultctl uses is passkeytest,
// standard library only.
func TestMediavaultctlDoesNotImportWebAuthn(t *testing.T) {
	const module = "github.com/it-is-i-lobster-tail/mediavault/"
	root, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	// The library and the modules only it brought (webauthnModules).
	banned := webauthnModules(t, root, []string{"github.com/go-webauthn/webauthn", "github.com/go-webauthn/x", "github.com/fxamacker/cbor/v2",
		"github.com/golang-jwt/jwt/v5", "github.com/google/go-tpm", "github.com/tinylib/msgp", "github.com/philhofer/fwd",
		"github.com/go-viper/mapstructure/v2", "github.com/x448/float16", "golang.org/x/crypto"})
	fset := token.NewFileSet()
	seen := map[string]bool{}
	queue := []string{"video/cmd/mediavaultctl"}
	for len(queue) > 0 {
		dir := queue[0]
		queue = queue[1:]
		if seen[dir] {
			continue
		}
		seen[dir] = true
		if dir == "core/passkey" {
			t.Errorf("mediavaultctl imports core/passkey")
			continue
		}
		ents, err := os.ReadDir(filepath.Join(root, dir))
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range ents {
			n := e.Name()
			if e.IsDir() || !strings.HasSuffix(n, ".go") || strings.HasSuffix(n, "_test.go") {
				continue
			}
			f, err := parser.ParseFile(fset, filepath.Join(root, dir, n), nil, parser.ImportsOnly)
			if err != nil {
				t.Fatal(err)
			}
			for _, imp := range f.Imports {
				p := strings.Trim(imp.Path.Value, `"`)
				for _, b := range banned {
					if inModule(p, b) {
						t.Errorf("%s/%s imports %s", dir, n, p)
					}
				}
				if rest, ok := strings.CutPrefix(p, module); ok {
					queue = append(queue, rest)
				}
			}
		}
	}
	if !seen["core/passkey/passkeytest"] || !seen["video/internal/ctl"] {
		t.Errorf("the walk did not reach the packages it should (saw %v); check the test", seen)
	}

	// The build's own view, external packages included.
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Log("no go command: only the source walk ran")
		return
	}
	cmd := exec.Command(goBin, "list", "-deps", "-f", "{{.ImportPath}}", "./video/cmd/mediavaultctl")
	cmd.Dir = root
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	for _, p := range strings.Fields(string(out)) {
		if p == module+"core/passkey" {
			t.Errorf("mediavaultctl depends on %s", p)
		}
		for _, b := range banned {
			if inModule(p, b) {
				t.Errorf("mediavaultctl depends on %s", p)
			}
		}
	}
}

// webauthnModules is the set of modules no package but core/passkey
// may import: the fixed fallback list (the WebAuthn library and the
// modules it brought, golang.org/x/crypto among them) always, plus, when
// the go command is there, every module that `go list -deps
// ./core/passkey/...` builds and that nothing else of this module
// needs: the modules built for the direct imports of every other package
// of the module (its tests' included; core/passkey's own tests
// count as core/passkey) are subtracted. Derived from what is
// actually built, so a new transitive dependency of the library is
// banned without anyone editing a list, and a module the rest of the
// build also needs is not.
func webauthnModules(t *testing.T, root string, fallback []string) []string {
	t.Helper()
	const lib = "github.com/go-webauthn/webauthn"
	banned := slices.Clone(fallback)
	goBin, err := exec.LookPath("go")
	if err != nil {
		t.Log("no go command: banning the fixed list of WebAuthn modules")
		return banned
	}
	type pkg struct {
		path, module string
		std          bool
		imports      []string // with the tests' imports
	}
	list := func(args ...string) []pkg {
		t.Helper()
		cmd := exec.Command(goBin, append([]string{"list", "-e", "-f",
			"{{.ImportPath}}\t{{.Standard}}\t{{with .Module}}{{.Path}}{{end}}\t{{join .Imports \" \"}} {{join .TestImports \" \"}} {{join .XTestImports \" \"}}"},
			args...)...)
		cmd.Dir = root
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("go list %v: %v", args, err)
		}
		var ps []pkg
		for _, l := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			f := strings.SplitN(l, "\t", 4)
			if len(f) != 4 {
				continue
			}
			ps = append(ps, pkg{path: f[0], std: f[1] == "true", module: f[2], imports: strings.Fields(f[3])})
		}
		return ps
	}
	modules := func(ps []pkg) map[string]bool {
		m := map[string]bool{}
		for _, p := range ps {
			if !p.std && p.module != "" {
				m[p.module] = true
			}
		}
		return m
	}
	own := list("./...")
	if len(own) == 0 {
		t.Fatal("go list ./... listed nothing: check the test")
	}
	self := own[0].module
	passkeyPkg := self + "/core/passkey"
	var direct []string // what the module's other packages import
	for _, p := range own {
		if p.path == passkeyPkg {
			continue
		}
		for _, imp := range p.imports {
			if imp != passkeyPkg && !inModule(imp, self) {
				direct = append(direct, imp)
			}
		}
	}
	others := modules(list(append([]string{"-deps"}, direct...)...))
	derived := modules(list("-deps", "./core/passkey/..."))
	if !derived[lib] {
		t.Fatalf("go list -deps ./core/passkey/... does not build %s: check the test", lib)
	}
	for m := range derived {
		if m != self && !others[m] && !slices.Contains(banned, m) {
			banned = append(banned, m)
		}
	}
	return banned
}

// inModule reports whether the import path p is in module m.
func inModule(p, m string) bool { return p == m || strings.HasPrefix(p, m+"/") }
