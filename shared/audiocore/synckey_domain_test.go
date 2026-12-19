package audiocore

import (
	"crypto/hkdf"
	"crypto/sha512"
	"encoding/base64"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestSyncCursorKeyDomainSeparation: a cursor sealed under the sync-cursor
// key does not open under the auth-code or URL-signing key of the same key
// file.
func TestSyncCursorKeyDomainSeparation(t *testing.T) {
	kr, err := vault.ParseKeyFile(vault.GenerateKeyFile())
	if err != nil {
		t.Fatal(err)
	}
	app := func(get func() (vault.Key, error)) *App {
		k, err := get()
		if err != nil {
			t.Fatal(err)
		}
		return &App{syncKey: k}
	}
	cur := app(kr.SyncCursorKey).sealSyncCursor("acct", []byte(`{"v":1}`))
	if _, ok := app(kr.SyncCursorKey).openSyncCursor("acct", cur); !ok {
		t.Fatal("own key does not open its cursor")
	}
	for name, get := range map[string]func() (vault.Key, error){"auth-code": kr.AuthCodeKey, "url-signing": kr.URLSigningKey} {
		if _, ok := app(get).openSyncCursor("acct", cur); ok {
			t.Errorf("a cursor opened under the %s key", name)
		}
	}
}

// TestConfigNeverPrintsSyncCursorKey: a Config holding the sync-cursor key
// prints none of the key file's lines or derived keys, in any shape or
// verb, and the key stays out of the JSON form.
func TestConfigNeverPrintsSyncCursorKey(t *testing.T) {
	file := vault.GenerateKeyFile()
	kr, err := vault.ParseKeyFile(file)
	if err != nil {
		t.Fatal(err)
	}
	k, err := kr.SyncCursorKey()
	if err != nil {
		t.Fatal(err)
	}
	c := Config{StateDir: "/state", SyncCursorKey: k}
	var needles [][]byte
	for _, l := range strings.Split(strings.TrimSpace(string(file)), "\n")[1:] {
		raw, _ := base64.RawURLEncoding.DecodeString(l[strings.IndexByte(l, ' ')+1:])
		needles = append(needles, raw)
		if strings.HasPrefix(l, "server ") {
			d, err := hkdf.Key(sha512.New384, raw, nil, "MV server v1 sync-cursor", 32)
			if err != nil {
				t.Fatal(err)
			}
			needles = append(needles, d)
		}
	}
	secrettest.NeverPrinted(t, "Config", c, needles...)
	secrettest.NeverPrinted(t, "*Config", &c, needles...)
}
