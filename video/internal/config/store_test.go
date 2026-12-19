package config

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
)

// storeKeys are an access and a secret key of bytes 0x80 and above, which
// no other test's needles use.
var storeKeys = [2][]byte{
	{0x81, 0x9a, 0xb3, 0xcc, 0xe5, 0xfe, 0x97, 0xb0, 0xc9, 0xe2, 0xfb, 0x94, 0xad, 0xc6, 0xdf, 0xf8},
	{0xf1, 0xea, 0xe3, 0xdc, 0xd5, 0xce, 0xc7, 0xc0, 0xb9, 0xb2, 0xab, 0xa4, 0x9d, 0x96, 0x8f, 0x88, 0x81, 0xfa, 0xf3, 0xec},
}

func writeKey(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, append(append([]byte{}, b...), '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestLoadStore(t *testing.T) {
	dir := t.TempDir()
	data := filepath.Join(dir, "data")
	store := filepath.Join(dir, "store")
	wide := filepath.Join(dir, "wide")
	notDir := filepath.Join(dir, "file")
	for _, d := range []string{data, wide} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(wide, 0o770); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link-to-data")
	if err := os.Symlink(data, link); err != nil {
		t.Fatal(err)
	}
	access := writeKey(t, dir, "access", storeKeys[0])
	secret := writeKey(t, dir, "secret", storeKeys[1])
	empty := writeKey(t, dir, "empty", nil)
	env := func(kv ...string) map[string]string {
		m := map[string]string{"MEDIAVAULT_DATA_DIR": data}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	s3 := func(kv ...string) map[string]string {
		m := env("MEDIAVAULT_STORE", "s3", "MEDIAVAULT_S3_ENDPOINT", "http://garage:3900", "MEDIAVAULT_S3_REGION", "garage",
			"MEDIAVAULT_S3_BUCKET", "mediavault", "MEDIAVAULT_S3_ACCESS_KEY_FILE", access, "MEDIAVAULT_S3_SECRET_KEY_FILE", secret)
		for i := 0; i < len(kv); i += 2 {
			if kv[i+1] == "-" {
				delete(m, kv[i])
			} else {
				m[kv[i]] = kv[i+1]
			}
		}
		return m
	}
	cases := []struct {
		name    string
		env     map[string]string
		wantVar []string
		check   func(t *testing.T, s Store)
	}{
		{name: "unset", env: env(), check: func(t *testing.T, s Store) {
			if s.Kind != "" {
				t.Fatalf("%+v", s)
			}
		}},
		{name: "fs", env: env("MEDIAVAULT_STORE", "FS", "MEDIAVAULT_STORE_DIR", store), check: func(t *testing.T, s Store) {
			if s.Kind != StoreFS || s.Dir != store {
				t.Fatalf("%+v", s)
			}
		}},
		{name: "s3", env: s3(), check: func(t *testing.T, s Store) {
			if s.Kind != StoreS3 || s.Endpoint != "http://garage:3900" || s.Region != "garage" || s.Bucket != "mediavault" ||
				s.AccessKey.Reveal() != string(storeKeys[0]) || s.SecretKey.Reveal() != string(storeKeys[1]) {
				t.Fatalf("%+v", s)
			}
		}},
		{name: "https endpoint", env: s3("MEDIAVAULT_S3_ENDPOINT", "https://s3.example.com/base")},
		{name: "retire grace default", env: env(), check: func(t *testing.T, s Store) {
			if s.RetireGrace != DefaultBlobRetireGrace {
				t.Fatalf("grace %s", s.RetireGrace)
			}
		}},
		{name: "retire grace set", env: env("MEDIAVAULT_BLOB_RETIRE_GRACE", "90m"), check: func(t *testing.T, s Store) {
			if s.RetireGrace != 90*time.Minute {
				t.Fatalf("grace %s", s.RetireGrace)
			}
		}},
		{name: "retire grace bounds", env: env("MEDIAVAULT_BLOB_RETIRE_GRACE", "720h"), check: func(t *testing.T, s Store) {
			if s.RetireGrace != MaxBlobRetireGrace {
				t.Fatalf("grace %s", s.RetireGrace)
			}
		}},
		{name: "retire grace too short", env: env("MEDIAVAULT_BLOB_RETIRE_GRACE", "59s"), wantVar: []string{"MEDIAVAULT_BLOB_RETIRE_GRACE"}},
		{name: "retire grace too long", env: env("MEDIAVAULT_BLOB_RETIRE_GRACE", "721h"), wantVar: []string{"MEDIAVAULT_BLOB_RETIRE_GRACE"}},
		{name: "retire grace zero", env: env("MEDIAVAULT_BLOB_RETIRE_GRACE", "0"), wantVar: []string{"MEDIAVAULT_BLOB_RETIRE_GRACE"}},
		{name: "retire grace not a duration", env: env("MEDIAVAULT_BLOB_RETIRE_GRACE", "a day"), wantVar: []string{"MEDIAVAULT_BLOB_RETIRE_GRACE"}},
		{name: "unknown kind", env: env("MEDIAVAULT_STORE", "gcs"), wantVar: []string{"MEDIAVAULT_STORE"}},
		{name: "fs without dir", env: env("MEDIAVAULT_STORE", "fs"), wantVar: []string{"MEDIAVAULT_STORE_DIR"}},
		{name: "fs relative dir", env: env("MEDIAVAULT_STORE", "fs", "MEDIAVAULT_STORE_DIR", "store"), wantVar: []string{"MEDIAVAULT_STORE_DIR"}},
		{name: "fs group-writable dir", env: env("MEDIAVAULT_STORE", "fs", "MEDIAVAULT_STORE_DIR", wide), wantVar: []string{"MEDIAVAULT_STORE_DIR"}},
		{name: "fs dir is a file", env: env("MEDIAVAULT_STORE", "fs", "MEDIAVAULT_STORE_DIR", notDir), wantVar: []string{"MEDIAVAULT_STORE_DIR"}},
		{name: "fs dir is the data dir", env: env("MEDIAVAULT_STORE", "fs", "MEDIAVAULT_STORE_DIR", data), wantVar: []string{"MEDIAVAULT_STORE_DIR"}},
		{name: "fs dir inside the data dir", env: env("MEDIAVAULT_STORE", "fs", "MEDIAVAULT_STORE_DIR", filepath.Join(data, "objects")), wantVar: []string{"MEDIAVAULT_STORE_DIR"}},
		{name: "fs dir inside the data dir by a link", env: env("MEDIAVAULT_STORE", "fs", "MEDIAVAULT_STORE_DIR", filepath.Join(link, "objects")), wantVar: []string{"MEDIAVAULT_STORE_DIR"}},
		{name: "fs with s3 settings", env: env("MEDIAVAULT_STORE", "fs", "MEDIAVAULT_STORE_DIR", store, "MEDIAVAULT_S3_BUCKET", "b"), wantVar: []string{"MEDIAVAULT_S3_BUCKET"}},
		{name: "s3 with a store dir", env: s3("MEDIAVAULT_STORE_DIR", store), wantVar: []string{"MEDIAVAULT_STORE_DIR"}},
		{name: "settings without a kind", env: env("MEDIAVAULT_STORE_DIR", store, "MEDIAVAULT_S3_REGION", "garage"), wantVar: []string{"MEDIAVAULT_STORE_DIR", "MEDIAVAULT_S3_REGION"}},
		{name: "s3 without endpoint", env: s3("MEDIAVAULT_S3_ENDPOINT", "-"), wantVar: []string{"MEDIAVAULT_S3_ENDPOINT"}},
		{name: "s3 endpoint not http", env: s3("MEDIAVAULT_S3_ENDPOINT", "ftp://garage"), wantVar: []string{"MEDIAVAULT_S3_ENDPOINT"}},
		{name: "s3 endpoint with credentials", env: s3("MEDIAVAULT_S3_ENDPOINT", "http://k:s@garage:3900"), wantVar: []string{"MEDIAVAULT_S3_ENDPOINT"}},
		{name: "s3 endpoint with a query", env: s3("MEDIAVAULT_S3_ENDPOINT", "http://garage:3900/?x=1"), wantVar: []string{"MEDIAVAULT_S3_ENDPOINT"}},
		{name: "s3 without region", env: s3("MEDIAVAULT_S3_REGION", "-"), wantVar: []string{"MEDIAVAULT_S3_REGION"}},
		{name: "s3 without bucket", env: s3("MEDIAVAULT_S3_BUCKET", "-"), wantVar: []string{"MEDIAVAULT_S3_BUCKET"}},
		{name: "s3 bad bucket", env: s3("MEDIAVAULT_S3_BUCKET", "Media_Vault"), wantVar: []string{"MEDIAVAULT_S3_BUCKET"}},
		{name: "s3 without access key file", env: s3("MEDIAVAULT_S3_ACCESS_KEY_FILE", "-"), wantVar: []string{"MEDIAVAULT_S3_ACCESS_KEY_FILE"}},
		{name: "s3 without secret key file", env: s3("MEDIAVAULT_S3_SECRET_KEY_FILE", "-"), wantVar: []string{"MEDIAVAULT_S3_SECRET_KEY_FILE"}},
		{name: "s3 access key file missing", env: s3("MEDIAVAULT_S3_ACCESS_KEY_FILE", filepath.Join(dir, "nope")), wantVar: []string{"MEDIAVAULT_S3_ACCESS_KEY_FILE"}},
		{name: "s3 secret key file missing", env: s3("MEDIAVAULT_S3_SECRET_KEY_FILE", filepath.Join(dir, "nope")), wantVar: []string{"MEDIAVAULT_S3_SECRET_KEY_FILE"}},
		{name: "s3 secret key file empty", env: s3("MEDIAVAULT_S3_SECRET_KEY_FILE", empty), wantVar: []string{"MEDIAVAULT_S3_SECRET_KEY_FILE"}},
		{name: "s3 key in the variable itself", env: s3("MEDIAVAULT_S3_SECRET_KEY", "inline"), wantVar: []string{"MEDIAVAULT_S3_SECRET_KEY"}},
		{name: "s3 everything missing", env: env("MEDIAVAULT_STORE", "s3"), wantVar: []string{
			"MEDIAVAULT_S3_ENDPOINT", "MEDIAVAULT_S3_REGION", "MEDIAVAULT_S3_BUCKET", "MEDIAVAULT_S3_ACCESS_KEY_FILE", "MEDIAVAULT_S3_SECRET_KEY_FILE"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, err := LoadServer(envOf(c.env))
			lines := logging.Lines(err)
			if len(lines) != len(c.wantVar) {
				t.Fatalf("want %d lines naming %v, got %q", len(c.wantVar), c.wantVar, lines)
			}
			for _, v := range c.wantVar {
				if !hasVar(err, v) {
					t.Errorf("no line names %s: %q", v, lines)
				}
			}
			for _, l := range lines {
				if bytes.Contains([]byte(l), storeKeys[0][:4]) || bytes.Contains([]byte(l), storeKeys[1][:4]) {
					t.Fatal("a line holds a key")
				}
			}
			if c.check != nil {
				c.check(t, cfg.Store)
			}
		})
	}
}

// TestStoreLogValueSaysNotWhere: the logged configuration has neither
// the endpoint nor the bucket, and no form of either key.
func TestStoreLogValueSaysNotWhere(t *testing.T) {
	dir := t.TempDir()
	cfg, err := LoadServer(envOf(map[string]string{
		"MEDIAVAULT_DATA_DIR": filepath.Join(dir, "data"), "MEDIAVAULT_STORE": "s3", "MEDIAVAULT_S3_ENDPOINT": "http://garage-host:3900",
		"MEDIAVAULT_S3_REGION": "garage", "MEDIAVAULT_S3_BUCKET": "secret-bucket-name",
		"MEDIAVAULT_S3_ACCESS_KEY_FILE": writeKey(t, dir, "a", storeKeys[0]), "MEDIAVAULT_S3_SECRET_KEY_FILE": writeKey(t, dir, "s", storeKeys[1]),
	}))
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("config", "config", cfg)
	out := buf.String()
	for _, s := range []string{"garage-host", "secret-bucket-name"} {
		if strings.Contains(out, s) {
			t.Errorf("the log line names %s: %s", s, out)
		}
	}
	if !strings.Contains(out, `"s3_secret_key_set":true`) {
		t.Errorf("the log line lacks the store: %s", out)
	}
	secrettest.NeverPrinted(t, "config.Store", cfg.Store, storeKeys[0], storeKeys[1])
	secrettest.NeverPrinted(t, "config.Server", cfg, storeKeys[0], storeKeys[1])
}
