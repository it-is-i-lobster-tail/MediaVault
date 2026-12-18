package edge

import (
	"encoding/hex"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// deadKeys are the keys no function may work with: unset, and one whose
// bytes were wiped (Zero clears the shared slot, so copies die too).
func deadKeys(t *testing.T) map[string]vault.Key {
	t.Helper()
	k, _ := testKey(0x33)
	copyOf := k
	k.Zero()
	return map[string]vault.Key{"unset": {}, "wiped": k, "copy of wiped": copyOf}
}

// TestDeadKeysInEveryPosition: each key position of all five functions,
// on its own, with a dead key: encode gives a plain error, verify gives
// ErrInvalid, nothing is made or accepted.
func TestDeadKeysInEveryPosition(t *testing.T) {
	keys, _ := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	tk := Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: vecEdgeID, Expires: vecNowMS + 1000}
	good, err := EncodeTicket(tk, keys["edge"], keys["core"], now)
	if err != nil {
		t.Fatal(err)
	}
	pass := Pass{Service: Video, Session: vecSession, Expires: vecNowMS + 1000}
	goodPass, err := EncodePass(pass, keys["edge"], vecEdgeID, now)
	if err != nil {
		t.Fatal(err)
	}
	for name, dead := range deadKeys(t) {
		if s, err := EncodeTicket(tk, dead, keys["core"], now); err == nil || s != "" || err == ErrInvalid {
			t.Errorf("%s: EncodeTicket edge key: %q %v", name, s, err)
		}
		if s, err := EncodeTicket(tk, keys["edge"], dead, now); err == nil || s != "" || err == ErrInvalid {
			t.Errorf("%s: EncodeTicket core key: %q %v", name, s, err)
		}
		if s, err := EncodePass(pass, dead, vecEdgeID, now); err == nil || s != "" || err == ErrInvalid {
			t.Errorf("%s: EncodePass: %q %v", name, s, err)
		}
		if got, err := VerifyEdge(good, dead, vecEdgeID, 0, now); err != ErrInvalid || got != (Ticket{}) {
			t.Errorf("%s: VerifyEdge: %+v %v", name, got, err)
		}
		if got, err := VerifyCore(good, dead, keys["core"], vecEdgeID, 0, now); err != ErrInvalid || got != (Ticket{}) {
			t.Errorf("%s: VerifyCore edge key: %+v %v", name, got, err)
		}
		if got, err := VerifyCore(good, keys["edge"], dead, vecEdgeID, 0, now); err != ErrInvalid || got != (Ticket{}) {
			t.Errorf("%s: VerifyCore core key: %+v %v", name, got, err)
		}
		// core-audience ticket, its second key dead
		if got, err := VerifyCore(good, dead, dead, "", 0, now); err != ErrInvalid || got != (Ticket{}) {
			t.Errorf("%s: VerifyCore both dead: %+v %v", name, got, err)
		}
		if got, err := VerifyPass(goodPass, dead, vecEdgeID, Video, 0, now); err != ErrInvalid || len(got.Scope.Libraries) != 0 || got.Session != "" {
			t.Errorf("%s: VerifyPass: %+v %v", name, got, err)
		}
	}
	// the live keys still work after the dead ones were used
	if _, err := VerifyCore(good, keys["edge"], keys["core"], vecEdgeID, 0, now); err != nil {
		t.Error(err)
	}
	if _, err := VerifyPass(goodPass, keys["edge"], vecEdgeID, Video, 0, now); err != nil {
		t.Error(err)
	}
}

// TestFailureCausesGiveOneError: a ticket that fails only its MAC, only its
// audience, only its expiry or only its revision gets the identical error
// value and the zero result; likewise a pass.
func TestFailureCausesGiveOneError(t *testing.T) {
	keys, _ := vectorKeys()
	now := time.UnixMilli(vecNowMS)
	mk := func(edge string, exp int64, rev uint64, ek vault.Key) string {
		s, err := EncodeTicket(Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: edge, Expires: exp, AccessRevision: rev}, ek, keys["core"], time.UnixMilli(min(exp-1, vecNowMS)))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	for name, s := range map[string]string{
		"mac":      mk(vecEdgeID, vecNowMS+1000, 5, keys["other_edge"]),
		"audience": mk("", vecNowMS+1000, 5, keys["edge"]),
		"expiry":   mk(vecEdgeID, vecNowMS-1, 5, keys["edge"]),
		"revision": mk(vecEdgeID, vecNowMS+1000, 4, keys["edge"]),
		"garbage":  "x",
	} {
		got, err := VerifyEdge(s, keys["edge"], vecEdgeID, 5, now)
		if err != ErrInvalid || got != (Ticket{}) {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}

// TestRealPassAndErrorsNeverPrint: a pass made by EncodePass and read by
// VerifyPass (its libraries, titles and session), the pass errors under a
// wrong key and a dead key, with every key as a needle.
func TestRealPassAndErrorsNeverPrint(t *testing.T) {
	keys, hexes := vectorKeys()
	var needles [][]byte
	for _, h := range hexes {
		b, _ := hex.DecodeString(h)
		needles = append(needles, b)
	}
	now := time.UnixMilli(vecNowMS)
	in := Pass{Service: Video, Session: vecSession, Expires: vecNowMS + 1000,
		Scope: Scope{Libraries: []string{vecBlob}, Titles: []string{vecSession}}}
	s, err := EncodePass(in, keys["edge"], vecEdgeID, now)
	if err != nil {
		t.Fatal(err)
	}
	p, err := VerifyPass(s, keys["edge"], vecEdgeID, Video, 0, now)
	if err != nil || len(p.Scope.Libraries) != 1 || len(p.Scope.Titles) != 1 {
		t.Fatalf("real pass: %+v %v", p, err)
	}
	secrettest.NeverPrinted(t, "real pass", p, needles...)
	secrettest.NeverPrinted(t, "pass string", s, needles...)
	_, errWrong := VerifyPass(s, keys["other_edge"], vecEdgeID, Video, 0, now)
	_, errZero := VerifyPass(s, vault.Key{}, vecEdgeID, Video, 0, now)
	_, errEnc := EncodePass(in, vault.Key{}, vecEdgeID, now)
	for name, e := range map[string]error{"wrong key": errWrong, "zero key": errZero, "encode zero": errEnc} {
		if e == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		secrettest.NeverPrinted(t, "pass error "+name, e, needles...)
	}
	// pointers, slices and structs holding pointers to keys: the shapes
	// secrettest.NeverPrinted walks for any T, so one call per key type.
	k := keys["edge"]
	secrettest.NeverPrinted(t, "*vault.Key", &k, needles...)
	secrettest.NeverPrinted(t, "[]vault.Key", []vault.Key{keys["edge"], keys["core"]}, needles...)
	secrettest.NeverPrinted(t, "struct with *Key", struct {
		K *vault.Key
		k *vault.Key
	}{&k, &k}, needles...)
}
