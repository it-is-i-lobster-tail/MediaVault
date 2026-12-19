package servercmd

import (
	"bytes"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// runCmd runs the command line in this process with env as its
// environment.
func runCmd(env map[string]string, args ...string) (string, string, int) {
	var o, e bytes.Buffer
	code := run(nil, args, func(k string) string { return env[k] }, &o, &e)
	return o.String(), e.String(), code
}

func TestKeysInit(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "mediavault.keys")
	out, errOut, code := runCmd(nil, "keys", "init", "--out", path)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errOut)
	}
	st, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode() != 0o600 {
		t.Fatalf("mode %v, want -rw-------", st.Mode())
	}
	kr, err := vault.LoadKeyFile(path)
	if err != nil {
		t.Fatal(err)
	}
	id := kr.RootKeyID()
	if want := "key file: " + path + "\nroot key id: " + hex.EncodeToString(id[:]) + "\n"; out != want {
		t.Fatalf("printed %q, want %q", out, want)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(strings.TrimSpace(string(content)), "\n")[1:] {
		if k := l[strings.IndexByte(l, ' ')+1:]; strings.Contains(out+errOut, k) {
			t.Fatal("keys init printed a key")
		}
	}

	// Never over an existing file, a link included, and the file is kept.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(dir, "elsewhere"), link); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{path, link} {
		if _, e, code := runCmd(nil, "keys", "init", "--out", p); code != 1 || !strings.Contains(e, "never overwrites") {
			t.Errorf("%s: exit %d: %s", p, code, e)
		}
	}
	if again, _ := os.ReadFile(path); string(again) != string(content) {
		t.Fatal("existing key file changed")
	}
	if _, err := os.Lstat(filepath.Join(dir, "elsewhere")); !os.IsNotExist(err) {
		t.Fatal("wrote through a link")
	}

	data := filepath.Join(dir, "data")
	media := filepath.Join(dir, "media")
	open := filepath.Join(dir, "open")
	for _, d := range []string{data, media, open} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(open, 0o770); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_MEDIA_ROOTS": "films=" + media}
	for _, tc := range []struct{ out, want string }{
		{filepath.Join(data, "keys"), "data directory"},
		{filepath.Join(media, "sub", "keys"), "media root"},
		{filepath.Join(open, "keys"), "writable by group or others"},
		{filepath.Join(dir, "missing", "keys"), "no such file"},
	} {
		if _, e, code := runCmd(env, "keys", "init", "--out", tc.out); code != 1 || !strings.Contains(e, tc.want) {
			t.Errorf("%s: exit %d: %s", tc.out, code, e)
		}
		if _, err := os.Lstat(tc.out); !os.IsNotExist(err) {
			t.Errorf("%s: written", tc.out)
		}
	}
	for _, args := range [][]string{{"keys"}, {"keys", "rotate"}, {"keys", "init"}, {"keys", "init", "--out", path, "x"}} {
		if _, _, code := runCmd(nil, args...); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
	}
}
