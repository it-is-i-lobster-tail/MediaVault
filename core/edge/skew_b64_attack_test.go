package edge

import (
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/vault"
)

// TestClockSkewSide: the allowance applies only to an expiry far in the
// future (a verifier whose clock is behind the core's); an expiry already
// past, even by 1 ms, never gains life from it.
func TestClockSkewSide(t *testing.T) {
	keys, _ := vectorKeys()
	verifierNow := time.UnixMilli(vecNowMS)
	skew := int64(MaxClockSkew / time.Millisecond)
	mk := func(exp int64, aud string) string {
		// minted by a core whose clock is exactly the skew ahead
		coreNow := verifierNow.Add(MaxClockSkew)
		if exp <= coreNow.UnixMilli() {
			coreNow = time.UnixMilli(exp - 1) // a core minting an already-late ticket
		}
		ek := keys["edge"]
		if aud == "" {
			ek = keys["core_second"]
		}
		s, err := EncodeTicket(Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: aud, Expires: exp}, ek, keys["core"], coreNow)
		if err != nil {
			t.Fatalf("exp %d: %v", exp, err)
		}
		return s
	}
	life := int64(MaxTicketLife / time.Millisecond)
	for _, aud := range []string{vecEdgeID, ""} {
		check := func(s string) error {
			if aud != "" {
				if _, err := VerifyEdge(s, keys["edge"], aud, 0, verifierNow); err != nil {
					return err
				}
			}
			_, err := VerifyCore(s, map[bool]vault.Key{true: keys["edge"], false: keys["core_second"]}[aud != ""], keys["core"], aud, 0, verifierNow)
			return err
		}
		// life+skew from the verifier's clock: accepted
		if err := check(mk(vecNowMS+life+skew, aud)); err != nil {
			t.Errorf("aud %q: life+skew refused", aud)
		}
		// one ms more is refused (mint by a core 1 ms further ahead)
		s, err := EncodeTicket(Ticket{Service: Video, Blob: vecBlob, Session: vecSession, Edge: aud, Expires: vecNowMS + life + skew + 1},
			map[bool]vault.Key{true: keys["edge"], false: keys["core_second"]}[aud != ""], keys["core"], verifierNow.Add(MaxClockSkew+time.Millisecond))
		if err != nil {
			t.Fatal(err)
		}
		if check(s) == nil {
			t.Errorf("aud %q: life+skew+1ms accepted", aud)
		}
		// the past gets no allowance
		for _, d := range []int64{0, -1, -skew, -skew + 1, -skew - 1} {
			if check(mk(vecNowMS+d, aud)) == nil && d <= 0 {
				t.Errorf("aud %q: expiry now%+d accepted", aud, d)
			}
		}
		if check(mk(vecNowMS+1, aud)) != nil {
			t.Errorf("aud %q: expiry now+1 refused", aud)
		}
	}
	// passes
	k := keys["edge"]
	pl := int64(PassLife / time.Millisecond)
	mkp := func(exp int64, ahead time.Duration) string {
		mintNow := verifierNow.Add(ahead)
		if exp <= mintNow.UnixMilli() {
			mintNow = time.UnixMilli(exp - 1)
		}
		s, err := EncodePass(Pass{Service: Video, Session: vecSession, Expires: exp}, k, vecEdgeID, mintNow)
		if err != nil {
			t.Fatalf("pass exp %d: %v", exp, err)
		}
		return s
	}
	ok := func(s string) bool { _, err := VerifyPass(s, k, vecEdgeID, Video, 0, verifierNow); return err == nil }
	if !ok(mkp(vecNowMS+pl+skew, MaxClockSkew)) {
		t.Error("pass life+skew refused")
	}
	if ok(mkp(vecNowMS+pl+skew+1, MaxClockSkew+time.Millisecond)) {
		t.Error("pass life+skew+1ms accepted")
	}
	for _, d := range []int64{0, -1, -skew} {
		if ok(mkp(vecNowMS+d, MaxClockSkew)) {
			t.Errorf("pass expiry now%+d accepted", d)
		}
	}
}

