package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestCheckKeyFilePlaceAbuse covers the spellings of "inside the data
// directory or a media root" and the look-alikes that must stay allowed.
func TestCheckKeyFilePlaceAbuse(t *testing.T) {
	base := t.TempDir()
	mk := func(parts ...string) string {
		p := filepath.Join(append([]string{base}, parts...)...)
		if err := os.MkdirAll(p, 0o700); err != nil {
			t.Fatal(err)
		}
		return p
	}
	data, data2 := mk("data"), mk("data2")
	imp := mk("import")
	outside := mk("outside")
	roots := []Root{{Name: "imp", Path: imp}}
	file := func(dir, name string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	inData := file(data, "k")
	linkParent := filepath.Join(outside, "parent")
	if err := os.Symlink(data, linkParent); err != nil {
		t.Fatal(err)
	}
	hard := filepath.Join(outside, "hard")
	if err := os.Link(inData, hard); err != nil {
		t.Fatal(err)
	}
	// The data directory given with a trailing slash and with dots.
	refused := map[string]string{
		"in data":                  inData,
		"in data, not created yet": filepath.Join(data, "new", "deeper", "k"),
		"through ..":               filepath.Join(outside, "..", "data", "k"),
		"through .. from import":   filepath.Join(imp, "..", "data", "k"),
		"symlinked parent":         filepath.Join(linkParent, "k"),
		"in import root":           filepath.Join(imp, "k"),
		"import root itself":       imp,
		"data dir itself":          data,
		"double slash":             data + "//k",
		"dot segments":             data + "/./sub/../k",
	}
	for name, p := range refused {
		for _, dd := range []string{data, data + "/", data + "/./", filepath.Join(outside, "..", "data")} {
			if err := CheckKeyFilePlace(p, dd, roots); err == nil {
				t.Errorf("%s (%s, data %q) allowed", name, p, dd)
			}
		}
	}
	allowed := map[string]string{
		"string prefix of data":              filepath.Join(data2, "k"),
		"string prefix of data, not created": data + "2/k",
		"outside":                            filepath.Join(outside, "k"),
		"parent of data":                     filepath.Join(base, "k"),
		"import string prefix":               imp + "-more/k",
	}
	for name, p := range allowed {
		if err := CheckKeyFilePlace(p, data, roots); err != nil {
			t.Errorf("%s (%s) refused: %v", name, p, err)
		}
	}
	for _, p := range []string{"", "k", "./k", "../k", "~/k"} {
		if err := CheckKeyFilePlace(p, data, roots); err == nil || !strings.Contains(err.Error(), "absolute") {
			t.Errorf("relative %q: %v", p, err)
		}
	}
	// Empty data directory and no roots: nothing to be inside of.
	if err := CheckKeyFilePlace(filepath.Join(outside, "k"), "", nil); err != nil {
		t.Errorf("no places: %v", err)
	}
	// Hard link: the same inode named outside the data directory. Not
	// detectable by path; the key file's own path decides.
	if err := CheckKeyFilePlace(hard, data, roots); err != nil {
		t.Logf("hard link outside is refused (stricter than by-path): %v", err)
	} else {
		t.Log("a hard link outside the data directory to a file inside it is allowed: the check is by path")
	}
}
