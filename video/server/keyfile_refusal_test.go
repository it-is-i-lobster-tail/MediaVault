package server

import (
	"context"
	"crypto/hkdf"
	"crypto/sha512"
	"encoding/base64"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/authapi/coregen"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/config"
)

// keyEnv is a complete, valid serve environment around keyFile; the
// returned snapshot lists everything below base.
type keyEnv struct {
	base, data, media string
	env               map[string]string
}

func newKeyEnv(t *testing.T) keyEnv {
	t.Helper()
	base := t.TempDir()
	e := keyEnv{base: base, data: filepath.Join(base, "data"), media: filepath.Join(base, "media")}
	for _, d := range []string{e.data, e.media, filepath.Join(base, "keys")} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	e.env = map[string]string{"MEDIAVAULT_DATA_DIR": e.data, "MEDIAVAULT_MEDIA_ROOTS": "m=" + e.media,
		"MEDIAVAULT_STORE": "fs", "MEDIAVAULT_STORE_DIR": filepath.Join(base, "store")}
	return e
}

func (e keyEnv) getenv(k string) string { return e.env[k] }

func (e keyEnv) tree(t *testing.T) string {
	t.Helper()
	var sb strings.Builder
	_ = filepath.WalkDir(e.base, func(p string, d fs.DirEntry, err error) error {
		info, _ := d.Info()
		sb.WriteString(p + " " + info.Mode().String() + "\n")
		return nil
	})
	return sb.String()
}

