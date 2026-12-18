package edge

import (
	"crypto/hmac"
	"crypto/sha512"
	"errors"
)

// KeySize is the size of every MAC key in this package.
const KeySize = 32

// MACSize is the size of every MAC: HMAC-SHA-384 truncated to 128 bits.
const MACSize = 16

// Key is a MAC key the caller derived elsewhere (the core's keyring from
// the key file's server secret; on the edge, the ticket key it got at
// enrolment). Its bytes cannot be read back or printed.
type Key struct {
	b   [KeySize]byte
	set bool
}

// NewKey wraps exactly KeySize bytes.
func NewKey(b []byte) (Key, error) {
	if len(b) != KeySize {
		return Key{}, errors.New("edge: a key is 32 bytes")
	}
	var k Key
	copy(k.b[:], b)
	k.set = true
	return k, nil
}

// String keeps a key out of logs and error messages.
func (Key) String() string { return "edge.Key([redacted])" }

// GoString keeps a key out of %#v.
func (Key) GoString() string { return "edge.Key([redacted])" }

// mac is HMAC-SHA-384 over label, then the parts, truncated to MACSize.
func (k Key) mac(label string, parts ...[]byte) [MACSize]byte {
	h := hmac.New(sha512.New384, k.b[:])
	h.Write([]byte(label))
	for _, p := range parts {
		h.Write(p)
	}
	var out [MACSize]byte
	copy(out[:], h.Sum(nil))
	return out
}