// TestB64Canonical: every accepted ticket or pass is the one encoding of its
// bytes: no byte outside the alphabet, padding, length change or other
// spelling of the last character verifies (the edge-only check ignores the
// core MAC, characters 88 on, which only the core can check).
func TestB64Canonical(t *testing.T) {
	c, keys := loadIndep(t)
	const alpha = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	var tk, ps string
	for _, v := range c.Tickets {
		if v.Name == "base edge" {
			tk = v.Ticket
		}
	}
	for _, v := range c.Passes {
		if v.Name == "base" {
			ps = v.Pass
		}
	}
	now := time.UnixMilli(vecNowMS)
	vt := func(s string) bool { _, err := VerifyEdge(s, keys["edgeA"], c.EdgeA, 42, now); return err == nil }
	vc := func(s string) bool {
		_, err := VerifyCore(s, keys["edgeA"], keys["core"], c.EdgeA, 42, now)
		return err == nil
	}
	vp := func(s string) bool {
		_, err := VerifyPass(s, keys["edgeA"], c.EdgeA, Video, 42, now)
		return err == nil
	}
	if !vt(tk) || !vc(tk) || !vp(ps) {
		t.Fatal("base cases invalid")
	}
	bad := []string{"+", "/", "=", " ", "\t", "\n", "\r", "\x00", "é", "\xff", "%", ".", "~", "\u200b", "\ufeff"}
	for _, in := range []struct {
		s        string
		ok       func(string) bool
		edgeOnly bool
	}{{tk, vt, true}, {tk, vc, false}, {ps, vp, false}} {
		s := in.s
		for i := 0; i < len(s); i++ {
			for _, b := range bad {
				if in.ok(s[:i]+b+s[i+1:]) || in.ok(s[:i]+b+s[i:]) {
					t.Fatalf("accepted %q at %d", b, i)
				}
			}
			if i == len(s)-1 || i == len(s)-2 { // trailing-bit characters and the char before
				for j := 0; j < len(alpha); j++ {
					v := s[:i] + string(alpha[j]) + s[i+1:]
					// the edge cannot check the core MAC (characters 88 on)
					if v != s && in.ok(v) && !(i >= 88 && in.edgeOnly) {
						t.Fatalf("a different spelling of the last character verified: %q", v)
					}
				}
			}
		}
		for n := 0; n <= len(s)+8; n++ {
			if n == len(s) {
				continue
			}
			v := s[:min(n, len(s))] + strings.Repeat("A", max(0, n-len(s)))
			if in.ok(v) {
				t.Fatalf("length %d accepted", n)
			}
		}
		if in.ok(s+"=") || in.ok(s+"==") || in.ok(strings.TrimRight(s, "=")+"\x00") {
			t.Fatal("padding or NUL accepted")
		}
	}
}

// TestNoValueEchoedInProblems: no Problem repeats a value from the document,
// whatever field it sits in.
func TestNoValueEchoedInProblems(t *testing.T) {
	const secret = "S3CR3T-TITLE-VALUE"
	docs := []string{
		`{"revision":"` + secret + `","services":{"video":{"mode":"` + secret + `"}},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`,
		`{"revision":1,"services":{},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[{"id":"` + secret + `","service":"` + secret + `","scope":"` + secret + `","ref_id":"` + secret + `","tier":"` + secret + `","objects":"` + secret + `"}],"purge_seq":0}`,
		`{"revision":1,"services":{"video":{"mode":"serve","on_miss":"` + secret + `","search":"` + secret + `","index":"` + secret + `","upload":"` + secret + `","artwork":"` + secret + `"}},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"purge_seq":0}`,
		`{"revision":1,"services":{"video":{"mode":"serve","index_seq":"` + secret + `"}},"hot":{"max_bytes":0},"cold":{"max_bytes":0},"placements":[],"purge_seq":0} ` + secret,
		`{"revision":99999999999999999999` + secret,
	}
	for _, d := range docs {
		_, err := DecodePolicy([]byte(d))
		if err == nil {
			t.Errorf("accepted %.60s", d)
			continue
		}
		if strings.Contains(err.Error(), secret) {
			t.Errorf("error echoes a value: %v", err)
		}
	}
}
