package playback

import (
	"crypto/hkdf"
	"crypto/sha512"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestSignerDomainSeparation: tokens signed under the URL-signing key
// verify under no other server secret of the same key file, and play and
// download tokens do not stand in for each other.
func TestSignerDomainSeparation(t *testing.T) {
	kr, err := vault.ParseKeyFile(vault.GenerateKeyFile())
	if err != nil {
		t.Fatal(err)
	}
	signer := func(get func() (vault.Key, error)) *Signer {
		k, err := get()
		if err != nil {
			t.Fatal(err)
		}
		s, err := NewSigner(k)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	url, auth, cur := signer(kr.URLSigningKey), signer(kr.AuthCodeKey), signer(kr.SyncCursorKey)
	now := time.Unix(1_800_000_000, 0)
	exp := now.Add(time.Hour)
	tok, dl := url.Sign(sessA, exp), url.SignDownload(sessA)
	for name, o := range map[string]*Signer{"auth-code": auth, "sync-cursor": cur} {
		if _, err := o.Verify(tok, sessA, now); err == nil {
			t.Errorf("a play token verified under the %s key", name)
		}
		if err := o.VerifyDownload(dl, sessA); err == nil {
			t.Errorf("a download token verified under the %s key", name)
		}
	}
	if _, err := url.Verify(dl, sessA, now); err == nil {
		t.Error("a download token verified as a play token")
	}
	if err := url.VerifyDownload(tok, sessA); err == nil {
		t.Error("a play token verified as a download token")
	}
}

// TestSignerNeverPrinted: a Signer prints none of the key file's lines or
// the keys derived from them, in any shape or verb.
func TestSignerNeverPrinted(t *testing.T) {
	file := vault.GenerateKeyFile()
	kr, err := vault.ParseKeyFile(file)
	if err != nil {
		t.Fatal(err)
	}
	k, err := kr.URLSigningKey()
	if err != nil {
		t.Fatal(err)
	}
	s, err := NewSigner(k)
	if err != nil {
		t.Fatal(err)
	}
	var needles [][]byte
	for _, l := range strings.Split(strings.TrimSpace(string(file)), "\n")[1:] {
		raw, _ := base64.RawURLEncoding.DecodeString(l[strings.IndexByte(l, ' ')+1:])
		needles = append(needles, raw)
		if strings.HasPrefix(l, "server ") {
			d, err := hkdf.Key(sha512.New384, raw, nil, "MV server v1 url-signing", 32)
			if err != nil {
				t.Fatal(err)
			}
			needles = append(needles, d)
		}
	}
	secrettest.NeverPrinted(t, "Signer", *s, needles...)
	secrettest.NeverPrinted(t, "*Signer", s, needles...)
}
