package mediaworker

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestCanonicalFLACInit(t *testing.T) {
	// A dfLa box as ffmpeg writes it into the second file of a run, inside
	// a little padding, and the same box from a run's first file.
	later := mustHex(t, "00000032"+"64664c61"+"00000000"+"80000022"+
		"12001200"+"0050e4"+"007925"+"17700f70000bb800"+"38788f9fd9c216dc00c55f1ab6aef20b")
	first := mustHex(t, "00000032"+"64664c61"+"00000000"+"80000022"+
		"12001200"+"000000"+"000000"+"17700f7000000000"+"00000000000000000000000000000000")
	pad := []byte("....moov....stsd....")
	in := append(append(append([]byte{}, pad...), later...), pad...)
	if !canonicalFLACInit(in) {
		t.Fatal("dfLa not found")
	}
	want := append(append(append([]byte{}, pad...), first...), pad...)
	if !bytes.Equal(in, want) {
		t.Fatalf("got  %x\nwant %x", in, want)
	}
	// Sample rate, channels and bit depth survive.
	if !bytes.Contains(in, mustHex(t, "17700f70")) {
		t.Fatal("format fields changed")
	}
	// No box, a truncated box, and a box whose first block is not
	// STREAMINFO are left alone.
	for _, b := range [][]byte{
		[]byte("ftyp....moov"),
		later[:20],
		func() []byte { b := bytes.Clone(later); b[12] = 0x81; return b }(),
	} {
		c := bytes.Clone(b)
		if canonicalFLACInit(c) || !bytes.Equal(c, b) {
			t.Fatalf("changed %x", b)
		}
	}
}

func mustHex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
