package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// secretish bytes at 0x80 and above, in an endpoint's userinfo and query.
const (
	deltaUser = "\x8a\x9b\xac\xbd"
	deltaPass = "\xc1\xd2\xe3\xf4\x85\x96"
)

// TestLoadStoreDelta: more ways to get the store settings wrong. Each
// is one line naming its variable, and none echoes the endpoint's
// credentials or query.
func TestLoadStoreDelta(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(data, "sub")
	if err := os.Mkdir(sub, 0o700); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other")
	if err := os.Mkdir(other, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(other, 0o700); err != nil {
		t.Fatal(err)
	}
	mk := func(name string, mode os.FileMode) string {
		p := filepath.Join(dir, name)
		if err := os.Mkdir(p, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, mode); err != nil {
			t.Fatal(err)
		}
		return p
	}
	worldW, groupW, ok755 := mk("world", 0o702), mk("group", 0o720), mk("ok755", 0o755)
	linkIntoData := filepath.Join(dir, "linkdata")
	if err := os.Symlink(sub, linkIntoData); err != nil {
		t.Fatal(err)
	}
	linkToWide := filepath.Join(dir, "linkwide")
	if err := os.Symlink(groupW, linkToWide); err != nil {
		t.Fatal(err)
	}
	// A dangling link that points into the data directory.
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(data, "later"), dangling); err != nil {
		t.Fatal(err)
	}
	access := writeKey(t, dir, "access", storeKeys[0])
	secret := writeKey(t, dir, "secret", storeKeys[1])
	fsEnv := func(d string) map[string]string {
		return map[string]string{"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_STORE": "fs", "MEDIAVAULT_STORE_DIR": d}
	}
	s3Env := func(endpoint string) map[string]string {
		return map[string]string{"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_STORE": "s3", "MEDIAVAULT_S3_ENDPOINT": endpoint,
			"MEDIAVAULT_S3_REGION": "garage", "MEDIAVAULT_S3_BUCKET": "mediavault",
			"MEDIAVAULT_S3_ACCESS_KEY_FILE": access, "MEDIAVAULT_S3_SECRET_KEY_FILE": secret}
	}
	cases := []struct {
		name string
		env  map[string]string
		want string // "" = accepted
	}{
		{"world-writable", fsEnv(worldW), "MEDIAVAULT_STORE_DIR"},
		{"group-writable", fsEnv(groupW), "MEDIAVAULT_STORE_DIR"},
		{"link to a group-writable dir", fsEnv(linkToWide), "MEDIAVAULT_STORE_DIR"},
		{"link into the data dir", fsEnv(linkIntoData), "MEDIAVAULT_STORE_DIR"},
		// Config cannot tell; objectstore.NewFS refuses a link whose
		// target is missing (mkdir: file exists), so nothing is made in the data dir.
		{"dangling link into the data dir", fsEnv(dangling), ""},
		{"dotdot back into the data dir", fsEnv(filepath.Join(other, "..", "data", "x")), "MEDIAVAULT_STORE_DIR"},
		{"trailing slash on the data dir", fsEnv(data + "/"), "MEDIAVAULT_STORE_DIR"},
		{"0755 is fine", fsEnv(ok755), ""},
		{"endpoint userinfo", s3Env("http://" + deltaUser + ":" + deltaPass + "@garage:3900"), "MEDIAVAULT_S3_ENDPOINT"},
		{"endpoint query", s3Env("http://garage:3900/?X-Amz-Signature=" + deltaPass), "MEDIAVAULT_S3_ENDPOINT"},
		{"endpoint fragment", s3Env("http://garage:3900/#" + deltaPass), "MEDIAVAULT_S3_ENDPOINT"},
		{"endpoint empty host", s3Env("http://"), "MEDIAVAULT_S3_ENDPOINT"},
		{"endpoint no scheme", s3Env("garage:3900"), "MEDIAVAULT_S3_ENDPOINT"},
		{"endpoint with a control byte", s3Env("http://gar\x01age"), "MEDIAVAULT_S3_ENDPOINT"},
		{"unknown kind", map[string]string{"MEDIAVAULT_DATA_DIR": data, "MEDIAVAULT_STORE": deltaPass}, "MEDIAVAULT_STORE"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := LoadServer(envOf(c.env))
			lines := logging.Lines(err)
			if c.want == "" {
				if err != nil {
					t.Fatalf("refused: %q", lines)
				}
				return
			}
			if len(lines) != 1 || !strings.HasPrefix(lines[0], c.want+": ") {
				t.Fatalf("want one line naming %s, got %q", c.want, lines)
			}
			for _, bad := range []string{deltaUser, deltaPass, "X-Amz-Signature", "garage:3900"} {
				if strings.Contains(lines[0], bad) {
					t.Errorf("the line echoes %q: %q", bad, lines[0])
				}
			}
		})
	}
}
