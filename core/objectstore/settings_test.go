package objectstore

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

func settingsEnv(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func settingVars(err error) []string {
	var out []string
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		for _, e := range j.Unwrap() {
			var se *SettingError
			if errors.As(e, &se) {
				out = append(out, se.Var)
			} else {
				out = append(out, "?"+e.Error())
			}
		}
	}
	return out
}

// TestLoadSettings: fs and s3 stores, the default when MEDIAVAULT_STORE
// is unset, every problem named at once, and keys never printed.
func TestLoadSettings(t *testing.T) {
	dir := t.TempDir()
	access, secretKey := "GK7Q9ZW3XJ58VB2NM4", "Zq8Wv3Jx9Lk2Pm5Rt7Yb4Nc6Hd1Fg0Q"
	write := func(name, v string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(v+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	s3 := map[string]string{
		EnvS3URL: "http://garage:3900", EnvS3Region: "garage", EnvS3Bucket: "origin",
		EnvS3Access: write("access", access), EnvS3Secret: write("secret", secretKey),
	}

	// Unset with no default: no store, whatever else is set.
	if s, err := LoadSettings(settingsEnv(s3), ""); err != nil || s.Configured() {
		t.Fatalf("no store: %+v %v", s, err)
	}
	// Unset with the s3 default, and named.
	for _, def := range []string{"s3", ""} {
		env := map[string]string{}
		for k, v := range s3 {
			env[k] = v
		}
		if def == "" {
			env[EnvStore] = "s3"
		}
		s, err := LoadSettings(settingsEnv(env), def)
		if err != nil || s.Client == nil || s.Bucket != "origin" || s.Dir != "" {
			t.Fatalf("s3 (default %q): %+v %v", def, s, err)
		}
		secrettest.NeverPrinted(t, "settings", s, []byte(access), []byte(secretKey))
		st, err := s.Open()
		if _, ok := st.(*S3); err != nil || !ok {
			t.Fatalf("open s3: %T %v", st, err)
		}
	}
	secrettest.NeverPrinted(t, "secret", newSecret(secretKey), []byte(secretKey))

	fsDir := filepath.Join(dir, "store") + "/"
	s, err := LoadSettings(settingsEnv(map[string]string{EnvStore: " fs ", EnvStoreDir: fsDir}), "")
	if err != nil || s.Dir != filepath.Clean(fsDir) || !s.Configured() {
		t.Fatalf("fs: %+v %v", s, err)
	}
	st, err := s.Open()
	if err != nil {
		t.Fatal(err)
	}
	st.(*FS).Close()

	for _, c := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{EnvStore: "nfs"}, EnvStore},
		{map[string]string{EnvStore: "fs"}, EnvStoreDir},
		{map[string]string{EnvStore: "fs", EnvStoreDir: "relative"}, EnvStoreDir},
		{map[string]string{EnvStore: "s3"}, strings.Join([]string{EnvS3URL, EnvS3Region, EnvS3Bucket, EnvS3Access, EnvS3Secret}, " ")},
		{map[string]string{EnvStore: "s3", EnvS3URL: "ftp://x", EnvS3Region: "r", EnvS3Bucket: "bkt", EnvS3Access: s3[EnvS3Access], EnvS3Secret: s3[EnvS3Secret]}, EnvS3URL},
		{map[string]string{EnvStore: "s3", EnvS3URL: "http://x", EnvS3Region: "r", EnvS3Bucket: "B_", EnvS3Access: s3[EnvS3Access], EnvS3Secret: s3[EnvS3Secret]}, EnvS3Bucket},
		{map[string]string{EnvStore: "s3", EnvS3URL: "http://x", EnvS3Region: "r", EnvS3Bucket: "bkt", EnvS3Access: filepath.Join(dir, "none"), EnvS3Secret: write("empty", "")}, EnvS3Access + " " + EnvS3Secret},
	} {
		_, err := LoadSettings(settingsEnv(c.env), "")
		if got := strings.Join(settingVars(err), " "); got != c.want {
			t.Errorf("%v: got %q, want %q", c.env, got, c.want)
		}
		if err != nil && (strings.Contains(err.Error(), dir) || strings.Contains(err.Error(), secretKey)) {
			t.Errorf("an error names a path or a key: %v", err)
		}
	}

	// A directory that cannot be made names its variable.
	blocker := write("file", "x")
	s, _ = LoadSettings(settingsEnv(map[string]string{EnvStore: "fs", EnvStoreDir: filepath.Join(blocker, "store")}), "")
	var se *SettingError
	if _, err := s.Open(); !errors.As(err, &se) || se.Var != EnvStoreDir || strings.Contains(err.Error(), dir) {
		t.Fatalf("open a bad directory: %v", err)
	}
}
