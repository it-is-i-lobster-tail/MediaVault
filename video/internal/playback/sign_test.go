package playback

import (
	"bytes"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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
	other, _ := NewSigner(bytes.Repeat([]byte{'k'}, 32))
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

func TestNewSignerKeyLength(t *testing.T) {
	if _, err := NewSigner(make([]byte, MinKeyLen-1)); err == nil {
		t.Fatal("a 31-byte key was accepted")
	}
	key := bytes.Repeat([]byte{1}, MinKeyLen)
	s, err := NewSigner(key)
	if err != nil {
		t.Fatal(err)
	}
	key[0] = 2 // the signer keeps its own copy
	if !bytes.Equal(s.key, bytes.Repeat([]byte{1}, MinKeyLen)) {
		t.Fatal("signer shares the caller's key slice")
	}
}

func TestLoadOrCreateKey(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	k1, err := LoadOrCreateKey(root, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(k1) != 32 {
		t.Fatalf("generated key is %d bytes", len(k1))
	}
	st, err := os.Stat(filepath.Join(dir, KeyFile))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %o, want 0600", st.Mode().Perm())
	}
	k2, err := LoadOrCreateKey(root, nil)
	if err != nil || !bytes.Equal(k1, k2) {
		t.Fatalf("second load = %x, %v; want the stored key", k2, err)
	}

	// A key file opened up by someone is tightened, not refused.
	if err := os.Chmod(filepath.Join(dir, KeyFile), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateKey(root, nil); err != nil {
		t.Fatal(err)
	}
	if st, _ := os.Stat(filepath.Join(dir, KeyFile)); st.Mode().Perm() != 0o600 {
		t.Fatalf("key file mode %o after load, want 0600", st.Mode().Perm())
	}

	// The configured key wins and is not written anywhere.
	conf := bytes.Repeat([]byte{'c'}, 40)
	k3, err := LoadOrCreateKey(root, conf)
	if err != nil || !bytes.Equal(k3, conf) {
		t.Fatalf("configured key = %x, %v", k3, err)
	}
	if _, err := LoadOrCreateKey(root, []byte("short")); err == nil {
		t.Fatal("a short configured key was accepted")
	}

	// A truncated stored key is an error, never silently replaced.
	if err := os.WriteFile(filepath.Join(dir, KeyFile), []byte("tiny"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadOrCreateKey(root, nil); err == nil {
		t.Fatal("a truncated key file was accepted")
	}

	// A symlink pointing out of the data directory is not followed.
	out := filepath.Join(t.TempDir(), "elsewhere.key")
	if err := os.WriteFile(out, bytes.Repeat([]byte{'e'}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	dir2 := t.TempDir()
	if err := os.Symlink(out, filepath.Join(dir2, KeyFile)); err != nil {
		t.Skip("symlinks not available:", err)
	}
	root2, err := os.OpenRoot(dir2)
	if err != nil {
		t.Fatal(err)
	}
	defer root2.Close()
	if k, err := LoadOrCreateKey(root2, nil); err == nil {
		t.Fatalf("a key outside the data directory was read: %x", k)
	}
}
