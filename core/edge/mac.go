package edge

import (
	"crypto/sha512"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// MACSize is the size of every MAC: HMAC-SHA-384 truncated to 128 bits.
const MACSize = 16

// mac is HMAC-SHA-384 under k over label, then the parts, truncated to
// MACSize. The key is a vault.Key, the one key holder (its bytes sit two
// pointers deep, so nothing that prints by reflection reaches them); the
// caller derives it (vault.Keyring's ticket keys on the core, the ticket
// key the edge got at enrolment). ok is false for an unset or zeroed key.
func mac(k vault.Key, label string, parts ...[]byte) (out [MACSize]byte, ok bool) {
	n := len(label)
	for _, p := range parts {
		n += len(p)
	}
	msg := make([]byte, 0, n)
	msg = append(msg, label...)
	for _, p := range parts {
		msg = append(msg, p...)
	}
	tag, err := k.MAC(sha512.New384, msg)
	if err != nil {
		return out, false
	}
	copy(out[:], tag)
	return out, true
}
