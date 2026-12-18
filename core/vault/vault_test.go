package vault

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// pattern is the vectors' "mv1" plaintext: byte i is (i*31 + 7) mod 256.
func pattern(off, n int64) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte((uint64(off)+uint64(i))*31 + 7)
	}
	return b
}

// patternReader streams the "mv1" pattern without holding it.
type patternReader struct{ off, n int64 }

func (p *patternReader) Read(b []byte) (int, error) {
	if p.off >= p.n {
		return 0, io.EOF
	}
	k := min(int64(len(b)), p.n-p.off)
	for i := range k {
		b[i] = byte((uint64(p.off)+uint64(i))*31 + 7)
	}
	p.off += k
	return int(k), nil
}

var testCtx = Context{BlobID: "0b6f7c2e-3d1a-4e5f-9a8b-7c6d5e4f3a2b", Kind: "original"}

func testKey(seed byte) Key {
	b := make([]byte, KeySize)
	for i := range b {
		b[i] = seed + byte(i)
	}
	k, err := KeyFromBytes(b)
	if err != nil {
		panic(err)
	}
	return k
}

var testKB = KeyBlock{LibraryID: [16]byte{1, 2, 3}, KEKGeneration: 7}

// seal encrypts plaintext in writes of step bytes (all at once if 0).
func seal(t testing.TB, dek Key, c Context, plaintext []byte, step int) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := writerWithDEK(&out, dek, c, testKB)
	if err != nil {
		t.Fatal(err)
	}
	if step == 0 {
		step = max(len(plaintext), 1)
	}
	for p := plaintext; len(p) > 0; {
		k := min(step, len(p))
		if n, err := w.Write(p[:k]); err != nil || n != k {
			t.Fatalf("Write = %d, %v", n, err)
		}
		p = p[k:]
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func open(obj []byte, plen int64, dek Key, c Context) ([]byte, error) {
	r, err := NewReader(bytes.NewReader(obj), int64(len(obj)), plen, dek, c)
	if err != nil {
		return nil, err
	}
	p := make([]byte, plen)
	n, err := r.ReadAt(p, 0)
	if err != nil && !(err == io.EOF && n == len(p)) {
		return nil, err
	}
	return p, nil
}

// keyNeedles are the forms a leaked testKey(0xa0) would take: hex either
// case, spaced hex, decimal, octal, binary, raw bytes and base64 of the
// first bytes or the whole key.
func keyNeedles(k Key) []string {
	b := k.raw()[:]
	n := []string{
		hex.EncodeToString(b[:3]), strings.ToUpper(hex.EncodeToString(b[:3])),
		fmt.Sprintf("% x", b[:3]), fmt.Sprintf("%#x", b[:3]), fmt.Sprintf("%#x, %#x", b[0], b[1]),
		fmt.Sprintf("%d %d %d", b[0], b[1], b[2]), fmt.Sprintf("%d, %d, %d", b[0], b[1], b[2]),
		fmt.Sprintf("%o %o %o", b[0], b[1], b[2]), fmt.Sprintf("%b %b", b[0], b[1]), string(b[:3]), `\xa0\xa1`,
	}
	for _, e := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding, base64.RawStdEncoding} {
		n = append(n, e.EncodeToString(b), e.EncodeToString(b[:3]), e.EncodeToString(b[1:4]), e.EncodeToString(b[2:5]))
	}
	return n
}

type exportedHolder struct{ K Key }

type unexportedHolder struct{ k Key }

func TestKeyNeverPrinted(t *testing.T) {
	k := testKey(0xa0)
	needles := keyNeedles(k)
	// Control: the needles do find bytes printed the ways a leak would be.
	for _, leak := range []string{fmt.Sprint(*k.raw()), fmt.Sprintf("%x", *k.raw()), fmt.Sprintf("%#v", *k.raw()),
		base64.StdEncoding.EncodeToString(k.raw()[:]), fmt.Sprintf("%q", string(k.raw()[:]))} {
		found := false
		for _, n := range needles {
			found = found || strings.Contains(leak, n)
		}
		if !found {
			t.Fatalf("no needle matches %q", leak)
		}
	}
	w, _ := writerWithDEK(io.Discard, k, testCtx, testKB)
	w.Write(make([]byte, ChunkSize+1)) // so the writer holds a window key too
	obj := seal(t, k, testCtx, pattern(0, 10), 0)
	r, err := NewReader(bytes.NewReader(obj), int64(len(obj)), 10, k, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	r.ReadAt(make([]byte, 10), 0) // and the reader a cached window key
	eh, uh := exportedHolder{k}, unexportedHolder{k}
	checkNeverPrinted(t, needles, map[string]any{
		"Key": k, "*Key": &k, "*Writer": w, "Writer": *w, "*Reader": r,
		"exported field": eh, "*exported field": &eh, "unexported field": uh, "*unexported field": &uh,
		"slice": []Key{k}, "map": map[string]Key{"a": k}, "any field": struct{ K any }{k},
	})
	w.Close()
}

// neverPrintVerbs are the fmt verbs every holder of key material is
// printed with.
var neverPrintVerbs = []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "% x", "%#x", "%d", "%o", "%b", "%c", "%U", "%e", "%t", "%p", "%T", "%10v"}

// checkNeverPrinted prints each value with every verb, fmt.Sprint, slog
// (text and JSON) and encoding/json, and fails on any needle.
func checkNeverPrinted(t *testing.T, needles []string, values map[string]any) {
	t.Helper()
	check := func(what, out string) {
		t.Helper()
		for _, n := range needles {
			if strings.Contains(out, n) {
				t.Errorf("%s = %q contains %q", what, out, n)
			}
		}
	}
	for name, v := range values {
		for _, verb := range neverPrintVerbs {
			check(name+" "+verb, fmt.Sprintf(verb, v))
		}
		check(name+" Sprint", fmt.Sprint(v))
		var text, js bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("m", "v", v, slog.Any("a", v))
		slog.New(slog.NewJSONHandler(&js, nil)).Info("m", "v", v, slog.Any("a", v))
		check(name+" slog text", text.String())
		check(name+" slog json", js.String())
		if j, err := json.Marshal(v); err == nil {
			check(name+" json", string(j))
		}
	}
}

func TestZeroKeysRefused(t *testing.T) {
	good := testKey(1)
	zeroed := testKey(2)
	copyOfZeroed := zeroed
	zeroed.Zero()
	if _, err := KeyFromBytes(make([]byte, KeySize)); err == nil {
		t.Error("KeyFromBytes took 32 zero bytes")
	}
	obj := seal(t, good, testCtx, pattern(0, 10), 0)
	for name, bad := range map[string]Key{"zero value": {}, "zeroed": zeroed, "copy of a zeroed key": copyOfZeroed} {
		try := map[string]func() error{
			"NewWriter":  func() error { _, _, err := NewWriter(io.Discard, bad, testKB.LibraryID, 1, testCtx); return err },
			"writer DEK": func() error { _, err := writerWithDEK(io.Discard, bad, testCtx, testKB); return err },
			"NewReader": func() error {
				_, err := NewReader(bytes.NewReader(obj), int64(len(obj)), 10, bad, testCtx)
				return err
			},
			"UnwrapDEK":    func() error { _, err := UnwrapDEK(bad, make([]byte, 60), "b", [16]byte{}, 1); return err },
			"UnwrapKEK":    func() error { _, err := UnwrapKEK(bad, make([]byte, 60), [16]byte{}, 1, [16]byte{}); return err },
			"WrapKEK key":  func() error { _, err := WrapKEK(good, bad, [16]byte{}, 1, [16]byte{}); return err },
			"WrapKEK root": func() error { _, err := WrapKEK(bad, good, [16]byte{}, 1, [16]byte{}); return err },
			"wrapDEK DEK":  func() error { _, err := wrapDEK(good, bad, "b", [16]byte{}, 1); return err },
		}
		for fn, f := range try {
			var err error
			func() {
				defer func() {
					if p := recover(); p != nil {
						t.Errorf("%s with a %s key panicked: %v", fn, name, p)
					}
				}()
				err = f()
			}()
			if !errors.Is(err, errNoKey) {
				t.Errorf("%s with a %s key: %v, want the unset-key error", fn, name, err)
			}
		}
	}
}

