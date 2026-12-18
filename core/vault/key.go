package vault

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
)

// Key is a 32-byte secret: a DEK, a library KEK or a root wrapping key.
//
// The bytes sit two pointers deep (Key -> keySlot -> bytes) so that
// nothing that prints by reflection can reach them: fmt dereferences at
// most one pointer, even on its bad-verb path (%p, %s on a pointer), so
// fmt with any verb and slog show at most an address for a Key held in
// any struct, exported field or not, and encoding/json writes {}. Copies
// of a Key share one slot, so Zero clears the bytes and invalidates every
// copy; the Writer and Reader keep private copies, which they clear
// themselves. The zero Key, and a Key whose bytes are all zero, is
// refused by every function that takes one.
type Key struct {
	s *keySlot
}

type keySlot struct {
	b *[KeySize]byte
}

var errNoKey = errors.New("vault: key is unset or zeroed")

func newKeyBytes() Key { return Key{s: &keySlot{b: new([KeySize]byte)}} }

// raw is nil for the zero Key and a zeroed one.
func (k Key) raw() *[KeySize]byte {
	if k.s == nil {
		return nil
	}
	return k.s.b
}

// NewKey returns a key drawn from crypto/rand.
func NewKey() Key {
	k := newKeyBytes()
	_, _ = rand.Read(k.raw()[:]) // never fails: it crashes the program instead
	return k
}

// KeyFromBytes copies a 32-byte secret into a Key, for a keyring that
// derives its keys elsewhere. The caller should clear its own copy. All
// zero bytes are refused: such a key is a bug, not a secret.
func KeyFromBytes(b []byte) (Key, error) {
	if len(b) != KeySize {
		return Key{}, errors.New("vault: a key is 32 bytes")
	}
	k := newKeyBytes()
	copy(k.raw()[:], b)
	if !k.valid() {
		return Key{}, errNoKey
	}
	return k, nil
}

// Zero overwrites the key's bytes, which every copy of this Key shares,
// and leaves this Key and every copy unusable: any later use is refused.
func (k *Key) Zero() {
	if b := k.raw(); b != nil {
		clear(b[:])
		k.s.b = nil
	}
	k.s = nil
}

// valid is false for the zero Key and for a zeroed one.
func (k Key) valid() bool {
	var zero [KeySize]byte
	b := k.raw()
	return b != nil && subtle.ConstantTimeCompare(b[:], zero[:]) == 0
}

// Clone returns a Key with its own bytes, so a holder that zeroes its
// copy leaves the original, and every other copy, intact.
func (k Key) Clone() (Key, error) {
	if !k.valid() {
		return Key{}, errNoKey
	}
	c := newKeyBytes()
	*c.raw() = *k.raw()
	return c, nil
}

// equal compares in constant time; two invalid keys are not equal.
func (k Key) equal(o Key) bool {
	return k.valid() && o.valid() && subtle.ConstantTimeCompare(k.raw()[:], o.raw()[:]) == 1
}

// String returns "[redacted]".
func (Key) String() string { return "[redacted]" }

// GoString returns "[redacted]".
func (Key) GoString() string { return "[redacted]" }

// Format writes "[redacted]" for every verb that reaches it.
func (Key) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }
