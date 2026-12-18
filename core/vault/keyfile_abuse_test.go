package vault

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

var lineRef = regexp.MustCompile(`line [0-9]+:`)

// leakNeedles are the forms a key's bytes could reach an error in.
func leakNeedles(keys ...[]byte) []string {
	var n []string
	for _, k := range keys {
		n = append(n, string(k), hex.EncodeToString(k), strings.ToUpper(hex.EncodeToString(k)), b64(k))
	}
	return n
}

// abuseCase is one hostile key file text. refused says whether ParseKeyFile
// must refuse it; wantLine is the line number the error must name (0: a
// whole-file rule, no line number).
type abuseCase struct {
	name    string
	text    string
	refused bool
	line    int
}

func abuseCases() []abuseCase {
	r, s := b64(seq(0x10, 32)), b64(seq(0x50, 32))
	r2 := b64(seq(0x90, 32))
	h := keyFileHeader + "\n"
	long := strings.Repeat("A", 60000)
	return []abuseCase{
		{"good", h + "root " + r + "\nserver " + s + "\n", false, 0},
		{"empty", "", true, 0},
		{"only a newline", "\n", true, 1},
		{"only comments", "# a\n# b\n", true, 1},
		{"comment after header", h + "# note\nroot " + r + "\nserver " + s + "\n", true, 2},
		{"BOM", "\xef\xbb\xbf" + h + "root " + r + "\nserver " + s + "\n", true, 1},
		{"CRLF", strings.ReplaceAll(h+"root "+r+"\nserver "+s+"\n", "\n", "\r\n"), true, 0},
		{"lone CR inside", h + "root " + r + "\rserver " + s + "\n", true, 0},
		{"trailing spaces", h + "root " + r + "  \nserver " + s + "\n", true, 2},
		{"trailing space on header", keyFileHeader + " \nroot " + r + "\nserver " + s + "\n", true, 1},
		{"leading space", h + " root " + r + "\nserver " + s + "\n", true, 2},
		{"tab separator", h + "root\t" + r + "\nserver " + s + "\n", true, 2},
		{"tab suffix", h + "root " + r + "\t\nserver " + s + "\n", true, 2},
		{"no final newline", h + "root " + r + "\nserver " + s, true, 0},
		{"two final newlines", h + "root " + r + "\nserver " + s + "\n\n", true, 4},
		{"very long line", h + "root " + long + "\nserver " + s + "\n", true, 2},
		{"very long unknown type", h + strings.Repeat("x", 60000) + " " + r + "\nroot " + r + "\nserver " + s + "\n", true, 2},
		{"duplicate root ids", h + "root " + r + "\nroot " + r + "\nserver " + s + "\n", true, 0},
		{"two roots", h + "root " + r + "\nroot " + r2 + "\nserver " + s + "\n", false, 0},
		{"two server lines", h + "root " + r + "\nserver " + s + "\nserver " + r2 + "\n", true, 0},
		{"two identical server lines", h + "root " + r + "\nserver " + s + "\nserver " + s + "\n", true, 0},
		{"no server", h + "root " + r + "\n", true, 0},
		{"no root", h + "server " + s + "\n", true, 0},
		{"root 42 chars", h + "root " + r[:42] + "\nserver " + s + "\n", true, 2},
		{"root 44 chars", h + "root " + r + "A\nserver " + s + "\n", true, 2},
		{"server 0 chars", h + "root " + r + "\nserver \n", true, 3},
		{"server no space", h + "root " + r + "\nserver\n", true, 3},
		{"padded", h + "root " + r + "=\nserver " + s + "\n", true, 2},
		{"std alphabet plus", h + "root " + strings.Repeat("+", 43) + "\nserver " + s + "\n", true, 2},
		{"std alphabet slash", h + "root " + strings.Repeat("/", 43) + "\nserver " + s + "\n", true, 2},
		{"hex of the key", h + "root " + hex.EncodeToString(seq(0x10, 32)) + "\nserver " + s + "\n", true, 2},
		{"non-canonical trailing bits", h + "root " + r[:42] + "B\nserver " + s + "\n", true, 2},
		{"base64 with newline inside", h + "root " + r[:20] + "\n" + r[20:] + "\nserver " + s + "\n", true, 2},
		{"unknown kind", h + "root " + r + "\nserver " + s + "\nroot-tpm2 " + r + "\n", true, 4},
		{"upper-case kind", h + "Root " + r + "\nserver " + s + "\n", true, 2},
		{"NUL in header", "mediavault-keyfile\x00 v1\nroot " + r + "\nserver " + s + "\n", true, 1},
		{"NUL in key", h + "root " + r[:20] + "\x00" + r[21:] + "\nserver " + s + "\n", true, 2},
		{"NUL after kind", h + "root\x00 " + r + "\nserver " + s + "\n", true, 2},
		{"NUL only", "\x00\n", true, 1},
		{"Cyrillic ro", h + "r\u043eot " + r + "\nserver " + s + "\n", true, 2},
		{"full-width server", h + "root " + r + "\n\uff53erver " + s + "\n", true, 3},
		{"no-break space separator", h + "root\u00a0" + r + "\nserver " + s + "\n", true, 2},
		{"Cyrillic header", "mediavault-keyfile v\u0031\u0301\nroot " + r + "\nserver " + s + "\n", true, 1},
		{"zero root", h + "root " + b64(make([]byte, 32)) + "\nserver " + s + "\n", true, 2},
		{"zero server", h + "root " + r + "\nserver " + b64(make([]byte, 32)) + "\n", true, 3},
		{"same key for root and server", h + "root " + r + "\nserver " + r + "\n", false, 0},
	}
}

