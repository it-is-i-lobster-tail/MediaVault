package edge

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// edgeVerifier is how a caller holds the edge's ticket key next to its
// id: the key in an unexported field, the shape that printed edge.Key's
// bytes under %d, %b, %o and %p before vault.Key took its place.
type edgeVerifier struct {
	id  string
	key vault.Key
}

// coreKeys is how the core holds its three ticket keys.
type coreKeys struct {
	core, coreSecond vault.Key
	edges            map[string]vault.Key
}

// printKeys are the keys of the print checks, with themselves as the
// needles. Every byte is 0xa0 or above, so no window is ASCII (a pointer
// printed with %X spells "ABCD", which a key of 0x41.. bytes holds raw),
// and every 4-byte window's hex has a letter in it, so no decimal number
// spells it. The vector keys (0x10.., 0x40.., 0x70..) are fixed by the
// vector files and are not fit to be needles.
func printKeys() (map[string]vault.Key, [][]byte) {
	keys := map[string]vault.Key{}
	var needles [][]byte
	for _, c := range []struct {
		name string
		seed byte
	}{{"edge", 0xa0}, {"other_edge", 0xb0}, {"core", 0xc0}, {"core_second", 0xd0}} {
		k, h := testKey(c.seed)
		b, _ := hex.DecodeString(h)
		keys[c.name], needles = k, append(needles, b)
	}
	return keys, needles
}

// TestKeysNeverPrinted: every key the package takes, and every value
// that holds one, prints none of its bytes in any verb or shape
// (secrettest.NeverPrinted), nor do the errors and contents the encoders
// and verifiers return under those keys.
func TestKeysNeverPrinted(t *testing.T) {
	keys, needles := printKeys()
	for name, k := range keys {
		secrettest.NeverPrinted(t, "key "+name, k, needles...)
	}
	secrettest.NeverPrinted(t, "key map", keys, needles...)
	secrettest.NeverPrinted(t, "edge verifier", edgeVerifier{id: vecEdgeID, key: keys["edge"]}, needles...)
	secrettest.NeverPrinted(t, "core keys", coreKeys{core: keys["core"], coreSecond: keys["core_second"],
		edges: map[string]vault.Key{vecEdgeID: keys["edge"], vecOtherEdgeID: keys["other_edge"]}}, needles...)

	now := time.UnixMilli(vecNowMS)
	tk := Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: vecEdgeID, Expires: vecNowMS + 1000}
	s, err := EncodeTicket(tk, keys["edge"], keys["core"], now)
	if err != nil {
		t.Fatal(err)
	}
	got, err := VerifyCore(s, keys["edge"], keys["core"], vecEdgeID, 0, now)
	secrettest.NeverPrinted(t, "verified ticket", got, needles...)
	_, errBad := VerifyEdge(s, keys["other_edge"], vecEdgeID, 0, now)
	_, errZero := EncodeTicket(tk, vault.Key{}, keys["core"], now)
	p, _ := VerifyPass(s, keys["edge"], vecEdgeID, Video, 0, now)
	secrettest.NeverPrinted(t, "pass", p, needles...)
	for name, e := range map[string]error{"verify": err, "wrong key": errBad, "zero key": errZero} {
		if e != nil {
			secrettest.NeverPrinted(t, "error "+name, e, needles...)
		}
	}
}

// TestUnsetKeysAreRefused: the zero vault.Key makes no ticket or pass and
// verifies none.
func TestUnsetKeysAreRefused(t *testing.T) {
	keys, _ := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	tk := Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: vecEdgeID, Expires: vecNowMS + 1000}
	s, err := EncodeTicket(tk, keys["edge"], keys["core"], now)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := EncodeTicket(tk, keys["edge"], vault.Key{}, now); err == nil {
		t.Error("ticket made with no core key")
	}
	if _, err := VerifyEdge(s, vault.Key{}, vecEdgeID, 0, now); err != ErrInvalid {
		t.Error("ticket verified with no edge key")
	}
	if _, err := VerifyCore(s, keys["edge"], vault.Key{}, vecEdgeID, 0, now); err != ErrInvalid {
		t.Error("ticket verified with no core key")
	}
	if _, err := EncodePass(Pass{Service: Video, Session: vecSession, Expires: vecNowMS + 1000}, vault.Key{}, vecEdgeID, now); err == nil {
		t.Error("pass made with no key")
	}
}
