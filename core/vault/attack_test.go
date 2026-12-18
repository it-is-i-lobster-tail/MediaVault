package vault

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"runtime"
	"sync"
	"testing"
)

// forged builds an object chunk by chunk from the primitives, so a test
// can seal a chunk the way a buggy or hostile writer would: under another
// window key, with the wrong final flag, at the wrong index. Honest
// sealing is the control: the same helper with the right arguments must
// open, otherwise a failure proves nothing.
type forged struct {
	dek  Key
	ctx  Context
	salt [SaltSize]byte
	obj  []byte
}

func newForged(dek Key, c Context, size int64) *forged {
	f := &forged{dek: dek, ctx: c, obj: make([]byte, size)}
	f.salt = [SaltSize]byte{9, 8, 7}
	copy(f.obj, headerBytes(f.salt))
	copy(f.obj[HeaderSize:], testKB.bytes())
	return f
}

// put seals p as the chunk at position pos (where it is stored), using
// nonce index idx, final flag fin and the key of window win.
func (f *forged) put(t testing.TB, pos, idx int64, fin bool, win int64, p []byte) {
	t.Helper()
	aead, err := windowAEAD(f.dek, f.salt, f.ctx.bytes(), uint64(win))
	if err != nil {
		t.Fatal(err)
	}
	nonce := chunkNonce(idx, fin)
	copy(f.obj[PreambleSize+pos*sealedChunkSize:], aead.Seal(nil, nonce[:], p, nil))
}

func isAuth(err error) bool { return err == ErrAuth } // identity, not errors.Is: one error value

// TestAttackChunkEditsOneError: every structural attack on the chunk
// sequence is refused with ErrAuth itself, and no byte of the chunk that
// failed reaches the caller.
func TestAttackChunkEditsOneError(t *testing.T) {
	dek := testKey(40)
	const l = 2*ChunkSize + 5 // three chunks, the last 5 bytes
	p := pattern(0, l)
	obj := seal(t, dek, testCtx, p, 0)
	chunk := func(b []byte, i int) []byte {
		return b[PreambleSize+i*sealedChunkSize : PreambleSize+(i+1)*sealedChunkSize]
	}
	tail := obj[PreambleSize+2*sealedChunkSize:]
	pre := obj[:PreambleSize]
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	// Control: the forging helper with honest arguments opens.
	h := newForged(dek, testCtx, int64(len(obj)))
	for i := int64(0); i < 3; i++ {
		h.put(t, i, i, i == 2, 0, p[i*ChunkSize:min((i+1)*ChunkSize, l)])
	}
	if got, err := open(h.obj, l, dek, testCtx); err != nil || !bytes.Equal(got, p) {
		t.Fatalf("control object does not open: %v", err)
	}

	type attack struct {
		name string
		obj  []byte
		plen int64
	}
	badFinal := newForged(dek, testCtx, int64(len(obj))) // chunk 1 flagged final
	badFinal.put(t, 0, 0, false, 0, p[:ChunkSize])
	badFinal.put(t, 1, 1, true, 0, p[ChunkSize:2*ChunkSize])
	badFinal.put(t, 2, 2, true, 0, p[2*ChunkSize:])
	noFinal := newForged(dek, testCtx, int64(len(obj))) // last chunk without the flag
	noFinal.put(t, 0, 0, false, 0, p[:ChunkSize])
	noFinal.put(t, 1, 1, false, 0, p[ChunkSize:2*ChunkSize])
	noFinal.put(t, 2, 2, false, 0, p[2*ChunkSize:])
	// An empty final chunk after a full chunk, as a writer that decides
	// finality too late would produce; claimed as the 64 KiB object it
	// pretends to be and as the one with the empty chunk counted.
	emptyFinal := newForged(dek, testCtx, PreambleSize+sealedChunkSize+TagSize)
	emptyFinal.put(t, 0, 0, false, 0, p[:ChunkSize])
	aead, _ := windowAEAD(dek, emptyFinal.salt, testCtx.bytes(), 0)
	n1 := chunkNonce(1, true)
	copy(emptyFinal.obj[PreambleSize+sealedChunkSize:], aead.Seal(nil, n1[:], nil, nil))
	// A fully sealed 4th chunk after the true final one, claimed in full.
	appended := newForged(dek, testCtx, int64(len(obj))+sealedChunkSize)
	copy(appended.obj, obj)
	appended.put(t, 3, 3, true, 0, p[:ChunkSize])

	attacks := []attack{
		{"truncated at a chunk boundary, true length claimed", obj[:PreambleSize+2*sealedChunkSize], l},
		{"truncated at a chunk boundary, length matching", obj[:PreambleSize+2*sealedChunkSize], 2 * ChunkSize},
		{"truncated inside a chunk, length matching", obj[:len(obj)-3], l - 3},
		{"truncated inside a chunk, true length claimed", obj[:len(obj)-3], l},
		{"dropped middle chunk, length matching", cat(pre, chunk(obj, 0), tail), ChunkSize + 5},
		{"dropped first chunk, length matching", cat(pre, chunk(obj, 1), tail), ChunkSize + 5},
		{"dropped middle chunk, true length claimed", cat(pre, chunk(obj, 0), tail), l},
		{"duplicated chunk 0 over chunk 1", cat(pre, chunk(obj, 0), chunk(obj, 0), tail), l},
		{"duplicated chunk, length matching", cat(pre, chunk(obj, 0), chunk(obj, 1), chunk(obj, 1), tail), l + ChunkSize},
		{"chunks 0 and 1 swapped", cat(pre, chunk(obj, 1), chunk(obj, 0), tail), l},
		{"chunks 1 and 2 reordered (size-compatible fails on tag)", cat(pre, chunk(obj, 0), tail, chunk(obj, 1)), l},
		{"chunk appended after the final, true length claimed", appended.obj, l},
		{"chunk appended after the final, length matching", appended.obj, l + ChunkSize},
		{"extended by one byte", append(bytes.Clone(obj), 0), l},
		{"final flag on a non-final chunk", badFinal.obj, l},
		{"missing final flag", noFinal.obj, l},
		{"empty final chunk after a full one, 64 KiB claimed", emptyFinal.obj, ChunkSize},
		{"empty final chunk after a full one, 64 KiB + 1 claimed", emptyFinal.obj, ChunkSize + 1},
		{"stored size one byte short", obj[:len(obj)-1], l},
		{"stored size one byte long", append(bytes.Clone(obj), 7), l},
		{"preamble only", obj[:PreambleSize], l},
		{"header only", obj[:HeaderSize], l},
		{"empty file", nil, l},
	}
	for _, a := range attacks {
		got, err := open(a.obj, a.plen, dek, testCtx)
		if !isAuth(err) {
			t.Errorf("%s: err = %v, want ErrAuth itself", a.name, err)
		}
		if got != nil {
			t.Errorf("%s: returned %d bytes with an error", a.name, len(got))
		}
	}

	// A chunk moved to the same position of another object sealed under
	// the same key, context and plaintext (only the salt differs).
	other := seal(t, dek, testCtx, p, 0)
	for i := 0; i < 3; i++ {
		moved := bytes.Clone(obj)
		if i == 2 { // the last chunk is shorter than a full one
			copy(moved[PreambleSize+2*sealedChunkSize:], other[PreambleSize+2*sealedChunkSize:])
		} else {
			copy(chunk(moved, i), chunk(other, i))
		}
		if _, err := open(moved, l, dek, testCtx); !isAuth(err) {
			t.Errorf("chunk %d from another object: %v", i, err)
		}
	}
}

// TestAttackHeaderEveryBit: a changed bit anywhere in the 48-byte header
// is ErrAuth, from the open or the first read, never a read of wrong bytes.
func TestAttackHeaderEveryBit(t *testing.T) {
	dek := testKey(41)
	const l = ChunkSize + 9
	obj := seal(t, dek, testCtx, pattern(0, l), 0)
	for i := 0; i < HeaderSize; i++ {
		for bit := 0; bit < 8; bit++ {
			bad := bytes.Clone(obj)
			bad[i] ^= 1 << bit
			if _, err := open(bad, l, dek, testCtx); !isAuth(err) {
				t.Fatalf("header byte %d bit %d: %v", i, bit, err)
			}
		}
	}
}