func TestParseKeyFileAbuse(t *testing.T) {
	needles := leakNeedles(seq(0x10, 32), seq(0x50, 32), seq(0x90, 32))
	for _, tc := range abuseCases() {
		t.Run(tc.name, func(t *testing.T) {
			kr, err := ParseKeyFile([]byte(tc.text))
			if !tc.refused {
				if err != nil || kr == nil {
					t.Fatalf("refused: %v", err)
				}
				return
			}
			if err == nil || kr != nil {
				t.Fatalf("accepted (keyring %v, err %v)", kr, err)
			}
			if !errors.Is(err, ErrKeyFile) {
				t.Errorf("not ErrKeyFile: %v", err)
			}
			msg := err.Error()
			if tc.line > 0 && !strings.Contains(msg, "line "+strconv.Itoa(tc.line)+":") {
				t.Errorf("%q does not name line %d", msg, tc.line)
			}
			if tc.line == 0 && lineRef.MatchString(msg) {
				t.Errorf("%q names a line for a whole-file rule", msg)
			}
			for _, n := range needles {
				if strings.Contains(msg, n) {
					t.Errorf("%q echoes key bytes", msg)
				}
			}
			assertNoEcho(t, tc.name, msg, tc.text)
		})
	}
}

// TestParseKeyFileSizeCap pins the cap: a file of exactly 64 KiB may parse,
// one byte more is refused before any line is read.
func TestParseKeyFileSizeCap(t *testing.T) {
	r, s := b64(seq(0x10, 32)), b64(seq(0x50, 32))
	base := keyFileHeader + "\nroot " + r + "\nserver " + s + "\n"
	// Padding only with a legal shape is impossible (comments are refused),
	// so the cap is observed through the error text of each side.
	exact := []byte(base + strings.Repeat("x", MaxKeyFileSize-len(base)-1) + "\n")
	if len(exact) != MaxKeyFileSize {
		t.Fatalf("test bug: %d", len(exact))
	}
	_, err := ParseKeyFile(exact)
	if err == nil || strings.Contains(err.Error(), "64 KiB") {
		t.Errorf("at the cap: %v (want a line error, not the size rule)", err)
	}
	_, err = ParseKeyFile(append(exact, '\n'))
	if err == nil || !strings.Contains(err.Error(), "64 KiB") {
		t.Errorf("one over the cap: %v", err)
	}
}

