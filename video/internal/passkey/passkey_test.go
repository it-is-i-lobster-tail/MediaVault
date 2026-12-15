package passkey_test

import (
	"bytes"
	"errors"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/passkey/passkeytest"
)

const (
	rpID   = "cuemarkd.test"
	origin = "https://cuemarkd.test"
)

func newSvc(t *testing.T) *passkey.Service {
	t.Helper()
	s, err := passkey.New(passkey.Config{RPID: rpID, RPName: "cueMarkD", Origin: origin})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// register runs a whole registration for a fresh user with handle h.
func register(t *testing.T, s *passkey.Service, a *passkeytest.Authenticator, h string) passkey.Credential {
	t.Helper()
	u := passkey.User{Handle: []byte(h), Name: h, DisplayName: h}
	opts, state, err := s.BeginRegistration(u)
	if err != nil {
		t.Fatal(err)
	}
	if opts.ResidentKey != "required" || opts.UserVerification != "preferred" || opts.Attestation != "none" || opts.RPID != rpID {
		t.Fatalf("options %+v", opts)
	}
	reg, err := a.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.FinishRegistration(u, state, passkey.RegistrationResponse{
		CredentialID: reg.CredentialID, ClientDataJSON: reg.ClientDataJSON, AttestationObject: reg.AttestationObject, Transports: reg.Transports,
	})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func assertion(a passkeytest.Assertion) passkey.AssertionResponse {
	return passkey.AssertionResponse{CredentialID: a.CredentialID, ClientDataJSON: a.ClientDataJSON,
		AuthenticatorData: a.AuthenticatorData, Signature: a.Signature, UserHandle: a.UserHandle}
}

func TestRegisterAndSignIn(t *testing.T) {
	s := newSvc(t)
	a, err := passkeytest.New(origin)
	if err != nil {
		t.Fatal(err)
	}
	c := register(t, s, a, "user-a")
	if !bytes.Equal(c.ID, a.CredentialID) || len(c.PublicKey) == 0 || !c.UserVerified {
		t.Fatalf("credential %+v", c)
	}
	users := map[string]passkey.User{"user-a": {Handle: []byte("user-a"), Credentials: []passkey.Credential{c}}}
	lookup := func(id, h []byte) (passkey.User, error) {
		u, ok := users[string(h)]
		if !ok {
			return passkey.User{}, errors.New("unknown")
		}
		return u, nil
	}
	for i := 1; i <= 2; i++ {
		opts, state, err := s.BeginLogin()
		if err != nil {
			t.Fatal(err)
		}
		as, err := a.Get(opts.RPID, opts.Challenge)
		if err != nil {
			t.Fatal(err)
		}
		u, got, err := s.FinishLogin(state, assertion(as), lookup)
		if err != nil {
			t.Fatalf("sign-in %d: %v", i, err)
		}
		if string(u.Handle) != "user-a" || got.SignCount != uint32(i) {
			t.Fatalf("sign-in %d: %s count %d", i, u.Handle, got.SignCount)
		}
		users["user-a"] = passkey.User{Handle: []byte("user-a"), Credentials: []passkey.Credential{got}}
	}

	// The counter going back is refused as a possible clone.
	a.SignCount = 0
	opts, state, _ := s.BeginLogin()
	as, _ := a.Get(opts.RPID, opts.Challenge)
	if _, _, err := s.FinishLogin(state, assertion(as), lookup); !errors.Is(err, passkey.ErrCounterRegressed) {
		t.Fatalf("regressed counter: %v", err)
	}
}

func TestVerificationFailures(t *testing.T) {
	s := newSvc(t)
	a, _ := passkeytest.New(origin)
	c := register(t, s, a, "user-a")
	b, _ := passkeytest.New(origin)
	cb := register(t, s, b, "user-b")
	users := map[string]passkey.User{
		"user-a": {Handle: []byte("user-a"), Credentials: []passkey.Credential{c}},
		"user-b": {Handle: []byte("user-b"), Credentials: []passkey.Credential{cb}},
	}
	byCred := func(id, h []byte) (passkey.User, error) {
		// The real lookup finds the credential's owner by credential id.
		for _, u := range users {
			if bytes.Equal(u.Credentials[0].ID, id) {
				return u, nil
			}
		}
		return passkey.User{}, errors.New("unknown credential")
	}
	try := func(name string, mut func(*passkeytest.Assertion), prep func()) {
		t.Helper()
		a.Origin, a.RPID = origin, rpID
		if prep != nil {
			prep()
		}
		opts, state, err := s.BeginLogin()
		if err != nil {
			t.Fatal(err)
		}
		as, err := a.Get(opts.RPID, opts.Challenge)
		if err != nil {
			t.Fatal(err)
		}
		if mut != nil {
			mut(&as)
		}
		if _, _, err := s.FinishLogin(state, assertion(as), byCred); !errors.Is(err, passkey.ErrFailed) {
			t.Errorf("%s: %v, want ErrFailed", name, err)
		}
	}
	try("origin mismatch", nil, func() { a.Origin = "https://evil.test" })
	try("rp id mismatch", func(as *passkeytest.Assertion) {
		other := *a
		other.RPID = "evil.test"
		x, _ := other.Get("evil.test", []byte("0123456789abcdef0123"))
		as.AuthenticatorData = x.AuthenticatorData
	}, nil)
	try("bad signature", func(as *passkeytest.Assertion) { as.Signature[len(as.Signature)-1] ^= 1 }, nil)
	try("user A's credential with user B's handle", func(as *passkeytest.Assertion) { as.UserHandle = []byte("user-b") }, nil)
	try("unknown credential", func(as *passkeytest.Assertion) { as.CredentialID = []byte("nope-nope-nope-1") }, nil)

	// A ceremony's state answers only its own challenge.
	_, state1, _ := s.BeginLogin()
	opts2, _, _ := s.BeginLogin()
	as, _ := a.Get(rpID, opts2.Challenge)
	if _, _, err := s.FinishLogin(state1, assertion(as), byCred); !errors.Is(err, passkey.ErrFailed) {
		t.Errorf("other ceremony's challenge: %v", err)
	}

	// Registration state is bound to its user.
	ua := passkey.User{Handle: []byte("user-a"), Name: "a", DisplayName: "a"}
	opts, state, _ := s.BeginRegistration(ua)
	n, _ := passkeytest.New(origin)
	reg, _ := n.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	ub := passkey.User{Handle: []byte("user-b"), Name: "b", DisplayName: "b"}
	if _, err := s.FinishRegistration(ub, state, passkey.RegistrationResponse{CredentialID: reg.CredentialID, ClientDataJSON: reg.ClientDataJSON, AttestationObject: reg.AttestationObject}); err == nil {
		t.Error("registration finished for another user")
	}
	// A registration from another origin is refused.
	opts, state, _ = s.BeginRegistration(ua)
	n.Origin = "https://evil.test"
	reg, _ = n.Create(opts.RPID, opts.Challenge, opts.UserHandle)
	if _, err := s.FinishRegistration(ua, state, passkey.RegistrationResponse{CredentialID: reg.CredentialID, ClientDataJSON: reg.ClientDataJSON, AttestationObject: reg.AttestationObject}); !errors.Is(err, passkey.ErrFailed) {
		t.Errorf("registration from another origin: %v", err)
	}
}

func TestConfig(t *testing.T) {
	for _, c := range []passkey.Config{
		{RPID: "127.0.0.1", RPName: "x", Origin: "https://127.0.0.1"},
		{RPID: "", RPName: "x", Origin: origin},
		{RPID: rpID, RPName: "", Origin: origin},
		{RPID: rpID, RPName: "x", Origin: "http://cuemarkd.test"},
	} {
		if _, err := passkey.New(c); err == nil {
			t.Errorf("%+v accepted", c)
		}
	}
	if _, err := passkey.New(passkey.Config{RPID: "localhost", RPName: "x", Origin: "http://localhost:8080"}); err != nil {
		t.Errorf("localhost: %v", err)
	}
}

// TestOnlyThisPackageImportsWebAuthn: the WebAuthn library and the modules
// only internal/passkey needs (see webauthnModules) are imported by
// internal/passkey's own source alone: every other package of the module,
// whatever its build tags, and every test (internal/passkey's included)
// is checked on the direct imports of its files. passkeytest, which the
// CLI may use, imports none of it.
func TestOnlyThisPackageImportsWebAuthn(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	banned := webauthnModules(t, root, []string{"github.com/go-webauthn/webauthn", "github.com/go-webauthn/x", "github.com/fxamacker/cbor/v2",
		"github.com/golang-jwt/jwt/v5", "github.com/google/go-tpm", "github.com/tinylib/msgp", "github.com/philhofer/fwd",
		"github.com/go-viper/mapstructure/v2", "github.com/x448/float16", "golang.org/x/crypto"})
	fset := token.NewFileSet()
	seen := 0
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); (strings.HasPrefix(n, ".") && p != root) || n == "clients" || n == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".go") {
			return nil
		}
		f, err := parser.ParseFile(fset, p, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		allowed := filepath.ToSlash(filepath.Dir(rel)) == "internal/passkey" && !strings.HasSuffix(rel, "_test.go")
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			for _, b := range banned {
				if inModule(path, b) {
					seen++
					if !allowed {
						t.Errorf("%s imports %s", rel, path)
					}
				}
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if seen == 0 {
		t.Fatal("found no import of the WebAuthn library at all; check the test")
	}
	if _, err := os.Stat(filepath.Join(root, "internal", "passkey", "passkey.go")); err != nil {
		t.Fatal(err)
	}
}

// TestWebAuthnModulesDerivedFromTheBuild: without the fixed list, the
// derivation alone bans golang.org/x/crypto (built only for
// internal/passkey, although the module graph reaches it from other
// requirements too) and the library, and leaves modules the rest of the
// build needs (golang.org/x/sys for the database, google/uuid for the
// generated API) alone.
func TestWebAuthnModulesDerivedFromTheBuild(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	got := webauthnModules(t, root, nil)
	for _, m := range []string{"github.com/go-webauthn/webauthn", "github.com/go-webauthn/x", "golang.org/x/crypto", "github.com/fxamacker/cbor/v2"} {
		if !slices.Contains(got, m) {
			t.Errorf("%s not banned; derived %v", m, got)
		}
	}
	for _, m := range []string{"golang.org/x/sys", "github.com/google/uuid", "modernc.org/sqlite", "github.com/it-is-i-lobster-tail/mediavault"} {
		if slices.Contains(got, m) {
			t.Errorf("%s banned, but the rest of the build needs it", m)
		}
	}
}

// webauthnModules is the set of modules no package but internal/passkey
// may import: the fixed fallback list (the WebAuthn library and the
// modules it brought, golang.org/x/crypto among them) always, plus, when
// the go command is there, every module that `go list -deps
// ./internal/passkey/...` builds and that nothing else of this module
// needs: the modules built for the direct imports of every other package
// of the module (its tests' included; internal/passkey's own tests
// count as internal/passkey) are subtracted. Derived from what is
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
	// The module root is the MediaVault repository; this package's import
	// path is asked of the go command rather than built from the module's.
	passkeyPkg := list("./internal/passkey")[0].path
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
	derived := modules(list("-deps", "./internal/passkey/..."))
	if !derived[lib] {
		t.Fatalf("go list -deps ./internal/passkey/... does not build %s: check the test", lib)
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