// TestPrivateKeyCopies: closing a writer clears only its own copy, and a
// reader keeps working after the caller clears theirs.
func TestPrivateKeyCopies(t *testing.T) {
	dek, kek := testKey(3), testKey(4)
	obj := seal(t, dek, testCtx, pattern(0, 100), 0) // seal closes its writer
	if !dek.valid() {
		t.Fatal("Writer.Close cleared the caller's DEK")
	}
	w, _, err := NewWriter(io.Discard, kek, testKB.LibraryID, 1, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	w.Close()
	if !kek.valid() {
		t.Fatal("Writer.Close cleared the caller's KEK")
	}
	callers := testKey(3)
	r, err := NewReader(bytes.NewReader(obj), int64(len(obj)), 100, callers, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	callers.Zero()
	p := make([]byte, 100)
	if _, err := r.ReadAt(p, 0); err != nil || !bytes.Equal(p, pattern(0, 100)) {
		t.Fatalf("reader lost its key with the caller's: %v", err)
	}
}

// TestOneDEKPerObject: the public writer draws the DEK and the salt, so
// two objects with the same KEK, context and plaintext share neither.
func TestOneDEKPerObject(t *testing.T) {
	kek := testKey(1)
	p := pattern(0, 1000)
	var objs [2][]byte
	var kbs [2]KeyBlock
	var deks [2]Key
	for i := range objs {
		var b bytes.Buffer
		w, kb, err := NewWriter(&b, kek, testKB.LibraryID, 9, testCtx)
		if err != nil {
			t.Fatal(err)
		}
		w.Write(p)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		objs[i], kbs[i] = b.Bytes(), kb
		if got, _ := ParseKeyBlock(b.Bytes()); got != kb {
			t.Fatal("the stored key block differs from the returned one")
		}
		if deks[i], err = UnwrapDEK(kek, kb.WrappedDEK[:], testCtx.BlobID, testKB.LibraryID, 9); err != nil {
			t.Fatal(err)
		}
		if got, err := open(objs[i], 1000, deks[i], testCtx); err != nil || !bytes.Equal(got, p) {
			t.Fatalf("object %d does not open with its DEK: %v", i, err)
		}
	}
	if deks[0].equal(deks[1]) {
		t.Fatal("two objects got the same DEK")
	}
	if kbs[0].WrappedDEK == kbs[1].WrappedDEK {
		t.Fatal("two objects got the same wrapped DEK")
	}
	if bytes.Equal(objs[0][16:48], objs[1][16:48]) {
		t.Fatal("two encryptions drew the same salt")
	}
	if bytes.Equal(objs[0][PreambleSize:], objs[1][PreambleSize:]) {
		t.Fatal("two encryptions of the same input gave the same chunks")
	}
	// The salt is the writer's own even when the DEK is given (tests only).
	a, b := seal(t, deks[0], testCtx, p, 0), seal(t, deks[0], testCtx, p, 0)
	if bytes.Equal(a[16:48], b[16:48]) {
		t.Fatal("two encryptions under one DEK drew the same salt")
	}
}

// TestEmptyObjectAuthenticated: the empty object's one chunk is opened by
// NewReader, so a wrong key, context or tag is refused.
func TestEmptyObjectAuthenticated(t *testing.T) {
	dek := testKey(5)
	obj := seal(t, dek, testCtx, nil, 0)
	if _, err := open(obj, 0, dek, testCtx); err != nil {
		t.Fatal(err)
	}
	flipped := bytes.Clone(obj)
	flipped[len(flipped)-1] ^= 1
	for name, c := range map[string]struct {
		obj []byte
		dek Key
		ctx Context
	}{
		"another DEK":     {obj, testKey(6), testCtx},
		"another blob id": {obj, dek, Context{"other", testCtx.Kind}},
		"another kind":    {obj, dek, Context{testCtx.BlobID, "artwork"}},
		"flipped tag":     {flipped, dek, testCtx},
		"flipped salt":    {func() []byte { b := bytes.Clone(obj); b[30] ^= 1; return b }(), dek, testCtx},
	} {
		if _, err := NewReader(bytes.NewReader(c.obj), int64(len(c.obj)), 0, c.dek, c.ctx); err != ErrAuth {
			t.Errorf("%s: %v, want ErrAuth", name, err)
		}
	}
}

func TestRoundTrip(t *testing.T) {
	dek := testKey(2)
	for _, l := range []int{0, 1, 100, ChunkSize - 1, ChunkSize, ChunkSize + 1, 2 * ChunkSize, 3*ChunkSize + 5} {
		p := pattern(0, int64(l))
		for _, step := range []int{0, 1000, ChunkSize, ChunkSize + 1} {
			obj := seal(t, dek, testCtx, p, step)
			if want, _ := CiphertextSize(int64(l)); int64(len(obj)) != want {
				t.Fatalf("L=%d: size %d, CiphertextSize %d", l, len(obj), want)
			}
			if got, err := PlaintextSize(int64(len(obj))); err != nil || got != int64(l) {
				t.Fatalf("L=%d: PlaintextSize = %d, %v", l, got, err)
			}
			got, err := open(obj, int64(l), dek, testCtx)
			if err != nil || !bytes.Equal(got, p) {
				t.Fatalf("L=%d step %d: round trip failed: %v", l, step, err)
			}
		}
	}
}

// TestRangesAcrossWindow round-trips objects around the 64 MiB window
// boundary through a file, so no test holds 64 MiB at once.
func TestRangesAcrossWindow(t *testing.T) {
	if testing.Short() {
		t.Skip("writes 128 MiB")
	}
	dek := testKey(3)
	const win = WindowChunks * ChunkSize
	for _, l := range []int64{win, win + 1, win + ChunkSize + 3} {
		f, err := os.Create(filepath.Join(t.TempDir(), "obj"))
		if err != nil {
			t.Fatal(err)
		}
		w, err := writerWithDEK(f, dek, testCtx, testKB)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.CopyBuffer(w, &patternReader{n: l}, make([]byte, 40000)); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		size, _ := f.Seek(0, io.SeekEnd)
		r, err := NewReader(f, size, l, dek, testCtx)
		if err != nil {
			t.Fatal(err)
		}
		for _, rg := range [][2]int64{{0, 10}, {win - 5, 5}, {win - 5, min(10, l-win+5)}, {win - ChunkSize - 1, min(ChunkSize+2, l-(win-ChunkSize-1))}, {l - 1, 1}} {
			p := make([]byte, rg[1])
			if n, err := r.ReadAt(p, rg[0]); err != nil && !(err == io.EOF && n == len(p)) {
				t.Fatalf("L=%d read %v: %v", l, rg, err)
			}
			if !bytes.Equal(p, pattern(rg[0], rg[1])) {
				t.Fatalf("L=%d read %v: wrong bytes", l, rg)
			}
		}
		// The whole plaintext, in reads smaller than a chunk.
		sr := io.NewSectionReader(r, 0, l)
		buf := make([]byte, 32<<10)
		for off := int64(0); ; {
			n, err := sr.Read(buf)
			if !bytes.Equal(buf[:n], pattern(off, int64(n))) {
				t.Fatalf("L=%d: wrong bytes at %d", l, off)
			}
			off += int64(n)
			if err == io.EOF {
				if off != l {
					t.Fatalf("L=%d: read %d bytes", l, off)
				}
				break
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		f.Close()
	}
}

func TestLengthComesFromCaller(t *testing.T) {
	dek := testKey(4)
	const l = 2*ChunkSize + 10
	obj := seal(t, dek, testCtx, pattern(0, l), 0)
	for _, d := range []int64{-ChunkSize, -1, 1, ChunkSize} {
		if _, err := open(obj, l+d, dek, testCtx); !errors.Is(err, ErrAuth) {
			t.Errorf("length %+d: %v, want ErrAuth", d, err)
		}
	}
	// A size that matches the claimed length: the object cut after its
	// first chunk claims L = 64 KiB, but chunk 0 was not sealed as final.
	cut := obj[:PreambleSize+sealedChunkSize]
	if _, err := open(cut, ChunkSize, dek, testCtx); !errors.Is(err, ErrAuth) {
		t.Errorf("cut at a chunk boundary: %v, want ErrAuth", err)
	}
	// Claimed shorter than the object: the stored size gives it away.
	if _, err := NewReader(bytes.NewReader(obj), int64(len(obj)), ChunkSize, dek, testCtx); !errors.Is(err, ErrAuth) {
		t.Errorf("size disagrees with length: %v, want ErrAuth", err)
	}
	// The store lies about the size: reads run out of bytes.
	if r, err := NewReader(bytes.NewReader(cut), int64(len(obj)), l, dek, testCtx); err != nil {
		t.Fatal(err)
	} else if _, err := r.ReadAt(make([]byte, 1), l-1); !errors.Is(err, ErrAuth) {
		t.Errorf("object shorter than its size: %v, want ErrAuth", err)
	}
}

func TestEmptyFinalChunkRefused(t *testing.T) {
	dek := testKey(5)
	// A writer that ended a 64 KiB object with an empty final chunk:
	// chunk 0 sealed as not final, chunk 1 empty and final.
	full := seal(t, dek, testCtx, pattern(0, ChunkSize+1), 0)
	obj := append([]byte(nil), full[:PreambleSize+sealedChunkSize]...)
	salt, _ := parseHeader(obj)
	aead, err := windowAEAD(dek, salt, testCtx.bytes(), 0)
	if err != nil {
		t.Fatal(err)
	}
	nonce := chunkNonce(1, true)
	obj = aead.Seal(obj, nonce[:], nil, nil)
	if _, err := PlaintextSize(int64(len(obj))); err == nil {
		t.Error("PlaintextSize accepted a size ending in an empty chunk")
	}
	for _, l := range []int64{ChunkSize, ChunkSize + 1} {
		if _, err := open(obj, l, dek, testCtx); !errors.Is(err, ErrAuth) {
			t.Errorf("L=%d: %v, want ErrAuth", l, err)
		}
	}
	// The empty object is the one empty final chunk there is.
	empty := seal(t, dek, testCtx, nil, 0)
	if len(empty) != PreambleSize+TagSize {
		t.Fatalf("empty object is %d bytes", len(empty))
	}
	if _, err := open(empty, 0, dek, testCtx); err != nil {
		t.Fatal(err)
	}
}

func TestTamperedObjectsFail(t *testing.T) {
	dek := testKey(6)
	const l = 3*ChunkSize + 5
	p := pattern(0, l)
	obj := seal(t, dek, testCtx, p, 0)
	other := seal(t, dek, testCtx, p, 0) // same DEK, context and plaintext; another salt
	chunk := func(b []byte, i int) []byte {
		return b[PreambleSize+i*sealedChunkSize : PreambleSize+(i+1)*sealedChunkSize]
	}
	edit := func(f func(b []byte) []byte) []byte { return f(append([]byte(nil), obj...)) }
	cases := []struct {
		name string
		obj  []byte
		plen int64
		dek  Key
		ctx  Context
	}{
		{"truncated mid-chunk", obj[:len(obj)-3], l, dek, testCtx},
		{"extended", append(append([]byte(nil), obj...), 0), l, dek, testCtx},
		{"chunks swapped", edit(func(b []byte) []byte {
			c0 := append([]byte(nil), chunk(b, 0)...)
			copy(chunk(b, 0), chunk(b, 1))
			copy(chunk(b, 1), c0)
			return b
		}), l, dek, testCtx},
		{"chunk from another object", edit(func(b []byte) []byte { copy(chunk(b, 1), chunk(other, 1)); return b }), l, dek, testCtx},
		{"salt from another object", edit(func(b []byte) []byte { copy(b[16:48], other[16:48]); return b }), l, dek, testCtx},
		{"flipped salt", edit(func(b []byte) []byte { b[20] ^= 1; return b }), l, dek, testCtx},
		{"flipped tag", edit(func(b []byte) []byte { b[len(b)-1] ^= 1; return b }), l, dek, testCtx},
		{"flipped body", edit(func(b []byte) []byte { b[PreambleSize+5] ^= 0x80; return b }), l, dek, testCtx},
		{"another blob id", obj, l, dek, Context{BlobID: testCtx.BlobID + "x", Kind: testCtx.Kind}},
		{"another kind", obj, l, dek, Context{BlobID: testCtx.BlobID, Kind: "artwork"}},
		{"another DEK", obj, l, testKey(7), testCtx},
	}
	for i := range paramsSize {
		for _, mask := range []byte{1, 0x80} {
			cases = append(cases, struct {
				name string
				obj  []byte
				plen int64
				dek  Key
				ctx  Context
			}{fmt.Sprintf("header byte %d ^ %#x", i, mask), edit(func(b []byte) []byte { b[i] ^= mask; return b }), l, dek, testCtx})
		}
	}
	for _, c := range cases {
		if _, err := open(c.obj, c.plen, c.dek, c.ctx); !errors.Is(err, ErrAuth) {
			t.Errorf("%s: %v, want ErrAuth", c.name, err)
		}
	}
	// The key block is not read on the normal path: a changed one still
	// reads, and its own tag refuses it.
	kbEdit := edit(func(b []byte) []byte { b[HeaderSize] ^= 1; return b })
	if got, err := open(kbEdit, l, dek, testCtx); err != nil || !bytes.Equal(got, p) {
		t.Errorf("changed key block broke a normal read: %v", err)
	}
}

func TestNoBytesFromUnauthenticatedChunk(t *testing.T) {
	dek := testKey(8)
	const l = 4 * ChunkSize
	obj := seal(t, dek, testCtx, pattern(0, l), 0)
	for k := 1; k < 4; k++ {
		bad := append([]byte(nil), obj...)
		bad[PreambleSize+k*sealedChunkSize+100] ^= 1
		r, err := NewReader(bytes.NewReader(bad), int64(len(bad)), l, dek, testCtx)
		if err != nil {
			t.Fatal(err)
		}
		before := make([]byte, 200)
		if _, err := r.ReadAt(before, int64(k*ChunkSize-200)); err != nil {
			t.Fatalf("chunk %d: read ending in the chunk before: %v", k, err)
		}
		p := bytes.Repeat([]byte{0xee}, 400)
		n, err := r.ReadAt(p, int64(k*ChunkSize-200))
		if !errors.Is(err, ErrAuth) {
			t.Fatalf("chunk %d: %v, want ErrAuth", k, err)
		}
		if n != 200 || !bytes.Equal(p[:200], pattern(int64(k*ChunkSize-200), 200)) {
			t.Fatalf("chunk %d: n = %d", k, n)
		}
		if !bytes.Equal(p[200:], bytes.Repeat([]byte{0xee}, 200)) {
			t.Fatalf("chunk %d: bytes of the failing chunk reached the caller", k)
		}
	}
}

func TestSizes(t *testing.T) {
	for _, c := range []struct{ l, z int64 }{
		{0, 144}, {1, 145}, {ChunkSize, 128 + ChunkSize + 16}, {ChunkSize + 1, 128 + ChunkSize + 1 + 32},
		{MaxPlaintext, 128 + MaxPlaintext + 16<<24},
	} {
		if z, err := CiphertextSize(c.l); err != nil || z != c.z {
			t.Errorf("CiphertextSize(%d) = %d, %v; want %d", c.l, z, err, c.z)
		}
		if l, err := PlaintextSize(c.z); err != nil || l != c.l {
			t.Errorf("PlaintextSize(%d) = %d, %v; want %d", c.z, l, err, c.l)
		}
	}
	for _, l := range []int64{-1, MaxPlaintext + 1} {
		if _, err := CiphertextSize(l); err == nil {
			t.Errorf("CiphertextSize(%d) accepted", l)
		}
	}
	// Every size is either exactly one CiphertextSize or refused.
	for z := int64(0); z < 128+3*sealedChunkSize+40; z++ {
		l, err := PlaintextSize(z)
		if err != nil {
			continue
		}
		if back, _ := CiphertextSize(l); back != z {
			t.Fatalf("PlaintextSize(%d) = %d, which encrypts to %d", z, l, back)
		}
	}
	for _, z := range []int64{0, 143, 128 + sealedChunkSize + 16, 128 + sealedChunkSize + 1, 128 + MaxPlaintext + 16<<24 + 17} {
		if _, err := PlaintextSize(z); err == nil {
			t.Errorf("PlaintextSize(%d) accepted", z)
		}
	}
}

func TestSpanOf(t *testing.T) {
	// Brute force against the chunk layout.
	for _, l := range []int64{1, 100, ChunkSize, ChunkSize + 1, 3*ChunkSize + 5} {
		for _, off := range []int64{0, 1, ChunkSize - 1, ChunkSize, l - 1} {
			if off < 0 || off >= l {
				continue
			}
			for _, n := range []int64{1, 2, ChunkSize, l - off} {
				if n < 1 || off+n > l {
					continue
				}
				s, err := SpanOf(l, off, n)
				if err != nil {
					t.Fatal(err)
				}
				first, last := off/ChunkSize, (off+n-1)/ChunkSize
				end := int64(PreambleSize)
				for i := int64(0); i <= last; i++ {
					if i == first {
						if s.CipherOff != end {
							t.Fatalf("SpanOf(%d,%d,%d) off %d want %d", l, off, n, s.CipherOff, end)
						}
					}
					end += min(ChunkSize, l-i*ChunkSize) + TagSize
				}
				if s.FirstChunk != first || s.LastChunk != last || s.CipherOff+s.CipherLen != end {
					t.Fatalf("SpanOf(%d,%d,%d) = %+v", l, off, n, s)
				}
			}
		}
	}
	for _, c := range [][3]int64{{0, 0, 1}, {10, 0, 0}, {10, -1, 2}, {10, 9, 2}, {10, 10, 1}, {10, 1, 1 << 62}} {
		if _, err := SpanOf(c[0], c[1], c[2]); err == nil {
			t.Errorf("SpanOf%v accepted", c)
		}
	}
}

func TestContextValidate(t *testing.T) {
	for _, c := range []Context{{"", "k"}, {"b", ""}, {"a b", "k"}, {"b", "k\n"}, {"b", "é"}, {strings.Repeat("a", 256), "k"}} {
		if c.Validate() == nil {
			t.Errorf("%q accepted", c)
		}
		if _, _, err := NewWriter(io.Discard, testKey(1), testKB.LibraryID, 1, c); err == nil {
			t.Errorf("NewWriter took %q", c)
		}
	}
	// Upload parts are objects of their own: the upload id and part number as the caller writes them.
	if err := (Context{"6f1c2d3e-4a5b-4c6d-8e7f-0a1b2c3d4e5f/17", "upload-part"}).Validate(); err != nil {
		t.Error(err)
	}
	if err := (Context{strings.Repeat("~", 255), "!"}).Validate(); err != nil {
		t.Error(err)
	}
}

type failWriter struct{ after int }

func (f *failWriter) Write(p []byte) (int, error) {
	if f.after <= 0 {
		return 0, errors.New("disk full")
	}
	f.after--
	return len(p), nil
}

func TestWriterErrorsStick(t *testing.T) {
	w, _, err := NewWriter(&failWriter{after: 1}, testKey(1), testKB.LibraryID, 1, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(make([]byte, 2*ChunkSize)); err == nil {
		t.Fatal("write error lost")
	}
	if _, err := w.Write([]byte{1}); err == nil {
		t.Fatal("write after an error succeeded")
	}
	if err := w.Close(); err == nil {
		t.Fatal("close after an error succeeded")
	}
	w, _, _ = NewWriter(io.Discard, testKey(1), testKB.LibraryID, 1, testCtx)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write([]byte{1}); err == nil {
		t.Fatal("write after close succeeded")
	}
}

func TestKeyBlock(t *testing.T) {
	kek := testKey(10)
	lib := [16]byte{0xde, 0xad}
	var out bytes.Buffer
	w, kb, err := NewWriter(&out, kek, lib, 3, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := ParseKeyBlock(out.Bytes())
	if err != nil || got != kb {
		t.Fatalf("ParseKeyBlock = %+v, %v", got, err)
	}
	dek, err := UnwrapDEK(kek, got.WrappedDEK[:], testCtx.BlobID, got.LibraryID, got.KEKGeneration)
	if err != nil {
		t.Fatalf("UnwrapDEK: %v", err)
	}
	if _, err := open(out.Bytes(), 0, dek, testCtx); err != nil {
		t.Fatalf("the unwrapped DEK does not open the object: %v", err)
	}
	// No chunk tag covers the key block; the wrap's tag and AD must catch
	// a change to any of its 80 bytes.
	for i := HeaderSize; i < PreambleSize; i++ {
		bad := bytes.Clone(out.Bytes())
		bad[i] ^= 0x01
		kb, err := ParseKeyBlock(bad)
		if err != nil {
			t.Fatalf("byte %d: %v", i, err)
		}
		if _, err := UnwrapDEK(kek, kb.WrappedDEK[:], testCtx.BlobID, kb.LibraryID, kb.KEKGeneration); !errors.Is(err, ErrAuth) {
			t.Errorf("key block byte %d flipped: unwrap %v, want ErrAuth", i, err)
		}
	}
	if _, err := ParseKeyBlock(out.Bytes()[:PreambleSize-1]); !errors.Is(err, ErrAuth) {
		t.Error("short preamble accepted")
	}
	bad := append([]byte(nil), out.Bytes()...)
	bad[0] = 'X'
	if _, err := ParseKeyBlock(bad); !errors.Is(err, ErrAuth) {
		t.Error("bad magic accepted")
	}
}

func TestWraps(t *testing.T) {
	kek, dek, root := testKey(20), testKey(21), testKey(22)
	lib, rootID := [16]byte{9}, [16]byte{8}
	kb, err := wrapDEK(kek, dek, "blob-1", lib, 2)
	if err != nil {
		t.Fatal(err)
	}
	kb2, _ := wrapDEK(kek, dek, "blob-1", lib, 2)
	if kb.WrappedDEK == kb2.WrappedDEK {
		t.Fatal("two wraps drew the same nonce")
	}
	if k, err := UnwrapDEK(kek, kb.WrappedDEK[:], "blob-1", lib, 2); err != nil || !k.equal(dek) {
		t.Fatalf("UnwrapDEK: %v", err)
	}
	flipped := kb.WrappedDEK
	flipped[30] ^= 1
	for name, try := range map[string]func() error{
		"other blob":       func() error { _, err := UnwrapDEK(kek, kb.WrappedDEK[:], "blob-2", lib, 2); return err },
		"other library":    func() error { _, err := UnwrapDEK(kek, kb.WrappedDEK[:], "blob-1", [16]byte{10}, 2); return err },
		"other generation": func() error { _, err := UnwrapDEK(kek, kb.WrappedDEK[:], "blob-1", lib, 3); return err },
		"other KEK":        func() error { _, err := UnwrapDEK(dek, kb.WrappedDEK[:], "blob-1", lib, 2); return err },
		"flipped":          func() error { _, err := UnwrapDEK(kek, flipped[:], "blob-1", lib, 2); return err },
		"short":            func() error { _, err := UnwrapDEK(kek, kb.WrappedDEK[:59], "blob-1", lib, 2); return err },
	} {
		if err := try(); !errors.Is(err, ErrAuth) {
			t.Errorf("DEK %s: %v, want ErrAuth", name, err)
		}
	}
	wk, err := WrapKEK(root, kek, lib, 2, rootID)
	if err != nil {
		t.Fatal(err)
	}
	if k, err := UnwrapKEK(root, wk[:], lib, 2, rootID); err != nil || !k.equal(kek) {
		t.Fatalf("UnwrapKEK: %v", err)
	}
	for name, try := range map[string]func() error{
		"other library":    func() error { _, err := UnwrapKEK(root, wk[:], [16]byte{10}, 2, rootID); return err },
		"other generation": func() error { _, err := UnwrapKEK(root, wk[:], lib, 1, rootID); return err },
		"other root id":    func() error { _, err := UnwrapKEK(root, wk[:], lib, 2, [16]byte{7}); return err },
		"other root":       func() error { _, err := UnwrapKEK(kek, wk[:], lib, 2, rootID); return err },
	} {
		if err := try(); !errors.Is(err, ErrAuth) {
			t.Errorf("KEK %s: %v, want ErrAuth", name, err)
		}
	}
	if _, err := wrapDEK(kek, dek, "", lib, 2); err == nil {
		t.Error("wrapDEK took an empty blob id")
	}
}

// TestStandardLibraryOnly: the format is implemented on three platforms
// from the README alone, so the Go side may not lean on anything else.
func TestStandardLibraryOnly(t *testing.T) {
	files, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, parser.ImportsOnly)
		if err != nil {
			t.Fatal(err)
		}
		for _, imp := range f.Imports {
			p, _ := strconv.Unquote(imp.Path.Value)
			if first, _, _ := strings.Cut(p, "/"); strings.Contains(first, ".") {
				t.Errorf("%s imports %s", name, p)
			}
		}
	}
	if len(files) < 5 {
		t.Fatalf("checked only %d files", len(files))
	}
}

func BenchmarkWrite(b *testing.B) {
	w, _, _ := NewWriter(io.Discard, testKey(1), testKB.LibraryID, 1, testCtx)
	buf := pattern(0, 1<<20)
	b.SetBytes(int64(len(buf)))
	for b.Loop() {
		w.Write(buf)
	}
}

func BenchmarkRead(b *testing.B) {
	const l = 16 << 20
	obj := seal(b, testKey(1), testCtx, pattern(0, l), 0)
	r, err := NewReader(bytes.NewReader(obj), int64(len(obj)), l, testKey(1), testCtx)
	if err != nil {
		b.Fatal(err)
	}
	buf := make([]byte, 1<<20)
	b.SetBytes(int64(len(buf)))
	off := int64(0)
	for b.Loop() {
		if _, err := r.ReadAt(buf, off); err != nil {
			b.Fatal(err)
		}
		off = (off + int64(len(buf))) % l
	}
}

type noIO struct{ t *testing.T }

func (n noIO) ReadAt([]byte, int64) (int, error) {
	n.t.Error("the reader did I/O for a caller error")
	return 0, io.EOF
}

type brokenSource struct{}

var errOutage = errors.New("store unreachable")

func (brokenSource) ReadAt([]byte, int64) (int, error) { return 0, errOutage }

// TestReaderErrorClasses: caller errors come before any I/O and are not
// ErrAuth; a source failure other than a short read is passed through.
func TestReaderErrorClasses(t *testing.T) {
	dek := testKey(1)
	size, _ := CiphertextSize(10)
	for name, try := range map[string]func() error{
		"blob id with a space": func() error { _, err := NewReader(noIO{t}, size, 10, dek, Context{"a b", "k"}); return err },
		"kind not ASCII":       func() error { _, err := NewReader(noIO{t}, size, 10, dek, Context{"b", "é"}); return err },
		"negative length":      func() error { _, err := NewReader(noIO{t}, size, -1, dek, testCtx); return err },
		"length over 2^40":     func() error { _, err := NewReader(noIO{t}, size, MaxPlaintext+1, dek, testCtx); return err },
		"zero key":             func() error { _, err := NewReader(noIO{t}, size, 10, Key{}, testCtx); return err },
		"unwrap bad blob id":   func() error { _, err := UnwrapDEK(dek, make([]byte, 60), "a b", [16]byte{}, 1); return err },
	} {
		if err := try(); err == nil || errors.Is(err, ErrAuth) {
			t.Errorf("%s: %v, want a caller error", name, err)
		}
	}
	if _, err := NewReader(brokenSource{}, size, 10, dek, testCtx); !errors.Is(err, errOutage) || errors.Is(err, ErrAuth) {
		t.Errorf("source outage: %v, want it passed through", err)
	}
}

func TestZeroWriterRefused(t *testing.T) {
	for name, w := range map[string]*Writer{"zero": {}, "nil": nil} {
		if n, err := w.Write([]byte("x")); n != 0 || !errors.Is(err, errNoWriter) {
			t.Errorf("%s Write: %d %v", name, n, err)
		}
		if err := w.Close(); !errors.Is(err, errNoWriter) {
			t.Errorf("%s Close: %v", name, err)
		}
	}
}
