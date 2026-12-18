package vault

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
)

// MVWK v1: wrapped = nonce12 || AES-256-GCM-Seal(wrapping key, nonce12,
// key, AD), 60 bytes. Random nonces are safe here: a KEK wraps one DEK
// per blob and a root wrapping key one KEK per library generation, far
// below GCM's 2^32 random-nonce bound.
const (
	dekLabel = "MVWK v1 dek"
	kekLabel = "MVWK v1 library"
)

// dekAD is "MVWK v1 dek" || 0x00 || lp(blob id) || library id (16) ||
// u32be(KEK generation).
func dekAD(blobID string, libraryID [16]byte, generation uint32) ([]byte, error) {
	if !validLabel(blobID) {
		return nil, errors.New("vault: blob id must be 1..255 printable ASCII bytes")
	}
	ad := make([]byte, 0, len(dekLabel)+1+1+len(blobID)+16+4)
	ad = append(ad, dekLabel...)
	ad = append(ad, 0)
	ad = appendLP(ad, blobID)
	ad = append(ad, libraryID[:]...)
	return binary.BigEndian.AppendUint32(ad, generation), nil
}

// kekAD is "MVWK v1 library" || 0x00 || library id (16) ||
// u32be(generation) || root key id (16).
func kekAD(libraryID [16]byte, generation uint32, rootKeyID [16]byte) []byte {
	ad := make([]byte, 0, len(kekLabel)+1+16+4+16)
	ad = append(ad, kekLabel...)
	ad = append(ad, 0)
	ad = append(ad, libraryID[:]...)
	ad = binary.BigEndian.AppendUint32(ad, generation)
	return append(ad, rootKeyID[:]...)
}

func wrapKey(wrapping, k Key, ad []byte, nonce [NonceSize]byte) ([WrappedKeySize]byte, error) {
	var out [WrappedKeySize]byte
	if !k.valid() {
		return out, errNoKey
	}
	aead, err := newGCM(wrapping)
	if err != nil {
		return out, err
	}
	copy(out[:NonceSize], nonce[:])
	aead.Seal(out[NonceSize:NonceSize], nonce[:], k.raw()[:], ad)
	return out, nil
}

func randomNonce() [NonceSize]byte {
	var n [NonceSize]byte
	_, _ = rand.Read(n[:]) // never fails: it crashes the program instead
	return n
}

func unwrapKey(wrapping Key, wrapped, ad []byte) (Key, error) {
	aead, err := newGCM(wrapping)
	if err != nil {
		return Key{}, err
	}
	if len(wrapped) != WrappedKeySize {
		return Key{}, ErrAuth
	}
	k := newKeyBytes()
	if _, err := aead.Open(k.raw()[:0], wrapped[:NonceSize], wrapped[NonceSize:], ad); err != nil {
		k.Zero()
		return Key{}, ErrAuth
	}
	if !k.valid() {
		return Key{}, errNoKey // a wrapped all-zero key is a bug upstream
	}
	return k, nil
}

// wrapDEK wraps a blob's DEK under its library's KEK of the given
// generation and returns the key block the writer stores. Only NewWriter
// (and the tests) call it, so a DEK is wrapped for exactly one object.
func wrapDEK(kek, dek Key, blobID string, libraryID [16]byte, generation uint32) (KeyBlock, error) {
	ad, err := dekAD(blobID, libraryID, generation)
	if err != nil {
		return KeyBlock{}, err
	}
	w, err := wrapKey(kek, dek, ad, randomNonce())
	if err != nil {
		return KeyBlock{}, err
	}
	return KeyBlock{LibraryID: libraryID, KEKGeneration: generation, WrappedDEK: w}, nil
}

// UnwrapDEK opens a wrapped DEK. Any other blob id, library, generation
// or KEK, or any changed byte, is ErrAuth.
func UnwrapDEK(kek Key, wrapped []byte, blobID string, libraryID [16]byte, generation uint32) (Key, error) {
	ad, err := dekAD(blobID, libraryID, generation)
	if err != nil {
		return Key{}, err
	}
	return unwrapKey(kek, wrapped, ad)
}

// WrapKEK wraps a library's KEK of the given generation under the
// wrapping key derived from a root key whose id is rootKeyID; binding the
// id means a row rewrapped under a new root cannot be opened under the
// old one by mistake.
func WrapKEK(rootWrap, kek Key, libraryID [16]byte, generation uint32, rootKeyID [16]byte) ([WrappedKeySize]byte, error) {
	return wrapKey(rootWrap, kek, kekAD(libraryID, generation, rootKeyID), randomNonce())
}

// UnwrapKEK opens a wrapped library KEK. Any other library, generation,
// root key id or wrapping key, or any changed byte, is ErrAuth.
func UnwrapKEK(rootWrap Key, wrapped []byte, libraryID [16]byte, generation uint32, rootKeyID [16]byte) (Key, error) {
	return unwrapKey(rootWrap, wrapped, kekAD(libraryID, generation, rootKeyID))
}