func (e keyEnv) put(t *testing.T, name string, content []byte, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(e.base, "keys", name)
	if err := os.WriteFile(p, content, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestLoadConfigKeyFileRefusals: every bad way to name or shape the key
// file is one configuration line naming MEDIAVAULT_KEY_FILE, holds no key
// bytes, leaves no Keyring, and no fallback key is made anywhere.
func TestLoadConfigKeyFileRefusals(t *testing.T) {
	e := newKeyEnv(t)
	good := vault.GenerateKeyFile()
	goodText := string(good)
	lines := strings.Split(strings.TrimSpace(goodText), "\n")
	rootL, serverL := lines[1], lines[2]
	badMode := e.put(t, "mode", good, 0o644)
	goodPath := e.put(t, "good", good, 0o600)
	inData := filepath.Join(e.data, "keys")
	if err := os.WriteFile(inData, good, 0o600); err != nil {
		t.Fatal(err)
	}
	link := func(name, target string) string {
		t.Helper()
		p := filepath.Join(e.base, "keys", name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	zero := base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	cases := []struct{ name, path string }{
		{"empty file", e.put(t, "empty", nil, 0o600)},
		{"blank lines", e.put(t, "blank", []byte("\n\n\n"), 0o600)},
		{"garbage", e.put(t, "garbage", []byte("hello\n"), 0o600)},
		{"header only", e.put(t, "hdr", []byte("mediavault-keyfile v1\n"), 0o600)},
		{"no root line", e.put(t, "noroot", []byte("mediavault-keyfile v1\n"+serverL+"\n"), 0o600)},
		{"no server line", e.put(t, "nosrv", []byte("mediavault-keyfile v1\n"+rootL+"\n"), 0o600)},
		{"two server lines", e.put(t, "two", []byte(goodText+serverL+"\n"), 0o600)},
		{"no final line feed", e.put(t, "nolf", []byte(strings.TrimSuffix(goodText, "\n")), 0o600)},
		{"CRLF", e.put(t, "crlf", []byte(strings.ReplaceAll(goodText, "\n", "\r\n")), 0o600)},
		{"truncated key", e.put(t, "trunc", []byte("mediavault-keyfile v1\n"+rootL+"\n"+serverL[:len(serverL)-3]+"\n"), 0o600)},
		{"all-zero server key", e.put(t, "zero", []byte("mediavault-keyfile v1\n"+rootL+"\nserver "+zero+"\n"), 0o600)},
		{"world readable 0644", badMode},
		{"world readable 0666", e.put(t, "m666", good, 0o666)},
		{"other read only 0604", e.put(t, "m604", good, 0o604)},
		{"group write 0660", e.put(t, "m660", good, 0o660)},
		{"owner execute 0700", e.put(t, "m700", good, 0o700)},
		{"directory", filepath.Join(e.base, "keys")},
		{"missing", filepath.Join(e.base, "keys", "nope")},
		{"relative path", "keys/good"},
		{"inside the data dir", inData},
		{"link to a world-readable file", link("l-mode", badMode)},
		{"link into the data dir", link("l-data", inData)},
		{"dangling link", link("l-dangle", filepath.Join(e.base, "keys", "nope"))},
	}
	before := e.tree(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e.env["MEDIAVAULT_KEY_FILE"] = c.path
			cfg, err := LoadConfig(e.getenv)
			if err == nil {
				t.Fatal("accepted")
			}
			ls := logging.Lines(err)
			if len(ls) != 1 || !strings.Contains(ls[0], "MEDIAVAULT_KEY_FILE") {
				t.Fatalf("want one line naming MEDIAVAULT_KEY_FILE, got %q", ls)
			}
			for _, secret := range []string{rootL[5:], serverL[7:]} {
				if strings.Contains(err.Error(), secret) {
					t.Fatal("the error holds key text")
				}
			}
			if cfg.Keyring != nil {
				t.Fatal("a keyring came with the error")
			}
			if _, serr := Start(context.Background(), cfg, "test", slog.New(slog.DiscardHandler), nil, []coregen.ServiceName{coregen.ServiceNameVideo}); serr == nil {
				t.Fatal("Start ran without a keyring")
			}
		})
	}
	if after := e.tree(t); after != before {
		t.Fatalf("a refusal changed the file system (a fallback key?):\nbefore:\n%s\nafter:\n%s", before, after)
	}

	// Unset: the same one line, from LoadConfig's own requirement.
	delete(e.env, "MEDIAVAULT_KEY_FILE")
	_, err := LoadConfig(e.getenv)
	if ls := logging.Lines(err); len(ls) != 1 || !strings.Contains(ls[0], "MEDIAVAULT_KEY_FILE: required") {
		t.Fatalf("unset: %q", ls)
	}
	// Set but empty is unset.
	e.env["MEDIAVAULT_KEY_FILE"] = ""
	if _, err := LoadConfig(e.getenv); err == nil {
		t.Fatal("an empty MEDIAVAULT_KEY_FILE was accepted")
	}

	// A link to a good file outside is followed on purpose (a mounted
	// Secret is one): this pins that fact.
	e.env["MEDIAVAULT_KEY_FILE"] = link("l-good", goodPath)
	cfg, err := LoadConfig(e.getenv)
	if err != nil || cfg.Keyring == nil {
		t.Fatalf("link to a good key file outside the data: %v", err)
	}
}

// TestStartWithoutKeyringMakesNothing: Start refuses a Config with no
// keyring before it opens the database or writes a key anywhere.
func TestStartWithoutKeyringMakesNothing(t *testing.T) {
	e := newKeyEnv(t)
	e.env["MEDIAVAULT_KEY_FILE"] = e.put(t, "good", vault.GenerateKeyFile(), 0o600)
	cfg, err := LoadConfig(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Keyring = nil
	before := e.tree(t)
	_, err = Start(context.Background(), cfg, "test", slog.New(slog.DiscardHandler), nil, []coregen.ServiceName{coregen.ServiceNameVideo})
	if err == nil || !strings.Contains(err.Error(), "MEDIAVAULT_KEY_FILE") {
		t.Fatalf("%v", err)
	}
	if after := e.tree(t); after != before {
		t.Fatalf("Start wrote with no keyring:\n%s", after)
	}
}

// TestNoZeroKeyOnTheServePath: auth's "zero key means a random key"
// branch is reachable from non-test code only through admin commands. The
// serve path (Start) sets the key in setupSignIn, which runs before
// auth.New and returns an error rather than carrying on.
func TestNoZeroKeyOnTheServePath(t *testing.T) {
	src, err := os.ReadFile("server.go")
	if err != nil {
		t.Fatal(err)
	}
	s := string(src)
	i, j := strings.Index(s, "setupSignIn(ctx, cfg, &ac, log)"), strings.Index(s, "auth.New(d, ac, nil, log)")
	if i < 0 || j < 0 || i > j {
		t.Fatalf("setupSignIn must run before auth.New in Start (%d, %d)", i, j)
	}
	if !strings.Contains(s[i:j], "return nil, err") {
		t.Fatal("a setupSignIn failure must stop Start")
	}
	if strings.Count(s, "auth.New(") != 1 {
		t.Fatal("another auth.New call in the server package")
	}
	// AuthConfig alone leaves the key zero (the admin commands use it);
	// Start's only other route to auth.New is through setupSignIn.
	ac := AuthConfig(config.Server{})
	if ac.HMACKey != (vault.Key{}) {
		t.Fatal("AuthConfig sets a key: the serve-path check above would be moot")
	}

	e := newKeyEnv(t)
	file := vault.GenerateKeyFile()
	e.env["MEDIAVAULT_KEY_FILE"] = e.put(t, "good", file, 0o600)
	cfg, err := LoadConfig(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	ac = AuthConfig(cfg)
	if err := setupSignIn(context.Background(), cfg, &ac, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	want, _ := cfg.Keyring.AuthCodeKey()
	a, _ := ac.HMACKey.MAC(sha512.New384, []byte("x"))
	b, _ := want.MAC(sha512.New384, []byte("x"))
	if string(a) != string(b) || ac.HMACKey == (vault.Key{}) {
		t.Fatal("setupSignIn did not set the auth-code key from the key file")
	}
}

// TestLeftoverKeySettingsAreIgnored records a fact: the old
// *_AUTH_KEY_FILE and *_URL_SIGNING_KEY_FILE settings (and the inline
// forms, which used to be errors) no longer mean anything, whatever they
// point at, and nothing is read from or created at those paths.
func TestLeftoverKeySettingsAreIgnored(t *testing.T) {
	e := newKeyEnv(t)
	e.env["MEDIAVAULT_KEY_FILE"] = e.put(t, "good", vault.GenerateKeyFile(), 0o600)
	missing := filepath.Join(e.base, "keys", "old-auth-key")
	for _, k := range []string{"MEDIAVAULT_AUTH_KEY_FILE", "MEDIAVAULT_URL_SIGNING_KEY_FILE"} {
		e.env[k] = missing
	}
	e.env["MEDIAVAULT_AUTH_KEY"] = "inline"
	e.env["MEDIAVAULT_URL_SIGNING_KEY"] = "inline"
	before := e.tree(t)
	cfg, err := LoadConfig(e.getenv)
	if err != nil {
		t.Fatalf("leftover settings are not ignored: %v", err)
	}
	ac := AuthConfig(cfg)
	if err := setupSignIn(context.Background(), cfg, &ac, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if after := e.tree(t); after != before {
		t.Fatalf("leftover settings caused a write:\n%s", after)
	}
	// A garbage file under the old name changes nothing either.
	e.env["MEDIAVAULT_AUTH_KEY_FILE"] = e.put(t, "garbage", []byte("x"), 0o644)
	if _, err := LoadConfig(e.getenv); err != nil {
		t.Fatalf("a bad old auth key file is read: %v", err)
	}
}

// TestLoadedConfigNeverPrintsDerivedSecrets: the configuration of a loaded
// key file prints neither the file's lines nor any key derived from them.
func TestLoadedConfigNeverPrintsDerivedSecrets(t *testing.T) {
	e := newKeyEnv(t)
	file := vault.GenerateKeyFile()
	e.env["MEDIAVAULT_KEY_FILE"] = e.put(t, "good", file, 0o600)
	cfg, err := LoadConfig(e.getenv)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(file)), "\n")
	var needles [][]byte
	for _, l := range lines[1:] {
		b64 := l[strings.IndexByte(l, ' ')+1:]
		raw, _ := base64.RawURLEncoding.DecodeString(b64)
		needles = append(needles, raw)
		if strings.HasPrefix(l, "server ") {
			for _, label := range []string{"MV server v1 auth-codes", "MV server v1 url-signing", "MV server v1 sync-cursor"} {
				d, err := hkdf.Key(sha512.New384, raw, nil, label, 32)
				if err != nil {
					t.Fatal(err)
				}
				needles = append(needles, d)
			}
		}
	}
	secrettest.NeverPrinted(t, "config.Server", cfg, needles...)
	ac := AuthConfig(cfg)
	if err := setupSignIn(context.Background(), cfg, &ac, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	secrettest.NeverPrinted(t, "auth.Config", ac, needles...)
}
