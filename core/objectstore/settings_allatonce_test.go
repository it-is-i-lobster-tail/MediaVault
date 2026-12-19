package objectstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every bad variable is named in one error, whatever else is wrong: a
// missing key file must not hide a bad endpoint or bucket.
func TestLoadSettingsAllAtOnce(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		EnvStore: "s3", EnvS3URL: "ftp://x", EnvS3Region: "r", EnvS3Bucket: "B_",
		EnvS3Access: filepath.Join(dir, "none"), EnvS3Secret: empty,
	}
	_, err := LoadSettings(settingsEnv(env), "")
	got := strings.Join(settingVars(err), " ")
	want := strings.Join([]string{EnvS3URL, EnvS3Bucket, EnvS3Access, EnvS3Secret}, " ")
	if got != want {
		t.Fatalf("reported %q, want all of %q", got, want)
	}
}
