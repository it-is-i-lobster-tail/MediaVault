package playback

import (
	"bytes"
	"encoding/base64"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

const (
	sessA = "11111111-1111-4111-8111-111111111111"
	sessB = "22222222-2222-4222-8222-222222222222"
)

func TestSignerRoundTrip(t *testing.T) {
	s, err := NewSigner(testKey)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	exp := now.Add(MaxSessionAge)
	tok := s.Sign(sessA, exp)
	if len(tok) != tokenLen {
		t.Fatalf("token length %d, want %d", len(tok), tokenLen)
	}
	got, err := s.Verify(tok, sessA, now)
	if err != nil || !got.Equal(exp) {
		t.Fatalf("Verify = %v, %v; want %v", got, err, exp)
	}
	// Signing is deterministic: the same expiry gives the same URL.
	if s.Sign(sessA, exp) != tok {
		t.Fatal("signing the same session and expiry twice differs")
	}
}

func TestSignerRejects(t *testing.T) {
	s, _ := NewSigner(testKey)
	other, _ := NewSigner(mustURLKey(vault.GenerateKeyFile()))
	now := time.Unix(1_800_000_000, 0)
	exp := now.Add(time.Hour)
	tok := s.Sign(sessA, exp)
	raw, _ := base64.RawURLEncoding.DecodeString(tok)

	flip := func(i int) string {
		b := append([]byte(nil), raw...)
		b[i] ^= 1
		return base64.RawURLEncoding.EncodeToString(b)
	}
	// A token whose expiry was moved later by hand keeps the old MAC.
	extended := func() string {
		b := append([]byte(nil), raw...)
		b[6]++ // later expiry
		return base64.RawURLEncoding.EncodeToString(b)
	}()

	cases := []struct {
		name, tok, sess string
		at              time.Time
	}{
		{"wrong session", tok, sessB, now},
		{"expired", tok, sessA, exp},
		{"long expired", tok, sessA, exp.Add(time.Hour)},
		{"other key", other.Sign(sessA, exp), sessA, now},
		{"tampered mac first byte", flip(8), sessA, now},
		{"tampered mac last byte", flip(len(raw) - 1), sessA, now},
		{"tampered expiry", flip(7), sessA, now},
		{"extended expiry", extended, sessA, now},
		{"truncated", tok[:len(tok)-1], sessA, now},
		{"padded", tok + "=", sessA, now},
		{"longer", tok + "A", sessA, now},
		{"empty", "", sessA, now},
		{"std alphabet", strings.Repeat("+", tokenLen), sessA, now},
		{"not base64", strings.Repeat("!", tokenLen), sessA, now},
		{"session id suffix", tok, sessA + "x", now},
		{"empty session", tok, "", now},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if _, err := s.Verify(c.tok, c.sess, c.at); err != errBadToken {
				t.Fatalf("Verify = %v, want errBadToken", err)
			}
		})
	}
}

// TestSignerConstantTimeCompare pins the comparison to hmac.Equal: a token
// matching the MAC in every byte but the last fails exactly as one that
// differs in the first byte, through the same path.
func TestSignerConstantTimeCompare(t *testing.T) {
	src, err := os.ReadFile("sign.go")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(src, []byte("hmac.Equal(raw[8:], s.mac(playSessionID, exp))")) {
		t.Fatal("Verify no longer compares the MAC with hmac.Equal")
	}
	for _, bad := range []string{"bytes.Equal", "string(raw", "== string("} {
		if bytes.Contains(src, []byte(bad)) {
			t.Errorf("sign.go uses %q; MACs must be compared in constant time", bad)
		}
	}
}

// TestSignerKeyFromKeyFile: the signing key is the key file's: the same
// file read again (a restart) verifies play and download tokens, another
// file (another server line) verifies neither, a zeroed key is refused
// and the Signer keeps its own copy.
func TestSignerKeyFromKeyFile(t *testing.T) {
	file := vault.GenerateKeyFile()
	now := time.Unix(1_800_000_000, 0)
	exp := now.Add(time.Hour)
	s, err := NewSigner(mustURLKey(file))
	if err != nil {
		t.Fatal(err)
	}
	tok, dl := s.Sign(sessA, exp), s.SignDownload(sessB)
	again, _ := NewSigner(mustURLKey(file))
	if _, err := again.Verify(tok, sessA, now); err != nil {
		t.Fatalf("play token after a restart: %v", err)
	}
	if err := again.VerifyDownload(dl, sessB); err != nil {
		t.Fatalf("download token after a restart: %v", err)
	}
	other, _ := NewSigner(mustURLKey(vault.GenerateKeyFile()))
	if _, err := other.Verify(tok, sessA, now); err == nil {
		t.Fatal("play token verified under another server secret")
	}
	if err := other.VerifyDownload(dl, sessB); err == nil {
		t.Fatal("download token verified under another server secret")
	}
	k := mustURLKey(file)
	own, _ := NewSigner(k)
	k.Zero()
	if own.Sign(sessA, exp) != tok {
		t.Fatal("signer shares the caller's key")
	}
	zeroed := mustURLKey(file)
	copyOf := zeroed
	zeroed.Zero()
	if _, err := NewSigner(copyOf); err == nil {
		t.Fatal("a zeroed key was accepted")
	}
	if _, err := NewSigner(vault.Key{}); err == nil {
		t.Fatal("the zero key was accepted")
	}
}
