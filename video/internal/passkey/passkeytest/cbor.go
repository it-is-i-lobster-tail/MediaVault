package passkeytest

// cborEnc writes the few CBOR items (RFC 8949) an attestation object and a
// COSE key need: integers, byte strings, text strings and map headers.
type cborEnc struct{ b []byte }

func (e *cborEnc) head(major byte, n uint64) {
	m := major << 5
	switch {
	case n < 24:
		e.b = append(e.b, m|byte(n))
	case n <= 0xff:
		e.b = append(e.b, m|24, byte(n))
	case n <= 0xffff:
		e.b = append(e.b, m|25, byte(n>>8), byte(n))
	case n <= 0xffffffff:
		e.b = append(e.b, m|26, byte(n>>24), byte(n>>16), byte(n>>8), byte(n))
	default:
		e.b = append(e.b, m|27)
		for i := 7; i >= 0; i-- {
			e.b = append(e.b, byte(n>>(8*i)))
		}
	}
}

func (e *cborEnc) int(v int64) {
	if v >= 0 {
		e.head(0, uint64(v))
		return
	}
	e.head(1, uint64(-1-v))
}

func (e *cborEnc) bytes(b []byte) {
	e.head(2, uint64(len(b)))
	e.b = append(e.b, b...)
}

func (e *cborEnc) text(s string) {
	e.head(3, uint64(len(s)))
	e.b = append(e.b, s...)
}

func (e *cborEnc) mapHeader(n int) { e.head(5, uint64(n)) }
