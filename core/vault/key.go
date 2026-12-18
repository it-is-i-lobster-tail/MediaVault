package vault

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io"
)

// Key is a 32-byte secret: a DEK, a library KEK or a root wrapping key.
// Its bytes are unexported so that no fmt verb, %#v and %x included, and
// no JSON encoding can print them; a struct that holds a Key in an
// unexported field is the one way around that, so keep keys in exported
// fields or locals.
type Key struct {
	b [KeySize]byte
}

// NewKey returns a key drawn from crypto/rand.
func NewKey() Key {
	var k Key
	_, _ = rand.Read(k.b[:]) // never fails: it crashes the program instead
	return k
}

// KeyFromBytes copies a 32-byte secret into a Key, for a keyring that
// derives its keys elsewhere. The caller should clear its own copy.
func KeyFromBytes(b []byte) (Key, error) {
	var k Key
	if len(b) != KeySize {
		return k, errors.New("vault: a key is 32 bytes")
	}
	copy(k.b[:], b)
	return k, nil
}

// Zero overwrites the key. Copies made earlier keep their bytes.
func (k *Key) Zero() {
	clear(k.b[:])
}

// String returns "[redacted]".
func (Key) String() string { return "[redacted]" }

// GoString returns "[redacted]".
func (Key) GoString() string { return "[redacted]" }

// Format writes "[redacted]" for every verb, so %x and %v cannot leak the
// bytes either.
func (Key) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }
