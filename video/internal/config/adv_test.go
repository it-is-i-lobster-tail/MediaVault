package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// allErrors flattens a joined error.
func allErrors(err error) []error {
	if err == nil {
		return nil
	}
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		var out []error
		for _, e := range j.Unwrap() {
			out = append(out, allErrors(e)...)
		}
		return out
	}
	return []error{err}
}

// TestEveryErrorNamesItsVariable: whatever is wrong, each reported problem
// is a *Error that names a MEDIAVAULT_ variable, so an operator can find it.
func TestEveryErrorNamesItsVariable(t *testing.T) {
	dir := t.TempDir()
	bad := map[string]string{
		"MEDIAVAULT_DATA_DIR": "rel", "MEDIAVAULT_MEDIA_ROOTS": "A=/x", "MEDIAVAULT_PUBLIC_URL": "ftp://x", "MEDIAVAULT_OIDC_ISSUER": "http://evil.example",
		"MEDIAVAULT_OIDC_CLIENT_SECRET": "s3cret", "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": filepath.Join(dir, "nope"), "MEDIAVAULT_OIDC_AUTO_PROVISION": "maybe",
		"MEDIAVAULT_OIDC_REDIRECTS": "http://evil.example/cb", "MEDIAVAULT_MEDIA_URL": "ftp://w", "MEDIAVAULT_TRUSTED_PROXIES": "10.0.0.1/99",
		"MEDIAVAULT_LOG_LEVEL": "loud", "MEDIAVAULT_LOG_FORMAT": "xml", "MEDIAVAULT_SERVER_NAME": strings.Repeat("n", 101),
	}
	_, err := LoadServer(envOf(bad))
	if err == nil {
		t.Fatal("no error")
	}
	seen := map[string]bool{}
	for _, e := range allErrors(err) {
		var ce *Error
		if !errors.As(e, &ce) {
			t.Errorf("error %q is not a *Error", e)
			continue
		}
		if !strings.HasPrefix(ce.Var, "MEDIAVAULT_") {
			t.Errorf("error %q does not name a variable", e)
		}
		seen[ce.Var] = true
		if strings.Contains(e.Error(), "s3cret") {
			t.Errorf("error echoes a secret: %v", e)
		}
	}
	for v := range bad {
		if !seen[v] {
			t.Errorf("no error names %s", v)
		}
	}
	// And the same for the worker.
	_, err = LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_MAX_CONCURRENT": "0", "MEDIAVAULT_MEDIA_ROOTS": "x"}))
	for _, e := range allErrors(err) {
		var ce *Error
		if !errors.As(e, &ce) {
			t.Errorf("worker error %q is not a *Error", e)
		}
	}
	if len(allErrors(err)) != 2 {
		t.Errorf("worker errors: %v", err)
	}
}

func TestParseRootsAdversarial(t *testing.T) {
	ok := []string{"a=/x", "a=/x,b=/y", "a-b_c0=/x y", " a = /x ,, b=/y,", "a=/x=y", "a=/with,comma-not"}
	for _, s := range ok {
		if _, err := ParseRoots(s); err != nil && s != "a=/with,comma-not" {
			t.Errorf("%q: %v", s, err)
		}
	}
	bad := []string{"", ",", "a", "a=", "=/x", "A=/x", "a b=/x", "a.b=/x", "../x=/x", "a=x", "a=./x", "a=/x/", "a=/x/../y", "a=/x//y", "a=/./x", "a=/x/.", "a=/x,a=/y", "a=/x,b=/x", strings.Repeat("a", 33) + "=/x", "é=/x", "a=~/x", "a=$HOME/x", "a=file:///x", "a=\\x", "a=C:\\x"}
	for _, s := range bad {
		if r, err := ParseRoots(s); err == nil {
			t.Errorf("%q accepted as %v", s, r)
		}
	}
}

