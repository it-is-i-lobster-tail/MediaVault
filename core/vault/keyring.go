package vault

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha512"
	"encoding/base64"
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
	labelRootID             = "MV root v1 id"           // 16 bytes from a root key
	labelLibraryWrap        = "MV root v1 library-wrap" // wraps library KEKs
	labelAuthCodes          = "MV server v1 auth-codes"
	labelURLSigning         = "MV server v1 url-signing"
	labelSyncCursor         = "MV server v1 sync-cursor"
	labelTicketCore         = "MV server v1 ticket-core"
	labelTicketCoreAudience = "MV server v1 ticket-core-audience"
	labelTicketEdge         = "MV server v1 ticket-edge" // || 0x00 || lp(edge id)
	rootKeyIDSize           = 16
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
	if !secret.valid() {
		return nil, errNoKey
	}
	b, err := hkdf.Key(sha512.New384, secret.raw()[:], nil, string(info), n)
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

// newKeyring keeps server and what it derives from each root key; it does
// not keep the root keys.
func newKeyring(roots []Key, server Key) (*Keyring, error) {
	kr := &Keyring{&keyMaterial{server: server}}
	for _, rk := range roots {
		id, err := derive(rk, []byte(labelRootID), rootKeyIDSize)
		if err != nil {
			return nil, err
		}
		wrap, err := deriveKey(rk, []byte(labelLibraryWrap))
		if err != nil {
			return nil, err
		}
		e := rootKey{id: [rootKeyIDSize]byte(id), wrap: wrap}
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

// A ticket carries two MACs. One is always under CoreTicketKey, which
// never leaves the core. The other is under the audience's key: an edge's
// EdgeTicketKey, which that edge holds, or, for a ticket the core itself
// serves, CoreAudienceTicketKey, a second core-only key under its own
// label so that the two MACs of a core ticket are never under one key.

// CoreTicketKey is the key of the core-only MAC that every ticket has.
func (k *Keyring) CoreTicketKey() (Key, error) { return deriveKey(k.m.server, []byte(labelTicketCore)) }

// CoreAudienceTicketKey is the key of a core-audience ticket's other MAC,
// the one an edge-audience ticket has under EdgeTicketKey. Core only.
func (k *Keyring) CoreAudienceTicketKey() (Key, error) {
	return deriveKey(k.m.server, []byte(labelTicketCoreAudience))
}

// EdgeTicketKey is the key of an edge-audience ticket's audience MAC,
// shared with that edge, by its id (1 to 255 printable ASCII bytes, a
// UUID in its canonical form).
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

// WriteBase64URL writes the key's bytes to w as unpadded base64url: the
// one way a key's bytes leave the package, for the answer that hands an
// edge its ticket key at enrolment and the edge's own state file. Only w
// sees them; nothing returned holds them.
func (k Key) WriteBase64URL(w io.Writer) error {
	if !k.valid() {
		return errNoKey
	}
	enc := base64.NewEncoder(base64.RawURLEncoding, w)
	if _, err := enc.Write(k.raw()[:]); err != nil {
		return fmt.Errorf("vault: write key: %w", err)
	}
	if err := enc.Close(); err != nil {
		return fmt.Errorf("vault: write key: %w", err)
	}
	return nil
}

// MAC returns the HMAC of msg under the key with the given hash. Only
// the tag leaves the package: an hmac hash.Hash holds the key's pads,
// which fmt prints and the key follows from. An unset or zeroed key is an
// error and no tag.
func (k Key) MAC(h func() hash.Hash, msg []byte) ([]byte, error) {
	if !k.valid() {
		return nil, errNoKey
	}
	m := hmac.New(h, k.raw()[:])
	m.Write(msg)
	return m.Sum(nil), nil
}
