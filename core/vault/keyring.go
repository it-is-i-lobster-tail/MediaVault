package vault

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
)

// Every key the server derives has its label here and nowhere else, so
// that TestLabelsDistinct sees them all: two purposes sharing a label
// would share a key. Each is HKDF-SHA384 with an empty salt.
const (
	labelRootID      = "MV root v1 id"           // 16 bytes from a root key
	labelLibraryWrap = "MV root v1 library-wrap" // wraps library KEKs
	labelAuthCodes   = "MV server v1 auth-codes"
	labelURLSigning  = "MV server v1 url-signing"
	labelSyncCursor  = "MV server v1 sync-cursor"
	labelTicketCore  = "MV server v1 ticket-core"
	labelTicketEdge  = "MV server v1 ticket-edge" // || 0x00 || lp(edge id)
	rootKeyIDSize    = 16
)

// Keyring holds the keys of a key file: the wrapping key and id of each
// root key, the first current, and the server secret the sub-keys come
// from. Like Key, it prints as "[redacted]" in every format, as a value
// or a pointer; the keys sit behind a pointer so that even fmt's
// fallback for a bad verb on an unexported field prints only an address.
type Keyring struct {
	m *keyMaterial
}

type keyMaterial struct {
	roots  []rootKey
	server Key
}

type rootKey struct {
	id   [rootKeyIDSize]byte
	wrap Key
}

// ErrUnknownRoot is returned for a wrap made under a root key the key
// file no longer holds.
var ErrUnknownRoot = errors.New("vault: no root key with this id in the key file")

func derive(secret Key, info []byte, n int) ([]byte, error) {
	b, err := hkdf.Key(sha512.New384, secret.b[:], nil, string(info), n)
	if err != nil {
		return nil, fmt.Errorf("vault: derive: %w", err)
	}
	return b, nil
}

func deriveKey(secret Key, info []byte) (Key, error) {
	b, err := derive(secret, info, KeySize)
	if err != nil {
		return Key{}, err
	}
	defer clear(b)
	return KeyFromBytes(b)
}

func newKeyring(roots [][KeySize]byte, server [KeySize]byte) (*Keyring, error) {
	kr := &Keyring{&keyMaterial{server: Key{b: server}}}
	for _, r := range roots {
		rk := Key{b: r}
		id, err := derive(rk, []byte(labelRootID), rootKeyIDSize)
		if err != nil {
			return nil, err
		}
		wrap, err := deriveKey(rk, []byte(labelLibraryWrap))
		rk.Zero()
		if err != nil {
			return nil, err
		}
		var e rootKey
		copy(e.id[:], id)
		e.wrap = wrap
		if kr.HasRoot(e.id) {
			return nil, keyFileErr(0, "the same root key twice")
		}
		kr.m.roots = append(kr.m.roots, e)
	}
	return kr, nil
}

// RootKeyID is the current root key's id: stored beside every wrap made
// under it and bound into the wrap's associated data.
func (k *Keyring) RootKeyID() [16]byte { return k.m.roots[0].id }

// HasRoot reports whether the key file holds the root key with this id.
func (k *Keyring) HasRoot(id [16]byte) bool {
	for _, r := range k.m.roots {
		if r.id == id {
			return true
		}
	}
	return false
}

// WrapLibraryKey wraps a library's KEK of a generation under the current
// root key and returns the wrap and that root key's id, which the caller
// stores with it.
func (k *Keyring) WrapLibraryKey(kek Key, libraryID [16]byte, generation uint32) ([WrappedKeySize]byte, [16]byte, error) {
	r := k.m.roots[0]
	w, err := WrapKEK(r.wrap, kek, libraryID, generation, r.id)
	return w, r.id, err
}

// UnwrapLibraryKey opens a library KEK wrapped under the root key
// rootKeyID, current or older: ErrUnknownRoot when the key file no longer
// holds it, ErrAuth when the wrap does not open.
func (k *Keyring) UnwrapLibraryKey(wrapped []byte, libraryID [16]byte, generation uint32, rootKeyID [16]byte) (Key, error) {
	for _, r := range k.m.roots {
		if r.id == rootKeyID {
			return UnwrapKEK(r.wrap, wrapped, libraryID, generation, rootKeyID)
		}
	}
	return Key{}, fmt.Errorf("%w: %s", ErrUnknownRoot, hex.EncodeToString(rootKeyID[:]))
}

// AuthCodeKey is the HMAC key for email and pairing codes.
func (k *Keyring) AuthCodeKey() (Key, error) { return deriveKey(k.m.server, []byte(labelAuthCodes)) }

// URLSigningKey signs play and download URLs.
func (k *Keyring) URLSigningKey() (Key, error) { return deriveKey(k.m.server, []byte(labelURLSigning)) }

// SyncCursorKey authenticates sync cursors.
func (k *Keyring) SyncCursorKey() (Key, error) { return deriveKey(k.m.server, []byte(labelSyncCursor)) }

// CoreTicketKey is the core's own ticket key.
func (k *Keyring) CoreTicketKey() (Key, error) { return deriveKey(k.m.server, []byte(labelTicketCore)) }

// EdgeTicketKey is the ticket key of one edge, by its id (1 to 255
// printable ASCII bytes, a UUID in its canonical form).
func (k *Keyring) EdgeTicketKey(edgeID string) (Key, error) {
	info, err := edgeTicketInfo(edgeID)
	if err != nil {
		return Key{}, err
	}
	return deriveKey(k.m.server, info)
}

func edgeTicketInfo(edgeID string) ([]byte, error) {
	if !validLabel(edgeID) {
		return nil, errors.New("vault: an edge id is 1..255 printable ASCII bytes")
	}
	info := append([]byte(labelTicketEdge), 0)
	return appendLP(info, edgeID), nil
}

// String returns "[redacted]".
func (Keyring) String() string { return "[redacted]" }

// GoString returns "[redacted]".
func (Keyring) GoString() string { return "[redacted]" }

// Format writes "[redacted]" for every verb.
func (Keyring) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, "[redacted]") }

// HMAC returns an HMAC under the key with the given hash, so code outside
// this package can MAC with a derived key without holding its bytes.
func (k Key) HMAC(h func() hash.Hash) hash.Hash { return hmac.New(h, k.b[:]) }
