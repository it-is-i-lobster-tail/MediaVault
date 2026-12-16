package library

import "testing"

func TestEncodeTimesRoundTrip(t *testing.T) {
	times := []int64{0, 1, 2002, 2003, 1 << 33}
	got, err := decodeTimes(encodeTimes(times))
	if err != nil || len(got) != len(times) {
		t.Fatalf("%v %v", got, err)
	}
	for i := range times {
		if got[i] != times[i] {
			t.Fatalf("%v != %v", got, times)
		}
	}
	for _, bad := range [][]byte{nil, {0x80}, {0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01}} {
		if _, err := decodeTimes(bad); err == nil {
			t.Errorf("decodeTimes(%x) accepted", bad)
		}
	}
}
