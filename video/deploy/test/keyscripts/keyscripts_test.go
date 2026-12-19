// Package keyscripts runs the shell snippets that make a server key file,
// exactly as they stand in the Compose setup script and the kind test.
package keyscripts

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// snippet returns the lines of file from the first one containing from up
// to and including the first later line equal to to.
func snippet(t *testing.T, file, from, to string) string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	in := false
	for _, l := range strings.Split(string(b), "\n") {
		if !in && strings.Contains(l, from) {
			in = true
		}
		if in {
			out = append(out, l)
			if l == to {
				return strings.Join(out, "\n") + "\n"
			}
		}
	}
	t.Fatalf("%s: no snippet from %q to %q", file, from, to)
	return ""
}

func need(t *testing.T, bins ...string) {
	t.Helper()
	for _, b := range bins {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("%s is not installed", b)
		}
	}
}

func run(t *testing.T, shell, script string) (string, error) {
	t.Helper()
	cmd := exec.Command(shell, "-c", script)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH")}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestComposeSetupKeyFile: the setup service's snippet, with its paths
// moved into a temp dir and chown (which needs root and the image's uid)
// stubbed, writes a key file that loads, is 0400, holds two different
// keys, never prints them, is left alone by a second run and replaces an
// empty file.
func TestComposeSetupKeyFile(t *testing.T) {
	need(t, "sh", "openssl", "tr")
	snip := snippet(t, "../../../../core/deploy/compose/setup.sh", "if [ ! -s /secrets/keys ]", "fi")
	run1 := func(dir string) string {
		t.Helper()
		script := "set -eu\numask 077\nchown() { :; }\n" + strings.ReplaceAll(snip, "/secrets", dir)
		out, err := run(t, "sh", script)
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		return out
	}
	dir := t.TempDir()
	out := run1(dir)
	path := filepath.Join(dir, "keys")
	st, err := os.Stat(path)
	if err != nil || st.Mode().Perm() != 0o400 {
		t.Fatalf("%v %v", st, err)
	}
	b, _ := os.ReadFile(path)
	if _, err := vault.LoadKeyFile(path); err != nil {
		t.Fatalf("the file does not load: %v\n%s", err, b)
	}
	lines := strings.Split(strings.TrimSpace(string(b)), "\n")
	if len(lines) != 3 || lines[1][5:] == lines[2][7:] {
		t.Fatalf("root and server keys must be two lines of different keys:\n%d lines", len(lines))
	}
	for _, l := range lines[1:] {
		if strings.Contains(out, l[strings.IndexByte(l, ' ')+1:]) {
			t.Fatal("the setup output holds a key")
		}
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 1 {
		t.Fatalf("leftovers: %v", ents)
	}
	// Second run: untouched.
	if out := run1(dir); strings.Contains(out, "made the key file") {
		t.Fatalf("a second run made another: %s", out)
	}
	if again, _ := os.ReadFile(path); string(again) != string(b) {
		t.Fatal("a second run changed the key file")
	}
	// A fresh volume gets different keys.
	other := t.TempDir()
	run1(other)
	if o, _ := os.ReadFile(filepath.Join(other, "keys")); string(o) == string(b) {
		t.Fatal("two volumes got the same keys")
	}
	// An empty file counts as absent.
	empty := t.TempDir()
	if err := os.WriteFile(filepath.Join(empty, "keys"), nil, 0o400); err != nil {
		t.Fatal(err)
	}
	run1(empty)
	if _, err := vault.LoadKeyFile(filepath.Join(empty, "keys")); err != nil {
		t.Fatalf("an empty key file was not replaced by a valid one: %v", err)
	}
}

// TestKindKeyFile: kind.sh's two lines, run under bash, write a file
// ParseKeyFile accepts (many runs, so the '+' and '/' translation is
// exercised) that loads once given the mode a mounted Secret has.
func TestKindKeyFile(t *testing.T) {
	need(t, "bash", "base64", "head", "tr")
	b, err := os.ReadFile("../kind.sh")
	if err != nil {
		t.Fatal(err)
	}
	var snip []string
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "b64u() {") || strings.HasPrefix(l, "printf 'mediavault-keyfile v1") {
			snip = append(snip, l)
		}
	}
	if len(snip) != 2 || !strings.Contains(snip[1], `"$TMP/key-file"`) {
		t.Fatalf("kind.sh's key file lines changed shape: %q", snip)
	}
	script := "set -eu\n" + strings.Join(snip, "\n") + "\n"
	seen := map[string]bool{}
	for range 25 {
		dir := t.TempDir()
		if out, err := run(t, "bash", "TMP="+dir+"\n"+script); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		path := filepath.Join(dir, "key-file")
		text, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := vault.ParseKeyFile(text); err != nil {
			t.Fatalf("kind.sh made a key file that does not parse: %v", err)
		}
		// kubectl reads the file whatever its mode; the pod gets the
		// Secret's own mode, so only the content matters. Check the
		// content again as a loadable file.
		if err := os.Chmod(path, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := vault.LoadKeyFile(path); err != nil {
			t.Fatal(err)
		}
		if seen[string(text)] {
			t.Fatal("two runs made the same key file")
		}
		seen[string(text)] = true
	}
}
