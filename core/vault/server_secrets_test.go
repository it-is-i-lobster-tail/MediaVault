package vault

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"os"
	"path/filepath"
	"testing"
)

// serverSecretLabels are frozen here on purpose: a renamed label silently
// voids every outstanding code, URL and cursor, so it must fail a test.
var serverSecretLabels = map[string]string{
	"auth":   "MV server v1 auth-codes",
	"url":    "MV server v1 url-signing",
	"cursor": "MV server v1 sync-cursor",
}

func keyFileOf(root, server []byte) []byte {
	e := base64.RawURLEncoding
	return []byte("mediavault-keyfile v1\nroot " + e.EncodeToString(root) + "\nserver " + e.EncodeToString(server) + "\n")
}

func fill(b byte) []byte {
	k := make([]byte, KeySize)
	for i := range k {
		k[i] = b + byte(i)
	}
	return k
}

// macsOf is the MAC of one fixed message under each server secret.
func macsOf(t *testing.T, kr *Keyring) map[string]string {
	t.Helper()
	out := map[string]string{}
	for name, get := range map[string]func() (Key, error){"auth": kr.AuthCodeKey, "url": kr.URLSigningKey, "cursor": kr.SyncCursorKey} {
		k, err := get()
		if err != nil {
			t.Fatal(err)
		}
		m, err := k.MAC(sha256.New, []byte("probe"))
		if err != nil {
			t.Fatal(err)
		}
		out[name] = string(m)
	}
	return out
}

// TestServerSecretsFollowTheServerLine: restarts (the same file loaded
// again) give the same three secrets, they equal an independent HKDF of
// the server line, another server line gives three unrelated ones, a
// changed root line changes none of them, and the three never coincide.
func TestServerSecretsFollowTheServerLine(t *testing.T) {
	root, server := fill(1), fill(100)
	file := keyFileOf(root, server)
	dir := t.TempDir()
	path := filepath.Join(dir, "keys")
	if err := os.WriteFile(path, file, 0o600); err != nil {
		t.Fatal(err)
	}
	var runs []map[string]string
	for range 2 { // two "restarts" from the disk
		kr, err := LoadKeyFile(path)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, macsOf(t, kr))
	}
	for n, got := range runs[0] {
		if runs[1][n] != got {
			t.Errorf("%s secret changed across a restart", n)
		}
		d, err := hkdf.Key(sha512.New384, server, nil, serverSecretLabels[n], KeySize)
		if err != nil {
			t.Fatal(err)
		}
		h := hmac.New(sha256.New, d)
		h.Write([]byte("probe"))
		if string(h.Sum(nil)) != got {
			t.Errorf("%s secret is not HKDF-SHA384(server line, %q)", n, serverSecretLabels[n])
		}
	}
	if a, u, c := runs[0]["auth"], runs[0]["url"], runs[0]["cursor"]; a == u || a == c || u == c {
		t.Fatal("two server secrets are equal: no domain separation")
	}

	other, err := ParseKeyFile(keyFileOf(root, fill(101)))
	if err != nil {
		t.Fatal(err)
	}
	om := macsOf(t, other)
	moved, err := ParseKeyFile(keyFileOf(fill(50), server))
	if err != nil {
		t.Fatal(err)
	}
	mm := macsOf(t, moved)
	for n, got := range runs[0] {
		for n2, o := range om {
			if o == got {
				t.Errorf("another server line gave the same %s secret as %s", n2, n)
			}
		}
		if mm[n] != got {
			t.Errorf("%s secret depends on the root line", n)
		}
	}
}
