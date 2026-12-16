package ctl

import (
	"encoding/binary"
	"testing"
)

func testBox(typ string, body ...[]byte) []byte {
	n := 8
	for _, b := range body {
		n += len(b)
	}
	out := binary.BigEndian.AppendUint32(nil, uint32(n))
	out = append(out, typ...)
	for _, b := range body {
		out = append(out, b...)
	}
	return out
}

// hvcInit is an init segment whose hvc1 entry has an hvcC of profile,
// compatibility flags (as stored), level and first constraint byte.
func hvcInit(entry string, profile byte, compat uint32, level byte) []byte {
	hvcC := []byte{1, profile}
	hvcC = binary.BigEndian.AppendUint32(hvcC, compat)
	hvcC = append(hvcC, 0x90, 0, 0, 0, 0, 0, level)
	sample := testBox(entry, make([]byte, 78), testBox("hvcC", hvcC))
	stsd := testBox("stsd", []byte{0, 0, 0, 0, 0, 0, 0, 1}, sample)
	return testBox("moov", testBox("trak", testBox("mdia", testBox("minf", testBox("stbl", stsd)))))
}

func TestHvcCCodecs(t *testing.T) {
	// Main 10 (profile 2, compatibility flag 2: 0x20000000 as stored),
	// level 5.1; Main (profile 1, flags 1 and 2: 0x60000000), level 3.1.
	for _, c := range []struct {
		profile byte
		compat  uint32
		level   byte
		want    string
	}{
		{2, 0x2000_0000, 153, "hvc1.2.4.L153.90"},
		{1, 0x6000_0000, 93, "hvc1.1.6.L93.90"},
		{1 | 0x20, 0x6000_0000, 120, "hvc1.1.6.H120.90"},
	} {
		got, err := hvcCCodecs(hvcInit("hvc1", c.profile, c.compat, c.level))
		if err != nil || got != c.want {
			t.Errorf("%+v: %q %v", c, got, err)
		}
	}
	for _, bad := range [][]byte{nil, hvcInit("hev1", 1, 0, 93), hvcInit("hvc1", 1, 0, 93)[:60]} {
		if _, err := hvcCCodecs(bad); err == nil {
			t.Errorf("%x: no error", bad)
		}
	}
}