func TestPublicURLAdversarial(t *testing.T) {
	good := map[string]string{
		"https://media.example": "https://media.example", "https://media.example/": "https://media.example", "https://media.example:8443/mediavault/": "https://media.example:8443/mediavault",
		"http://localhost:8080": "http://localhost:8080", "http://127.0.0.1:8080": "http://127.0.0.1:8080", "http://[::1]:8080": "http://[::1]:8080",
	}
	for in, want := range good {
		if got, err := parsePublicURL(in); err != nil || got != want {
			t.Errorf("%q -> %q, %v; want %q", in, got, err, want)
		}
	}
	bad := []string{
		"", "media.example", "//media.example", "ftp://media.example", "javascript:alert(1)", "https://", "https:///x", "https://user@media.example", "https://user:pw@media.example", "https://media.example?x=1",
		"https://media.example#f", "http://media.example", "http://localhost.evil.example", "http://127.0.0.1.nip.io", "http://127.0.0.1@evil.example", "https://media.example/../x", "https://media.example//x",
		"https://media.example/a/../b", "https://media.example/./x", "https://media.example:abc", "https://media example", "https://media.example\n", " https://media.example x",
		"http://0.0.0.0:8080", "http://evil.example:80@localhost", "http://localhost@evil.example",
	}
	for _, in := range bad {
		if got, err := parsePublicURL(in); err == nil {
			t.Errorf("%q accepted as %q", in, got)
		}
	}
}

func TestRedirectsAdversarial(t *testing.T) {
	good := []string{"http://127.0.0.1/callback", "http://localhost:3000/cb", "https://app.example/cb", "mediavaultctl://callback", "http://[::1]/cb", "com.example.app:/oauth"}
	for _, r := range good {
		if err := checkRedirect(r); err != nil {
			t.Errorf("%q: %v", r, err)
		}
	}
	bad := []string{"", "/cb", "//evil.example/cb", "http://evil.example/cb", "http://127.0.0.1.evil.example/cb", "http://localhost.evil.example/cb", "https://app.example/cb#frag", "https://app.example/cb?", "https://user@app.example/cb", "http://0.0.0.0/cb", "http://127.0.0.1@evil.example/cb"}
	for _, r := range bad {
		if err := checkRedirect(r); err == nil {
			t.Errorf("%q accepted", r)
		}
	}
}

func TestSecretFiles(t *testing.T) {
	dir := t.TempDir()
	w := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	base := func(secretFile string) map[string]string {
		return map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_OIDC_ISSUER": "https://id.example", "MEDIAVAULT_OIDC_CLIENT_ID": "c", "MEDIAVAULT_PUBLIC_URL": "https://m.example", "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": secretFile}
	}
	cases := []struct {
		name, path string
		want       string // secret, or "" for an error
	}{
		{"plain", w("a", "abc"), "abc"}, {"newline", w("b", "abc\n"), "abc"}, {"crlf", w("c", "abc\r\n"), "abc"}, {"padded", w("d", "  abc \n\n"), "abc"},
		{"empty", w("e", ""), ""}, {"blank", w("f", " \n\t\n"), ""}, {"missing", filepath.Join(dir, "missing"), ""}, {"directory", dir, ""},
		{"too large", w("g", strings.Repeat("a", 65<<10)), ""}, {"just fits", w("h", strings.Repeat("a", 64<<10)), strings.Repeat("a", 64<<10)},
		{"dev zero", "/dev/zero", ""}, {"dev null", "/dev/null", ""},
	}
	for _, c := range cases {
		s, err := LoadServer(envOf(base(c.path)))
		if c.want == "" {
			if err == nil {
				t.Errorf("%s: no error, secret length %d", c.name, len(s.OIDC.ClientSecret.Reveal()))
			} else if !strings.Contains(err.Error(), "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE") {
				t.Errorf("%s: %v does not name the variable", c.name, err)
			}
			continue
		}
		if err != nil || s.OIDC.ClientSecret.Reveal() != c.want {
			t.Errorf("%s: %q, %v", c.name, truncateStr(s.OIDC.ClientSecret.Reveal()), err)
		}
	}
	// A secret's content never appears in an error about it.
	p := w("i", "TOPSECRETVALUE"+strings.Repeat("x", 70<<10))
	_, err := LoadServer(envOf(base(p)))
	if err == nil || strings.Contains(err.Error(), "TOPSECRETVALUE") {
		t.Errorf("oversized secret: %v", err)
	}
	// The literal variable is refused without echoing its value.
	m := base(w("j", "ok"))
	m["MEDIAVAULT_OIDC_CLIENT_SECRET"] = "LITERALSECRET"
	_, err = LoadServer(envOf(m))
	if err == nil || strings.Contains(err.Error(), "LITERALSECRET") || !strings.Contains(err.Error(), "MEDIAVAULT_OIDC_CLIENT_SECRET") {
		t.Errorf("literal secret: %v", err)
	}
}

