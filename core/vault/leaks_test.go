package vault

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"
)

// TestLeaksIgnoresAddresses pins the detector against %b of a pointer:
// base-2 strings that hold two adjacent key bytes (16 bits) by chance but
// never four. Fixed values, so the test needs no luck.
func TestLeaksIgnoresAddresses(t *testing.T) {
	kek := testKey(0xd0)
	k := kek.raw()[:]
	addrs := []string{
		"1000001000111100110111011101111000001111011000", // the failure seen on main, cut at 46 bits
		fmt.Sprintf("%b", uint64(0x208f377783d8)),
		fmt.Sprintf("%b", uint64(0x7d0d1_00000000)|0x1234),
		fmt.Sprintf("%b", uint64(0x2d2d3_1234567)<<4|0x5),
		fmt.Sprintf("%b", uint64(0x5fe0e1_abcdef)<<2|0x1),
		fmt.Sprintf("%b", uint64(0x7ffd0d1d2_f0)>>1),
		// %x, %X and %v of a pointer: six hex digits of three key bytes, no fourth.
		"0xc0d0d1d2ab", "0X7F00D0D1D2AB", "0x7f1ed1d2d3ab",
	}
	for _, a := range addrs {
		if leaks(a, k) {
			t.Errorf("leaks matched an address: %s", a)
		}
	}
	// The values must really hold a 16-bit window of adjacent key bytes,
	// or the test proves nothing.
	held := 0
	for _, a := range addrs[:len(addrs)-3] {
		for i := 0; i+2 <= len(k); i++ {
			if strings.Contains(a, fmt.Sprintf("%08b%08b", k[i], k[i+1])) {
				held++
				break
			}
		}
	}
	if held < 3 {
		t.Errorf("only %d of the address strings hold two adjacent key bytes", held)
	}
}

type leaky struct{ b [32]byte }

type leakyWords struct{ w [4]uint64 }

// TestLeaksFindsRealLeaks proves the detector still sees key bytes printed
// the ways fmt can print them. It does not see two forms, and the table
// below skips them rather than pretend:
//   - %q of bytes: the whole run is quoted once, so a window in the middle
//     has no opening quote for the %q needle to match;
//   - uint64 words under %v, %+v, %d, %o and %q: a word prints as one
//     number, so no byte boundary shows.
func TestLeaksFindsRealLeaks(t *testing.T) {
	key := testKey(0xa0)
	k := key.raw()[:]
	var l leaky
	copy(l.b[:], k)
	var w leakyWords
	for i := range w.w {
		w.w[i] = binary.BigEndian.Uint64(k[i*8:])
	}
	verbs := []string{"%v", "%+v", "%#v", "%d", "%x", "%X", "% x", "%o", "%b", "%s", "%q"}
	for _, c := range []struct {
		name  string
		v     any
		verbs map[string]bool // verbs the detector must catch for this shape
	}{
		{"struct", l, nil}, {"struct ptr", &l, nil}, {"slice", l.b[:], nil}, {"array", l.b, nil},
		// A word prints as one number, so only the hex verbs show byte windows.
		{"words", w, map[string]bool{"%x": true, "%X": true}},
	} {
		for _, vb := range verbs {
			out := fmt.Sprintf(vb, c.v)
			if strings.Contains(out, "%!") {
				continue // fmt refused the verb
			}
			// %q quotes each run on its own, so an escape-printed window has
			// no opening quote the detector's %q form could match.
			required := vb != "%q" && (c.verbs == nil || c.verbs[vb])
			if got := leaks(out, k); required && !got {
				t.Errorf("real leak missed: %s %s: %.120q", c.name, vb, out)
			} else if !got {
				t.Logf("not detected: %s %s", c.name, vb)
			}
		}
	}
}
