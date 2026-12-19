package objectstore

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// TestLoadSettingsKeysNeverPrinted: keys whose bytes are all >= 0x80
// (so no printable fragment can hide a leak) are held by the loaded
// settings, the client's config and the store, and printed by none of
// them in any verb, slog or JSON shape.
func TestLoadSettingsKeysNeverPrinted(t *testing.T) {
	dir := t.TempDir()
	key := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, append(b, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	access, secret := []byte{0xC3, 0xA9, 0xE2, 0x82, 0xAC, 0xF0, 0x9F, 0x94, 0x91, 0xC3, 0xBF, 0xE2, 0x9C, 0x93}, []byte{0xE2, 0x9C, 0x93, 0xC3, 0xA0, 0xF0, 0x9F, 0x97, 0x9D, 0xC2, 0xA7, 0xC2, 0xB6, 0xE2, 0x80, 0xA0}
	env := map[string]string{
		EnvStore: "s3", EnvS3URL: "http://garage:3900", EnvS3Region: "garage", EnvS3Bucket: "origin",
		EnvS3Access: key("a", access), EnvS3Secret: key("s", secret),
	}
	s, err := LoadSettings(settingsEnv(env), "")
	if err != nil {
		t.Fatal(err)
	}
	secrettest.NeverPrinted(t, "settings", s, access, secret)
	secrettest.NeverPrinted(t, "settings pointer", &s, access, secret)
	secrettest.NeverPrinted(t, "client", s.Client, access, secret)
	st, err := s.Open()
	if err != nil {
		t.Fatal(err)
	}
	secrettest.NeverPrinted(t, "store", st, access, secret)

	// An error names the variable, never the file or its contents.
	env[EnvS3Secret] = filepath.Join(dir, "missing")
	_, err = LoadSettings(settingsEnv(env), "")
	if err == nil || strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), EnvS3Secret) {
		t.Fatalf("missing key file: %v", err)
	}
	// A key file that is a directory, and one over the limit.
	env[EnvS3Secret] = dir
	_, err = LoadSettings(settingsEnv(env), "")
	if err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("a directory as key file: %v", err)
	}
	env[EnvS3Secret] = key("big", make([]byte, maxKeyFile+10))
	if _, err = LoadSettings(settingsEnv(env), ""); err == nil || strings.Contains(err.Error(), dir) {
		t.Fatalf("an oversized key file: %v", err)
	}
}
