package auth

import (
	"crypto/sha256"
)

// mac is HMAC-SHA256 under the auth-code key, with a purpose prefix so an
// email code and a pairing code can never stand in for each other.
func (s *Service) mac(purpose, v string) []byte {
	msg := make([]byte, 0, len(purpose)+1+len(v))
	msg = append(append(append(msg, purpose...), 0), v...)
	t, err := s.cfg.HMACKey.MAC(sha256.New, msg)
	if err != nil {
		// New checked the key and the Service holds its own copy, which
		// nothing zeroes: this cannot happen.
		panic(err)
	}
	return t
}