func truncateStr(s string) string {
	if len(s) > 20 {
		return s[:20] + "..."
	}
	return s
}

// TestSecretNeverPrintedAnyWay tries every way a program might print the
// configuration.
func TestSecretNeverPrintedAnyWay(t *testing.T) {
	dir := t.TempDir()
	sf := filepath.Join(dir, "s")
	const secret = "VERYSECRETCLIENTSECRET"
	if err := os.WriteFile(sf, []byte(secret), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_OIDC_ISSUER": "https://id.example", "MEDIAVAULT_OIDC_CLIENT_ID": "c", "MEDIAVAULT_PUBLIC_URL": "https://m.example", "MEDIAVAULT_OIDC_CLIENT_SECRET_FILE": sf}))
	if err != nil {
		t.Fatal(err)
	}
	outs := map[string]string{
		"%v": fmt.Sprintf("%v", c), "%+v": fmt.Sprintf("%+v", c), "%#v": fmt.Sprintf("%#v", c),
		"%v ptr": fmt.Sprintf("%v", &c), "%+v oidc": fmt.Sprintf("%+v", c.OIDC), "%#v oidc": fmt.Sprintf("%#v", c.OIDC), "%v oidc ptr": fmt.Sprintf("%v", &c.OIDC),
	}
	// Verbs wrong for the type are the point here, so they come from a
	// list rather than a constant format the linters would refuse.
	for _, verb := range []string{"%s", "%q", "%x"} {
		outs[verb] = fmt.Sprintf(verb, c)
		outs[verb+" oidc"] = fmt.Sprintf(verb, c.OIDC)
	}
	var jb bytes.Buffer
	slog.New(slog.NewJSONHandler(&jb, nil)).Info("cfg", "config", c, "oidc", c.OIDC, "ptr", &c)
	outs["slog json"] = jb.String()
	var tb bytes.Buffer
	slog.New(slog.NewTextHandler(&tb, nil)).Info("cfg", "config", c, "oidc", c.OIDC)
	outs["slog text"] = tb.String()
	var ab bytes.Buffer
	slog.New(slog.NewJSONHandler(&ab, nil)).Info("cfg", slog.Any("config", c.OIDC), slog.Group("g", slog.Any("x", c)))
	outs["slog group"] = ab.String()
	jm, _ := json.Marshal(c)
	outs["json.Marshal"] = string(jm)
	jm, _ = json.Marshal(c.OIDC)
	outs["json.Marshal oidc"] = string(jm)
	jm, _ = json.Marshal(map[string]any{"c": c})
	outs["json.Marshal nested"] = string(jm)
	for name, s := range outs {
		if strings.Contains(s, secret) {
			t.Run(name, func(t *testing.T) {
				t.Errorf("secret printed by %s: %.200s", name, s)
			})
		}
	}
	for name, v := range map[string]any{"Server": c, "OIDC": c.OIDC, "SignIn": c.SignIn, "Database": c.Database} {
		secrettest.NeverPrinted(t, name, v, []byte(secret))
	}
}

// TestUnvalidatedListenAddresses: addresses are not parsed until bind time,
// so a typo is reported by the OS without the variable that caused it.
func TestUnvalidatedListenAddresses(t *testing.T) {
	dir := t.TempDir()
	for _, bad := range []string{"not an address", "localhost", "127.0.0.1:99999", "127.0.0.1:-1", ":http-not-a-port-name", "http://127.0.0.1:8080", "[::1", "8080"} {
		_, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_LISTEN": bad}))
		if err == nil {
			t.Errorf("MEDIAVAULT_LISTEN=%q passes configuration and fails later at bind without naming the variable", bad)
		}
	}
	for _, bad := range []string{"not an address", "127.0.0.1:99999", "http://x"} {
		_, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_LISTEN": bad}))
		if err == nil {
			t.Errorf("MEDIAVAULT_MEDIA_LISTEN=%q passes configuration and fails later at bind without naming the variable", bad)
		}
	}
}

func TestWorkerAndMiscValues(t *testing.T) {
	for _, v := range []string{"0", "-1", "abc", "1e3", "1.5", "", " ", "99999999999999999999"} {
		w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_MAX_CONCURRENT": v}))
		switch strings.TrimSpace(v) {
		case "":
			if err != nil {
				t.Errorf("empty concurrency: %v", err)
			}
		default:
			if err == nil {
				t.Errorf("MEDIAVAULT_MEDIA_MAX_CONCURRENT=%q accepted (%d)", v, w.MaxConcurrent)
			}
		}
	}
	if w, err := LoadWorker(lookupOf(map[string]string{"MEDIAVAULT_MEDIA_ROOTS": "a=/x", "MEDIAVAULT_MEDIA_MAX_CONCURRENT": "100000"})); err == nil && w.MaxConcurrent > 1024 {
		t.Logf("NOTE: MEDIAVAULT_MEDIA_MAX_CONCURRENT=%d is accepted without an upper bound", w.MaxConcurrent)
	}
	for _, lv := range []string{"DEBUG", "Info", "WARN", "warning", "error", ""} {
		if _, err := parseLevel(lv); err != nil {
			t.Errorf("level %q: %v", lv, err)
		}
	}
	for _, lv := range []string{"trace", "fatal", "0", "4", "loud"} {
		if _, err := parseLevel(lv); err == nil {
			t.Errorf("level %q accepted", lv)
		}
	}
	dir := t.TempDir()
	// Decision: trust-all and very wide prefixes are a configuration error.
	for _, wide := range []string{"0.0.0.0/0", "::/0", "10.0.0.0/7", "2001::/15"} {
		if _, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_TRUSTED_PROXIES": wide})); err == nil || !strings.Contains(err.Error(), "MEDIAVAULT_TRUSTED_PROXIES") {
			t.Errorf("MEDIAVAULT_TRUSTED_PROXIES=%s: %v, want an error naming the variable", wide, err)
		}
	}
	c, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_SERVER_NAME": "Home\nServer", "MEDIAVAULT_TRUSTED_PROXIES": "::ffff:10.1.2.3, 10.0.0.0/8"}))
	if err != nil {
		t.Fatalf("%v", err)
	}
	if strings.ContainsAny(c.ServerName, "\r\n") {
		t.Logf("NOTE: MEDIAVAULT_SERVER_NAME with a newline is accepted and returned by /server")
	}
	for _, p := range c.TrustedProxies {
		if p.Addr().Is4In6() {
			t.Errorf("proxy %v kept in IPv4-mapped form: it would never match an IPv4 peer", p)
		}
	}
	var trustAll bool
	for _, p := range c.TrustedProxies {
		if p.Bits() == 0 {
			trustAll = true
		}
	}
	if trustAll {
		t.Logf("NOTE: MEDIAVAULT_TRUSTED_PROXIES=0.0.0.0/0 is accepted silently: every client may then choose its own rate-limit bucket")
	}
	for _, bad := range []string{"10.0.0.0/33", "10.0.0.1/-1", "banana", "10.0.0.256", "::g", "10.0.0.1/8/8", "10.0.0.1;10.0.0.2"} {
		if _, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_TRUSTED_PROXIES": bad})); err == nil {
			t.Errorf("trusted proxy %q accepted", bad)
		}
	}
	// Overlap checks are not made: record the behaviour.
	root := filepath.Join(dir, "media")
	_, err = LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": dir, "MEDIAVAULT_MEDIA_ROOTS": "a=" + dir + ",b=" + root}))
	if err == nil {
		t.Logf("NOTE: a media root equal to or containing the data directory, and nested roots, are accepted")
	}
}

func TestPublicURLPort(t *testing.T) {
	if got, err := parsePublicURL("https://media.example:99999"); err == nil {
		t.Errorf("MEDIAVAULT_PUBLIC_URL with port 99999 is accepted as %q: sign-in callbacks would point at an unreachable address", got)
	}
}