// TestAttackEveryTagBit: a flipped bit in any byte of any chunk's tag is
// ErrAuth, and the chunks before it still read.
func TestAttackEveryTagBit(t *testing.T) {
	dek := testKey(42)
	const l = 2*ChunkSize + 11
	p := pattern(0, l)
	obj := seal(t, dek, testCtx, p, 0)
	for c := int64(0); c < 3; c++ {
		end := PreambleSize + (c+1)*sealedChunkSize
		if c == 2 {
			end = int64(len(obj))
		}
		for b := end - TagSize; b < end; b++ {
			for bit := 0; bit < 8; bit++ {
				bad := bytes.Clone(obj)
				bad[b] ^= 1 << bit
				r, err := NewReader(bytes.NewReader(bad), int64(len(bad)), l, dek, testCtx)
				if err != nil {
					t.Fatal(err)
				}
				buf := make([]byte, l)
				n, err := r.ReadAt(buf, 0)
				if !isAuth(err) || int64(n) != c*ChunkSize || !bytes.Equal(buf[:n], p[:n]) {
					t.Fatalf("chunk %d tag byte %d bit %d: n=%d err=%v", c, b, bit, n, err)
				}
			}
		}
	}
}

// TestAttackWindowBoundary seals chunks around the first 64 MiB window
// boundary the wrong way. An implementation that used one key for every
// window, or left the window out of the key, would open them.
func TestAttackWindowBoundary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a 64 MiB object")
	}
	dek := testKey(43)
	const n = WindowChunks + 3
	const l = n * ChunkSize // all chunks full; chunk n-1 is final
	size, _ := CiphertextSize(l)
	pl := func(i int64) []byte { return pattern(i*ChunkSize, ChunkSize) }
	build := func(t *testing.T, edit func(f *forged)) []byte {
		f := newForged(dek, testCtx, size)
		// Only the chunks around the boundary are sealed: the rest stays
		// zero, and the reads below never touch it.
		for i := int64(WindowChunks - 2); i < n; i++ {
			f.put(t, i, i, i == n-1, i>>windowLog2, pl(i))
		}
		if edit != nil {
			edit(f)
		}
		return f.obj
	}
	read := func(obj []byte, from, upto int64) error {
		r, err := NewReader(bytes.NewReader(obj), size, l, dek, testCtx)
		if err != nil {
			return err
		}
		p := make([]byte, (upto-from)*ChunkSize)
		_, err = r.ReadAt(p, from*ChunkSize)
		if err == nil && !bytes.Equal(p, pattern(from*ChunkSize, int64(len(p)))) {
			t.Error("read returned wrong bytes without an error")
		}
		return err
	}
	good := build(t, nil)
	if err := read(good, WindowChunks-2, n); err != nil {
		t.Fatalf("control across the boundary: %v", err)
	}
	for name, edit := range map[string]func(f *forged){
		"chunk 1024 sealed under the window 0 key": func(f *forged) { f.put(t, WindowChunks, WindowChunks, false, 0, pl(WindowChunks)) },
		"chunk 1023 sealed under the window 1 key": func(f *forged) { f.put(t, WindowChunks-1, WindowChunks-1, false, 1, pl(WindowChunks-1)) },
		"chunk 1024 sealed with the nonce of 0":    func(f *forged) { f.put(t, WindowChunks, 0, false, 1, pl(WindowChunks)) },
		"chunk 1023 moved to 1024 (window changes)": func(f *forged) {
			copy(f.obj[PreambleSize+WindowChunks*sealedChunkSize:], f.obj[PreambleSize+(WindowChunks-1)*sealedChunkSize:][:sealedChunkSize])
		},
		"chunk 1024 moved to 1023": func(f *forged) {
			copy(f.obj[PreambleSize+(WindowChunks-1)*sealedChunkSize:], f.obj[PreambleSize+WindowChunks*sealedChunkSize:][:sealedChunkSize])
		},
		"chunk 1022 moved to 1025": func(f *forged) {
			copy(f.obj[PreambleSize+(WindowChunks+1)*sealedChunkSize:], f.obj[PreambleSize+(WindowChunks-2)*sealedChunkSize:][:sealedChunkSize])
		},
	} {
		if err := read(build(t, edit), WindowChunks-2, n); !isAuth(err) {
			t.Errorf("%s: %v, want ErrAuth", name, err)
		}
	}
	// The nonce counter is the global index, not the index in the window.
	bad := build(t, func(f *forged) { f.put(t, WindowChunks, 0, false, 1, pl(WindowChunks)) })
	if err := read(bad, WindowChunks, WindowChunks+1); !isAuth(err) {
		t.Errorf("window-relative nonce accepted: %v", err)
	}
}

