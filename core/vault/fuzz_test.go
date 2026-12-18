package vault

import (
	"bytes"
	"errors"
	"io"
	"testing"
)

// FuzzReader feeds arbitrary objects, claimed lengths and ranges to the
// reader. It must never panic, and whatever bytes it returns must be the
// plaintext the seeds were sealed from: a byte from a chunk that did not
// authenticate would differ from the pattern.
func FuzzReader(f *testing.F) {
	dek := testKey(30)
	for _, l := range []int64{0, 1, 100, ChunkSize, ChunkSize + 3} {
		var b bytes.Buffer
		w, _ := newWriter(&b, dek, testCtx, testKB, [SaltSize]byte{byte(l)})
		w.Write(pattern(0, l))
		w.Close()
		f.Add(b.Bytes(), l, int64(0), int64(l))
		f.Add(b.Bytes(), l, max(l-1, 0), int64(2))
	}
	f.Fuzz(func(t *testing.T, obj []byte, plen, off, n int64) {
		_, _ = ParseKeyBlock(obj)
		_, _ = PlaintextSize(int64(len(obj)))
		if n < 0 || n > 1<<20 {
			return
		}
		r, err := NewReader(bytes.NewReader(obj), int64(len(obj)), plen, dek, testCtx)
		if err != nil {
			return
		}
		p := make([]byte, n)
		got, err := r.ReadAt(p, off)
		if got < 0 || got > len(p) {
			t.Fatalf("ReadAt returned %d for a %d-byte buffer", got, len(p))
		}
		if err != nil && !errors.Is(err, ErrAuth) && err != io.EOF && off >= 0 {
			t.Fatalf("unexpected error %v", err)
		}
		if got > 0 && !bytes.Equal(p[:got], pattern(off, int64(got))) {
			t.Fatalf("returned %d bytes that are not the sealed plaintext", got)
		}
	})
}
