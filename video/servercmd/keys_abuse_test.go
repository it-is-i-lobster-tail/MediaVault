package servercmd

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestKeysInitUmask: the file is 0600 whatever the process umask, and two
// runs never give the same key.
func TestKeysInitUmask(t *testing.T) {
	dir := t.TempDir()
	var texts []string
	for _, um := range []int{0o000, 0o077, 0o277, 0o022} {
		old := syscall.Umask(um)
		p := filepath.Join(dir, "k"+strings.ReplaceAll(os.FileMode(um).String(), "-", "_"))
		out, errOut, code := runCmd(nil, "keys", "init", "--out", p)
		syscall.Umask(old)
		if code != 0 {
			t.Fatalf("umask %04o: exit %d: %s", um, code, errOut)
		}
		st, err := os.Stat(p)
		if err != nil || st.Mode().Perm() != 0o600 {
			t.Fatalf("umask %04o: %v %v", um, st, err)
		}
		b, _ := os.ReadFile(p)
		texts = append(texts, string(b))
		for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n")[1:] {
			if k := l[strings.IndexByte(l, ' ')+1:]; strings.Contains(out+errOut, k) {
				t.Fatalf("umask %04o: a key was printed", um)
			}
		}
		if _, err := vault.LoadKeyFile(p); err != nil {
			t.Fatalf("umask %04o: file does not load: %v", um, err)
		}
	}
	for i := range texts {
		for j := i + 1; j < len(texts); j++ {
			if texts[i] == texts[j] {
				t.Fatal("two runs gave the same key file")
			}
		}
	}
}

// TestKeysInitThroughDanglingLink: a dangling link at the target is not
// written through, and the target stays absent.
func TestKeysInitThroughDanglingLink(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, _, code := runCmd(nil, "keys", "init", "--out", link); code != 1 {
		t.Fatalf("exit %d", code)
	}
	if _, err := os.Lstat(target); !os.IsNotExist(err) {
		t.Fatal("wrote through a dangling link")
	}
}

// TestServeNeverMakesTheKeyFile: a configured key file that is missing
// stops serve with one configuration line and creates nothing.
func TestServeNeverMakesTheKeyFile(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	keys := filepath.Join(dir, "keys")
	if err := os.Mkdir(keys, 0o700); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(keys, "missing")
	_, e, code := runCmd(map[string]string{"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_KEY_FILE": p}, "serve")
	if code == 0 || !strings.Contains(e, "MEDIAVAULT_KEY_FILE") {
		t.Fatalf("exit %d: %s", code, e)
	}
	if _, err := os.Lstat(p); !os.IsNotExist(err) {
		t.Fatal("serve made the key file")
	}
	if ents, _ := os.ReadDir(keys); len(ents) != 0 {
		t.Fatalf("serve wrote into the key directory: %v", ents)
	}
}
