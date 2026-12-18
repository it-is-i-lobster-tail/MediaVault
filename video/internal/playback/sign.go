package playback

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"io"
	"io/fs"
	"os"
	"time"
)

// Signed media URLs carry a token in the path:
//
//	token = base64url(expiry_be8 || HMAC-SHA256(key, "mediavault-video-play-v1\x00" || play_session_id || "\x00" || expiry_be8))
//
// expiry is unix seconds. The token binds the play session id and the
// expiry; nothing else about the session is trusted from the URL.

const (
	tokenDomain = "mediavault-video-play-v1\x00"
	// MinKeyLen is the shortest accepted signing key.
	MinKeyLen = 32
	// KeyFile is the name of the generated key in the data directory.
	KeyFile = "url-signing.key"
	// tokenLen is the encoded length: 8 + 32 bytes, unpadded base64url.
	tokenLen = 54
)

// errBadToken is returned by Verify for every failure; callers turn it into
// ErrNotFound so the cause is never revealed.
var errBadToken = errors.New("playback: bad media token")

// Signer signs and verifies media URL tokens.
type Signer struct {
	key []byte
}

// NewSigner returns a Signer for key (at least MinKeyLen bytes).
func NewSigner(key []byte) (*Signer, error) {
	if len(key) < MinKeyLen {
		return nil, fmt.Errorf("playback: url signing key must be at least %d bytes", MinKeyLen)
	}
	return &Signer{key: append([]byte(nil), key...)}, nil
}

func (s *Signer) mac(playSessionID string, exp [8]byte) []byte {
	m := hmac.New(sha256.New, s.key)
	io.WriteString(m, tokenDomain)
	io.WriteString(m, playSessionID)
	m.Write([]byte{0})
	m.Write(exp[:])
	return m.Sum(nil)
}

// Sign returns a token for playSessionID valid until expiry (to the second).
func (s *Signer) Sign(playSessionID string, expiry time.Time) string {
	var exp [8]byte
	binary.BigEndian.PutUint64(exp[:], uint64(expiry.Unix()))
	return base64.RawURLEncoding.EncodeToString(append(exp[:], s.mac(playSessionID, exp)...))
}