// TestAttackRandomRanges: random (offset, length) reads equal the
// plaintext for sizes around every boundary, including 64 MiB.
func TestAttackRandomRanges(t *testing.T) {
	sizes := []int64{0, 1, 2, 4095, ChunkSize - 1, ChunkSize, ChunkSize + 1, 2 * ChunkSize, 2*ChunkSize + 1, 5*ChunkSize - 1}
	if !testing.Short() {
		const win = WindowChunks * ChunkSize
		sizes = append(sizes, win-1, win, win+1)
	}
	rng := rand.New(rand.NewSource(1))
	dek := testKey(44)
	for _, l := range sizes {
		obj := seal(t, dek, testCtx, pattern(0, l), 0)
		r, err := NewReader(bytes.NewReader(obj), int64(len(obj)), l, dek, testCtx)
		if err != nil {
			t.Fatal(err)
		}
		if r.Size() != l {
			t.Fatalf("Size = %d", r.Size())
		}
		iters := 300
		if l > 1<<24 {
			iters = 30
		}
		check := func(off, n int64) {
			t.Helper()
			p := make([]byte, n)
			got, err := r.ReadAt(p, off)
			want := max(0, min(n, l-off))
			if int64(got) != want {
				t.Fatalf("L=%d ReadAt(%d@%d) = %d, want %d (%v)", l, n, off, got, want, err)
			}
			if want < n && err != io.EOF || want == n && err != nil && err != io.EOF {
				t.Fatalf("L=%d ReadAt(%d@%d) err = %v", l, n, off, err)
			}
			if !bytes.Equal(p[:got], pattern(off, int64(got))) {
				t.Fatalf("L=%d ReadAt(%d@%d): wrong bytes", l, n, off)
			}
			if want > 0 {
				s, err := SpanOf(l, off, want)
				if err != nil || s.FirstChunk != off>>16 || s.LastChunk != (off+want-1)>>16 ||
					s.CipherOff != PreambleSize+s.FirstChunk*sealedChunkSize {
					t.Fatalf("L=%d SpanOf(%d,%d) = %+v, %v", l, off, want, s, err)
				}
			}
		}
		check(0, 0)
		check(l, 1)
		check(l+5, 3)
		check(max(l-1, 0), 2)
		for range iters {
			off := rng.Int63n(l + 2)
			var n int64
			switch rng.Intn(3) {
			case 0:
				n = rng.Int63n(100)
			case 1:
				n = rng.Int63n(3 * ChunkSize)
			default:
				n = rng.Int63n(1 << 20)
			}
			check(off, n)
		}
		if _, err := r.ReadAt(make([]byte, 1), -1); err == nil {
			t.Error("negative offset accepted")
		}
	}
}

// TestAttackConcurrentReads is for -race: one Reader, many goroutines
// reading overlapping ranges, some across a chunk edge, with a bad chunk
// that every goroutine that touches it must refuse.
func TestAttackConcurrentReads(t *testing.T) {
	dek := testKey(45)
	const l = 6*ChunkSize + 77
	p := pattern(0, l)
	obj := seal(t, dek, testCtx, p, 0)
	bad := bytes.Clone(obj)
	bad[PreambleSize+4*sealedChunkSize+3] ^= 1 // chunk 4
	for name, o := range map[string][]byte{"good": obj, "chunk 4 bad": bad} {
		r, err := NewReader(bytes.NewReader(o), int64(len(o)), l, dek, testCtx)
		if err != nil {
			t.Fatal(err)
		}
		var wg sync.WaitGroup
		for g := 0; g < 16; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				rng := rand.New(rand.NewSource(int64(g)))
				for range 200 {
					off := rng.Int63n(l)
					n := 1 + rng.Int63n(2*ChunkSize)
					buf := make([]byte, n)
					got, err := r.ReadAt(buf, off)
					if !bytes.Equal(buf[:got], p[off:off+int64(got)]) {
						t.Errorf("%s: wrong bytes at %d", name, off)
						return
					}
					touches4 := off < 5*ChunkSize && off+n > 4*ChunkSize
					if name == "chunk 4 bad" && touches4 != isAuth(err) && !(err == io.EOF && !touches4) {
						t.Errorf("%s: read %d@%d: err %v, touches chunk 4: %v", name, n, off, err, touches4)
						return
					}
					if name == "good" && err != nil && err != io.EOF {
						t.Errorf("good: %v", err)
						return
					}
				}
			}()
		}
		wg.Wait()
	}
}