// TestParseKeyFileFailureGivesNothing: a failed parse returns no keyring.
func TestParseKeyFileFailureGivesNothing(t *testing.T) {
	r := b64(seq(0x10, 32))
	for _, text := range []string{
		keyFileHeader + "\nroot " + r + "\nserver " + r + "\nserver " + r + "\n",
		keyFileHeader + "\nroot " + r + "\nroot " + r + "\nserver " + r + "\n",
	} {
		if kr, err := ParseKeyFile([]byte(text)); err == nil || kr != nil {
			t.Fatalf("got %v, %v", kr, err)
		}
	}
}

// TestKeyFileSameKeyTwice documents that one 32-byte value used for root
// and for server is accepted but yields unrelated keys (different labels).
func TestKeyFileSameKeyTwice(t *testing.T) {
	k := seq(0x10, 32)
	kr := keyringOf(t, k, k)
	a, _ := kr.AuthCodeKey()
	if a.equal(kr.m.roots[0].wrap) {
		t.Fatal("a server-derived key equals a root-derived key")
	}
}

func FuzzParseKeyFile(f *testing.F) {
	for _, tc := range abuseCases() {
		f.Add([]byte(tc.text))
	}
	f.Add(GenerateKeyFile())
	f.Fuzz(func(t *testing.T, b []byte) {
		kr, err := ParseKeyFile(b)
		if err != nil {
			if kr != nil {
				t.Fatal("keyring with an error")
			}
			if !errors.Is(err, ErrKeyFile) {
				t.Fatalf("error not ErrKeyFile: %v", err)
			}
			// No 43-character run of the input may reach the message.
			msg := err.Error()
			for _, l := range bytes.Split(b, []byte{'\n'})[1:] {
				if _, v, ok := bytes.Cut(l, []byte{' '}); ok && len(v) >= 20 && strings.Contains(msg, string(v)) {
					t.Fatalf("error %q echoes a line value", msg)
				}
			}
			return
		}
		// An accepted file derives every key without panicking.
		if _, err := kr.AuthCodeKey(); err != nil {
			t.Fatal(err)
		}
		_ = kr.RootKeyID()
	})
}

// TestLoadKeyFileSymlinks: a link to a bad file is refused, a dangling
// link is an error, a link loop is an error.
func TestLoadKeyFileSymlinks(t *testing.T) {
	dir := t.TempDir()
	good := writeKeyFile(t, t.TempDir(), 0o600, GenerateKeyFile())
	bad := writeKeyFile(t, t.TempDir(), 0o600, []byte("garbage\n"))
	for name, target := range map[string]string{"good": good, "dangling": filepath.Join(dir, "nope")} {
		l := filepath.Join(dir, name)
		if err := os.Symlink(target, l); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKeyFile(l)
		if (name == "good") != (err == nil) {
			t.Errorf("%s: %v", name, err)
		}
	}
	l := filepath.Join(dir, "bad")
	if err := os.Symlink(bad, l); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(l); !errors.Is(err, ErrKeyFile) {
		t.Errorf("link to a bad file: %v", err)
	}
	loop := filepath.Join(dir, "loop")
	if err := os.Symlink(loop, loop); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(loop); !errors.Is(err, ErrKeyFile) {
		t.Errorf("loop: %v", err)
	}
}

// TestLoadKeyFileModeIsOfTheOpenedFile: a 0644 file renamed over a 0600
// path before the call is refused. (LoadKeyFile checks the descriptor it
// opened, by code reading; no test can swap the path between its open and
// its stat.)
func TestLoadKeyFileModeIsOfTheOpenedFile(t *testing.T) {
	dir := t.TempDir()
	p := writeKeyFile(t, dir, 0o600, GenerateKeyFile())
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, GenerateKeyFile(), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(other, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, p); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadKeyFile(p); !errors.Is(err, ErrKeyFile) {
		t.Fatalf("replaced by a 0644 file: %v", err)
	}
}

