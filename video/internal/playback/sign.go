package playback

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// Signed media URLs carry a token in the path:
//
//	token = base64url(expiry_be8 || HMAC-SHA256(key, "mediavault-video-play-v1\x00" || play_session_id || "\x00" || expiry_be8))
//
// expiry is unix seconds. The token binds the play session id and the
// expiry; nothing else about the session is trusted from the URL.

const (
	tokenDomain = "mediavault-video-play-v1\x00"
	// tokenLen is the encoded length: 8 + 32 bytes, unpadded base64url.
	tokenLen = 54
)

// errBadToken is returned by Verify for every failure; callers turn it into
// ErrNotFound so the cause is never revealed.
var errBadToken = errors.New("playback: bad media token")

// Signer signs and verifies media URL tokens.
type Signer struct {
	key vault.Key
}

// NewSigner returns a Signer for key, the key file's URL-signing key
// (vault.Keyring.URLSigningKey). The Signer keeps its own copy.
func NewSigner(key vault.Key) (*Signer, error) {
	k, err := key.Clone()
	if err != nil {
		return nil, fmt.Errorf("playback: url signing key: %w", err)
	}
	return &Signer{key: k}, nil
}

// tag is HMAC-SHA256 under the signing key. NewSigner checked the key
// and nothing zeroes the Signer's copy, so it cannot fail.
func (s *Signer) tag(msg []byte) []byte {
	t, err := s.key.MAC(sha256.New, msg)
	if err != nil {
		panic(err)
	}
	return t
}

func (s *Signer) mac(playSessionID string, exp [8]byte) []byte {
	msg := append([]byte(tokenDomain), playSessionID...)
	msg = append(append(msg, 0), exp[:]...)
	return s.tag(msg)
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
	return s.tag(append([]byte(downloadTokenDomain), downloadID...))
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
