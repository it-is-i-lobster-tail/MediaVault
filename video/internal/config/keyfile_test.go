package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestKeyFileSetting checks where MEDIAVAULT_KEY_FILE may lie and that a
// bad file is one configuration line naming the variable, without its
// bytes.
func TestKeyFileSetting(t *testing.T) {
	base := t.TempDir()
	data := filepath.Join(base, "data")
	media := filepath.Join(base, "media")
	keys := filepath.Join(base, "keys")
	for _, d := range []string{data, media, keys} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	content := vault.GenerateKeyFile()
	write := func(p string, mode os.FileMode) string {
		t.Helper()
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	link := func(target, p string) string {
		t.Helper()
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	good := write(filepath.Join(keys, "good"), 0o600)
	inData := write(filepath.Join(data, "keys"), 0o600)
	inMedia := write(filepath.Join(media, "keys"), 0o600)
	// A link outside to a file inside, and a directory link into the data.
	toData := link(inData, filepath.Join(keys, "to-data"))
	dataAlias := link(data, filepath.Join(base, "alias"))
	// The data directory given through a link, the key file by its real
	// path.
	viaAlias := write(filepath.Join(data, "other"), 0o600)

	tests := []struct {
		name, file, dataDir string
		want                string // in the error; empty means it loads
	}{
		{"outside", good, data, ""},
		{"read-only owner", write(filepath.Join(keys, "ro"), 0o400), data, ""},
		{"link to a file outside", link(good, filepath.Join(keys, "link")), data, ""},
		{"group readable, as a mounted Secret", write(filepath.Join(keys, "g"), 0o440), data, ""},
		{"group writable", write(filepath.Join(keys, "gw"), 0o660), data, "outside 0640"},
		{"other readable", write(filepath.Join(keys, "o"), 0o604), data, "outside 0640"},
		{"world writable", write(filepath.Join(keys, "w"), 0o666), data, "outside 0640"},
		{"missing", filepath.Join(keys, "missing"), data, "no such file"},
		{"relative", "keys/good", data, "not an absolute path"},
		{"inside the data directory", inData, data, "data directory"},
		{"data directory not created yet", filepath.Join(base, "new", "keys"), filepath.Join(base, "new"), "data directory"},
		{"inside a media root", inMedia, data, `media root "films"`},
		{"link from outside into the data", toData, data, "data directory"},
		{"through a link to the data", filepath.Join(dataAlias, "keys"), data, "data directory"},
		{"data directory named through a link", viaAlias, dataAlias, "data directory"},
		{"the data directory itself", data, data, "data directory"},
		{"malformed", func() string {
			p := filepath.Join(keys, "bad")
			if err := os.WriteFile(p, append(content, "extra line\n"...), 0o600); err != nil {
				t.Fatal(err)
			}
			return p
		}(), data, "line 4"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c, err := LoadServer(envOf(map[string]string{
				"MEDIAVAULT_DATA_DIR":    tc.dataDir,
				"MEDIAVAULT_MEDIA_ROOTS": "films=" + media,
				"MEDIAVAULT_KEY_FILE":    tc.file,
			}))
			if tc.want == "" {
				if err != nil || c.Keyring == nil {
					t.Fatalf("got %v, keyring %v", err, c.Keyring)
				}
				return
			}
			lines := logging.Lines(err)
			if len(lines) != 1 || !strings.HasPrefix(lines[0], "MEDIAVAULT_KEY_FILE: ") || !strings.Contains(lines[0], tc.want) {
				t.Fatalf("got %q, want one MEDIAVAULT_KEY_FILE line with %q", lines, tc.want)
			}
			if c.Keyring != nil {
				t.Fatal("a refused file gave a keyring")
			}
			for _, l := range strings.Split(string(content), "\n")[1:] {
				if l != "" && strings.Contains(lines[0], l[strings.IndexByte(l, ' ')+1:]) {
					t.Fatal("the error holds a key")
				}
			}
		})
	}

	// Without the setting nothing changes yet.
	c, err := LoadServer(envOf(map[string]string{"MEDIAVAULT_DATA_DIR": data}))
	if err != nil || c.Keyring != nil {
		t.Fatalf("unset: %v %v", err, c.Keyring)
	}
}