// Verify checks token for playSessionID at now: well formed, the HMAC
// matches (constant time) and the expiry has not passed. It returns the
// expiry. Every failure is the same error.
func (s *Signer) Verify(token, playSessionID string, now time.Time) (time.Time, error) {
	if len(token) != tokenLen {
		return time.Time{}, errBadToken
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 8+sha256.Size {
		return time.Time{}, errBadToken
	}
	var exp [8]byte
	copy(exp[:], raw[:8])
	if !hmac.Equal(raw[8:], s.mac(playSessionID, exp)) {
		return time.Time{}, errBadToken
	}
	secs := binary.BigEndian.Uint64(exp[:])
	if secs > 1<<62 || int64(secs) <= now.Unix() {
		return time.Time{}, errBadToken
	}
	return time.Unix(int64(secs), 0), nil
}

// Download URLs carry a token without an expiry, since the URL of a grant
// may never change while the grant lives and renewing moves the expiry:
//
//	token = base64url(HMAC-SHA256(key, "mediavault-video-download-v1\x00" || download_id))
//
// The grant's state and expiry are checked in the database on every
// request. The domain prefix keeps a download token from verifying as a
// play token or the reverse (their lengths differ as well).
const (
	downloadTokenDomain = "mediavault-video-download-v1\x00"
	// downloadTokenLen is the encoded length: 32 bytes, unpadded base64url.
	downloadTokenLen = 43
)

func (s *Signer) downloadMAC(downloadID string) []byte {
	m := hmac.New(sha256.New, s.key)
	io.WriteString(m, downloadTokenDomain)
	io.WriteString(m, downloadID)
	return m.Sum(nil)
}

// SignDownload returns the token of a download grant's URLs.
func (s *Signer) SignDownload(downloadID string) string {
	return base64.RawURLEncoding.EncodeToString(s.downloadMAC(downloadID))
}

// VerifyDownload checks a download token (well formed, the HMAC matches
// in constant time). Every failure is the same error.
func (s *Signer) VerifyDownload(token, downloadID string) error {
	if len(token) != downloadTokenLen {
		return errBadToken
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != sha256.Size || !hmac.Equal(raw, s.downloadMAC(downloadID)) {
		return errBadToken
	}
	return nil
}

// maxKeyFileLen caps the stored key file. A longer file is refused rather
// than read in part, so the key in use is always the whole file.
const maxKeyFileLen = 64 << 10

// LoadOrCreateKey returns the URL signing key: configured if non-empty (it
// must be at least MinKeyLen bytes), else the key stored in dataRoot as
// KeyFile, generating 32 random bytes on first use. The stored file is read
// back on later starts so tokens survive restarts.
//
// Creation is atomic: the key is written and synced under a temporary name,
// then hard-linked to KeyFile, which never replaces an existing file. So
// KeyFile is either absent or complete, and when several starts race, every
// loser reads the winner's key. An existing KeyFile that is empty, short or
// over 64 KiB is an error, never silently regenerated: regenerating would
// invalidate every URL already handed out and hide a damaged data directory.
func LoadOrCreateKey(dataRoot *os.Root, configured []byte) ([]byte, error) {
	if len(configured) > 0 {
		if len(configured) < MinKeyLen {
			return nil, fmt.Errorf("playback: configured url signing key is %d bytes; at least %d are required", len(configured), MinKeyLen)
		}
		return append([]byte(nil), configured...), nil
	}
	if dataRoot == nil {
		return nil, errors.New("playback: no data directory for the url signing key")
	}
	key, err := readKey(dataRoot)
	if !errors.Is(err, fs.ErrNotExist) {
		return key, err
	}
	key = make([]byte, 32)
	_, _ = rand.Read(key) // crypto/rand.Read never fails (Go 1.24+)
	tmp := "." + KeyFile + "." + db.NewID() + ".tmp"
	if err := writeTemp(dataRoot, tmp, key); err != nil {
		_ = dataRoot.Remove(tmp)
		return nil, err
	}
	lerr := dataRoot.Link(tmp, KeyFile)
	_ = dataRoot.Remove(tmp)
	switch {
	case lerr == nil:
		return key, nil
	case errors.Is(lerr, fs.ErrExist):
		// Another start won the race (or the name is taken by something
		// that cannot be read, such as a dangling symlink).
		key, err := readKey(dataRoot)
		if err != nil {
			return nil, fmt.Errorf("playback: read %s: %w", KeyFile, err)
		}
		return key, nil
	default:
		return nil, fmt.Errorf("playback: create %s: %w", KeyFile, lerr)
	}
}

// writeTemp creates name (0600 whatever the umask), writes data and syncs
// it, so the file is complete before it is linked into place.
func writeTemp(dataRoot *os.Root, name string, data []byte) error {
	f, err := dataRoot.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("playback: create temporary %s: %w", KeyFile, err)
	}
	_, werr := f.Write(data)
	if werr == nil {
		werr = f.Chmod(0o600)
	}
	if werr == nil {
		werr = f.Sync()
	}
	if err := errors.Join(werr, f.Close()); err != nil {
		return fmt.Errorf("playback: write temporary %s: %w", KeyFile, err)
	}
	return nil
}

func readKey(dataRoot *os.Root) ([]byte, error) {
	f, err := dataRoot.OpenFile(KeyFile, openReadFlags, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	if err != nil {
		return nil, fmt.Errorf("playback: open %s: %w", KeyFile, err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("playback: stat %s: %w", KeyFile, err)
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("playback: %s is not a regular file", KeyFile)
	}
	if st.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o600); err != nil {
			return nil, fmt.Errorf("playback: tighten %s to 0600: %w", KeyFile, err)
		}
	}
	key, err := io.ReadAll(io.LimitReader(f, maxKeyFileLen+1))
	if err != nil {
		return nil, fmt.Errorf("playback: read %s: %w", KeyFile, err)
	}
	if len(key) > maxKeyFileLen {
		return nil, fmt.Errorf("playback: %s is larger than %d bytes; remove it or replace it with a valid key", KeyFile, maxKeyFileLen)
	}
	if len(key) < MinKeyLen {
		return nil, fmt.Errorf("playback: %s holds %d bytes; at least %d are required (remove it to generate a new key)", KeyFile, len(key), MinKeyLen)
	}
	return key, nil
}