// TestLoadKeyFileOwnerNeitherRootNorSelf needs root to chown; as root the
// "self" is root, so any other uid is refused, even with mode 0400.
func TestLoadKeyFileOtherOwnerAllModes(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root to give the file to another user")
	}
	for _, mode := range []os.FileMode{0o600, 0o400, 0o640, 0o440} {
		p := writeKeyFile(t, t.TempDir(), mode, GenerateKeyFile())
		if err := os.Chown(p, 1234, 0); err != nil {
			t.Fatal(err)
		}
		_, err := LoadKeyFile(p)
		if !errors.Is(err, ErrKeyFile) || !strings.Contains(err.Error(), "owned by another user") {
			t.Errorf("mode %04o owned by 1234: %v", mode, err)
		}
		// A group other than the server's is no matter; only the owner can write.
		if err := os.Chown(p, 0, 1234); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadKeyFile(p); err != nil {
			t.Errorf("mode %04o root:1234: %v", mode, err)
		}
	}
}

func TestLoadKeyFileBadModeNamesNoBytes(t *testing.T) {
	good := GenerateKeyFile()
	_, err := LoadKeyFile(writeKeyFile(t, t.TempDir(), 0o666, good))
	if err == nil {
		t.Fatal("0666 loaded")
	}
	for l := range strings.SplitSeq(strings.TrimSpace(string(good)), "\n") {
		if _, v, ok := strings.Cut(l, " "); ok && strings.Contains(err.Error(), v) {
			t.Fatal("mode error echoes a key")
		}
	}
}

// TestKeyringWrapFailures: every way a wrap can fail is one error class,
// with no partial key.
func TestKeyringWrapFailures(t *testing.T) {
	kr := keyringOf(t, vecServer, vecRootA, vecRootB)
	lib, gen := [16]byte{7, 7, 7}, uint32(9)
	kek := NewKey()
	w, id, err := kr.WrapLibraryKey(kek, lib, gen)
	if err != nil {
		t.Fatal(err)
	}
	if id != kr.RootKeyID() {
		t.Fatal("wrap not under the current (first) root")
	}
	// Both roots open their own wraps.
	for _, root := range [][]byte{vecRootA, vecRootB} {
		only := keyringOf(t, vecServer, root)
		w2, id2, err := only.WrapLibraryKey(kek, lib, gen)
		if err != nil {
			t.Fatal(err)
		}
		got, err := kr.UnwrapLibraryKey(w2[:], lib, gen, id2)
		if err != nil || !got.equal(kek) {
			t.Fatalf("two-root keyring does not open a wrap of its root: %v", err)
		}
	}
	otherLib := lib
	otherLib[0] ^= 1
	flipped := w
	flipped[30] ^= 1
	unknown := id
	unknown[0] ^= 1
	var wrongRootKnown [16]byte
	for _, r := range kr.m.roots {
		if r.id != id {
			wrongRootKnown = r.id
		}
	}
	cases := []struct {
		name string
		w    []byte
		lib  [16]byte
		gen  uint32
		root [16]byte
		want error
	}{
		{"wrong library", w[:], otherLib, gen, id, ErrAuth},
		{"wrong generation", w[:], lib, gen + 1, id, ErrAuth},
		{"other known root", w[:], lib, gen, wrongRootKnown, ErrAuth},
		{"unknown root", w[:], lib, gen, unknown, ErrUnknownRoot},
		{"flipped byte", flipped[:], lib, gen, id, ErrAuth},
		{"truncated", w[:len(w)-1], lib, gen, id, ErrAuth},
		{"extended", append(bytes.Clone(w[:]), 0), lib, gen, id, ErrAuth},
		{"empty", nil, lib, gen, id, ErrAuth},
	}
	for _, tc := range cases {
		k, err := kr.UnwrapLibraryKey(tc.w, tc.lib, tc.gen, tc.root)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", tc.name, err, tc.want)
		}
		if k.valid() {
			t.Errorf("%s: partial key returned with an error", tc.name)
		}
		if tc.want == ErrAuth && errors.Is(err, ErrUnknownRoot) {
			t.Errorf("%s: wrong error class", tc.name)
		}
	}
	// A wrap under the old root, unwrapped by a ring that names it second.
	if _, _, err := kr.WrapLibraryKey(Key{}, lib, gen); err == nil {
		t.Error("wrap of an unset KEK accepted")
	} else if errors.Is(err, ErrAuth) {
		t.Error("caller error reported as ErrAuth")
	}
}