// TestAttackWriter: salts, reuse after Close, piece sizes, memory.
func TestAttackWriter(t *testing.T) {
	dek := testKey(46)
	p := pattern(0, 3*ChunkSize+1234)
	salt := [SaltSize]byte{5, 5, 5}
	write := func(step int) []byte {
		var b bytes.Buffer
		w, err := newWriter(&b, dek, testCtx, testKB, salt)
		if err != nil {
			t.Fatal(err)
		}
		for q := p; len(q) > 0; {
			k := min(step, len(q))
			if n, err := w.Write(q[:k]); n != k || err != nil {
				t.Fatalf("Write: %d, %v", n, err)
			}
			if _, err := w.Write(nil); err != nil { // empty writes are harmless
				t.Fatal(err)
			}
			q = q[k:]
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		return b.Bytes()
	}
	whole := write(len(p))
	for _, step := range []int{1, 7, 4096, ChunkSize - 1, ChunkSize, ChunkSize + 1, 100000} {
		if !bytes.Equal(write(step), whole) {
			t.Errorf("pieces of %d bytes gave a different object", step)
		}
	}
	if got, err := open(whole, int64(len(p)), dek, testCtx); err != nil || !bytes.Equal(got, p) {
		t.Fatalf("object does not open: %v", err)
	}
	// Two objects with the same key, context and plaintext differ everywhere that matters.
	a, b := seal(t, dek, testCtx, p, 0), seal(t, dek, testCtx, p, 0)
	if bytes.Equal(a[16:48], b[16:48]) || bytes.Equal(a[PreambleSize:PreambleSize+ChunkSize], b[PreambleSize:PreambleSize+ChunkSize]) {
		t.Error("two writes shared a salt or chunk bytes")
	}
	// An exact multiple of the chunk size ends in a full final chunk, never an empty one.
	for _, l := range []int{ChunkSize, 2 * ChunkSize} {
		obj := seal(t, dek, testCtx, pattern(0, int64(l)), 3000)
		if want, _ := CiphertextSize(int64(l)); int64(len(obj)) != want {
			t.Errorf("L=%d: size %d, want %d", l, len(obj), want)
		}
	}
	// No reuse after Close.
	var sink bytes.Buffer
	w, _, _ := NewWriter(&sink, dek, testKB.LibraryID, testKB.KEKGeneration, testCtx)
	w.Write([]byte("x"))
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	n := sink.Len()
	if _, err := w.Write([]byte("y")); err == nil {
		t.Error("Write after Close succeeded")
	}
	if err := w.Close(); err == nil {
		t.Error("second Close succeeded")
	}
	if sink.Len() != n {
		t.Error("a closed writer wrote more bytes")
	}
	// A context that is not printable ASCII is refused before any byte is written.
	var none bytes.Buffer
	if _, _, err := NewWriter(&none, dek, testKB.LibraryID, testKB.KEKGeneration, Context{BlobID: "has space", Kind: "k"}); err == nil || none.Len() != 0 {
		t.Error("invalid context accepted")
	}
}

// TestAttackWriterMemory: the writer holds one chunk, not the object.
func TestAttackWriterMemory(t *testing.T) {
	dek := testKey(47)
	const l = 48 << 20
	w, _, err := NewWriter(io.Discard, dek, testKB.LibraryID, testKB.KEKGeneration, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	buf := pattern(0, 1<<20)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < l>>20; i++ {
		if _, err := w.Write(buf); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	// A buffered object would allocate at least l; this allows a few
	// window keys and nothing proportional to the length.
	if grew := after.TotalAlloc - before.TotalAlloc; grew > 1<<20 {
		t.Errorf("writing %d MiB allocated %d bytes", l>>20, grew)
	}
}

// TestAttackWrapBytes: the wrap is 60 bytes, every changed bit, a short or
// a long wrap, and the wrong use are refused.
func TestAttackWrapBytes(t *testing.T) {
	kek, dek, root := testKey(50), testKey(51), testKey(52)
	lib, rootID := [16]byte{1, 2, 3}, [16]byte{4, 5, 6}
	kb, err := wrapDEK(kek, dek, "blob", lib, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(kb.WrappedDEK) != 60 {
		t.Fatalf("wrapped DEK is %d bytes", len(kb.WrappedDEK))
	}
	wk, err := WrapKEK(root, kek, lib, 5, rootID)
	if err != nil || len(wk) != 60 {
		t.Fatalf("wrapped KEK: %d, %v", len(wk), err)
	}
	for i := range kb.WrappedDEK {
		for bit := 0; bit < 8; bit++ {
			bd := kb.WrappedDEK
			bd[i] ^= 1 << bit
			if _, err := UnwrapDEK(kek, bd[:], "blob", lib, 5); !isAuth(err) {
				t.Fatalf("DEK wrap byte %d bit %d: %v", i, bit, err)
			}
			bk := wk
			bk[i] ^= 1 << bit
			if _, err := UnwrapKEK(root, bk[:], lib, 5, rootID); !isAuth(err) {
				t.Fatalf("KEK wrap byte %d bit %d: %v", i, bit, err)
			}
		}
	}
	for _, n := range []int{0, 12, 28, 59} {
		if _, err := UnwrapDEK(kek, kb.WrappedDEK[:n], "blob", lib, 5); !isAuth(err) {
			t.Errorf("DEK wrap cut to %d: %v", n, err)
		}
	}
	long := append(bytes.Clone(kb.WrappedDEK[:]), 0)
	if _, err := UnwrapDEK(kek, long, "blob", lib, 5); !isAuth(err) {
		t.Errorf("DEK wrap extended: %v", err)
	}
	// One AD field at a time, each bit of each field: the generation as
	// a whole 32-bit number, the library and the blob id.
	for bit := 0; bit < 32; bit++ {
		if _, err := UnwrapDEK(kek, kb.WrappedDEK[:], "blob", lib, 5^1<<bit); !isAuth(err) {
			t.Errorf("DEK generation bit %d not bound", bit)
		}
		if _, err := UnwrapKEK(root, wk[:], lib, 5^1<<bit, rootID); !isAuth(err) {
			t.Errorf("KEK generation bit %d not bound", bit)
		}
	}
	for i := range lib {
		o := lib
		o[i] ^= 0x80
		if _, err := UnwrapDEK(kek, kb.WrappedDEK[:], "blob", o, 5); !isAuth(err) {
			t.Errorf("DEK library byte %d not bound", i)
		}
		if _, err := UnwrapKEK(root, wk[:], o, 5, rootID); !isAuth(err) {
			t.Errorf("KEK library byte %d not bound", i)
		}
		r := rootID
		r[i] ^= 0x80
		if _, err := UnwrapKEK(root, wk[:], lib, 5, r); !isAuth(err) {
			t.Errorf("root key id byte %d not bound", i)
		}
	}
	for _, id := range []string{"bloc", "blob2", "Blob", "blo"} {
		if _, err := UnwrapDEK(kek, kb.WrappedDEK[:], id, lib, 5); !isAuth(err) {
			t.Errorf("blob id %q not bound", id)
		}
	}
	// A wrap made for one use never opens as the other, even with the same key and fields.
	if _, err := UnwrapKEK(kek, kb.WrappedDEK[:], lib, 5, rootID); !isAuth(err) {
		t.Error("a DEK wrap opened as a KEK wrap")
	}
}

type holder struct {
	K    Key
	P    *Key
	Name string
}

// TestAttackKeyFormatting: no verb, nesting, pointer, JSON or error prints a Key.
func TestAttackKeyFormatting(t *testing.T) {
	k := testKey(0xa0)
	kp := &k
	needles := []string{"a0a1", "A0A1", "a0 a1", "160 161", "0xa0", "10100000", "oAGi", "oKGi", "\xa0\xa1"}
	verbs := []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%o", "%b", "%c", "%U", "%e", "%t", "%10v", "%-40s", "% x", "%#x", "%+q", "%T"}
	vals := []any{k, kp, holder{k, kp, "n"}, &holder{k, kp, "n"}, []Key{k}, map[string]Key{"a": k}, [1]*Key{kp}, struct{ K any }{k}}
	check := func(s string) {
		t.Helper()
		for _, n := range needles {
			if bytes.Contains([]byte(s), []byte(n)) {
				t.Errorf("output %q contains %q", s, n)
			}
		}
	}
	for _, v := range verbs {
		for _, val := range vals {
			check(fmt.Sprintf(v, val))
		}
	}
	check(fmt.Sprint(k, kp, holder{k, kp, "n"}))
	check(fmt.Sprintln(k))
	check(fmt.Errorf("wrapped: %v / %w", k, errors.New("x")).Error())
	// Errors the package returns never contain key bytes.
	obj := seal(t, k, testCtx, pattern(0, 10), 0)
	_, err := open(obj, 10, testKey(1), testCtx)
	check(err.Error())
	_, err = UnwrapDEK(k, make([]byte, 60), "b", [16]byte{}, 1)
	check(err.Error())
	_, err = KeyFromBytes(k.raw()[:5])
	check(err.Error())
}