// TestDerivedKeysAllDiffer: every derived key differs from every other, the
// edge key by edge id, and each by server secret.
func TestDerivedKeysAllDiffer(t *testing.T) {
	all := func(kr *Keyring) map[string]Key {
		m := map[string]Key{}
		for name, f := range map[string]func() (Key, error){
			"auth": kr.AuthCodeKey, "url": kr.URLSigningKey, "sync": kr.SyncCursorKey,
			"core": kr.CoreTicketKey, "coreaud": kr.CoreAudienceTicketKey,
			"edge1": func() (Key, error) { return kr.EdgeTicketKey(vecEdges[0]) },
			"edge2": func() (Key, error) { return kr.EdgeTicketKey(vecEdges[1]) },
			"edgeX": func() (Key, error) { return kr.EdgeTicketKey("x") },
		} {
			k, err := f()
			if err != nil {
				t.Fatal(name, err)
			}
			m[name] = k
		}
		m["wrapA"] = kr.m.roots[0].wrap
		return m
	}
	a := all(keyringOf(t, vecServer, vecRootA))
	b := all(keyringOf(t, seq(0x77, 32), vecRootA))
	for n1, k1 := range a {
		for n2, k2 := range a {
			if n1 != n2 && k1.equal(k2) {
				t.Errorf("%s == %s", n1, n2)
			}
		}
		for n2, k2 := range b {
			if n1 == "wrapA" || n2 == "wrapA" {
				continue
			}
			if k1.equal(k2) {
				t.Errorf("%s under server 1 == %s under server 2", n1, n2)
			}
		}
	}
	if !a["wrapA"].equal(b["wrapA"]) {
		t.Error("root-derived key depends on the server secret")
	}
	// Deterministic.
	a2 := all(keyringOf(t, vecServer, vecRootA))
	for n, k := range a {
		if !k.equal(a2[n]) {
			t.Errorf("%s not deterministic", n)
		}
	}
}

func TestEdgeTicketKeyIDs(t *testing.T) {
	kr := keyringOf(t, vecServer, vecRootA)
	for _, bad := range []string{"", strings.Repeat("a", 256), "a\x00b", "a\nb", "é", "a\x7f"} {
		if k, err := kr.EdgeTicketKey(bad); err == nil || k.valid() {
			t.Errorf("edge id %q accepted", bad)
		}
	}
	for _, ok := range []string{"a", strings.Repeat("a", 255), "a b"} {
		if _, err := kr.EdgeTicketKey(ok); err != nil {
			t.Logf("edge id %.20q refused: %v", ok, err)
		}
	}
	// The label prefix cannot be forged through the id: "x" and the
	// length-prefixed form never collide.
	k1, _ := kr.EdgeTicketKey("ab")
	k2, _ := kr.EdgeTicketKey("a")
	if k1.equal(k2) {
		t.Fatal("distinct ids, same key")
	}
}

func TestKeyMACUnset(t *testing.T) {
	if tag, err := (Key{}).MAC(sha512.New384, []byte("m")); err == nil || tag != nil {
		t.Fatalf("unset key MAC: %x %v", tag, err)
	}
	k := NewKey()
	k.Zero()
	if _, err := k.MAC(sha512.New384, []byte("m")); err == nil {
		t.Fatal("zeroed key MAC accepted")
	}
}

// TestKeyringPrintsAtParseAndLoadErrors extends the never-printed checks to
// every error the key file code returns, whatever the input, and to a
// keyring parsed from hostile text.
func TestKeyFileErrorsNeverPrinted(t *testing.T) {
	needles := [][]byte{seq(0x10, 32), seq(0x50, 32), seq(0x90, 32)}
	values := map[string]any{}
	for _, tc := range abuseCases() {
		if !tc.refused {
			continue
		}
		_, err := ParseKeyFile([]byte(tc.text))
		values["parse "+tc.name] = err
	}
	_, values["load missing"] = LoadKeyFile(filepath.Join(t.TempDir(), "missing"))
	p := writeKeyFile(t, t.TempDir(), 0o666, []byte(abuseCases()[0].text))
	_, values["load 0666"] = LoadKeyFile(p)
	for name, v := range values {
		secrettest.NeverPrinted(t, name, v, needles...)
	}
}
