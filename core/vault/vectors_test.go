package vault

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// The vectors in testdata/vectors are what the Swift and TypeScript
// readers run; README.md documents their form. TestVectors regenerates
// them and fails on any byte of difference; -update rewrites them.
var update = flag.Bool("update", false, "rewrite testdata/vectors")

const vectorDir = "testdata/vectors"

type plaintextSpec struct {
	Hex     string `json:"hex,omitempty"`
	Pattern string `json:"pattern,omitempty"` // "mv1": byte i = (i*31 + 7) mod 256
	Length  int64  `json:"length"`
}

func (p plaintextSpec) reader() io.Reader {
	if p.Pattern == "" {
		b, _ := hex.DecodeString(p.Hex)
		return bytes.NewReader(b)
	}
	return &patternReader{n: p.Length}
}

func (p plaintextSpec) slice(off, n int64) []byte {
	if p.Pattern == "" {
		b, _ := hex.DecodeString(p.Hex)
		return b[off : off+n]
	}
	return pattern(off, n)
}

type windowKeyVec struct {
	Window uint64 `json:"window"`
	Key    string `json:"key"`
}

type rangeVec struct {
	Off        int64 `json:"off"`
	N          int64 `json:"n"`
	FirstChunk int64 `json:"first_chunk"`
	LastChunk  int64 `json:"last_chunk"`
	CipherOff  int64 `json:"cipher_off"`
	CipherLen  int64 `json:"cipher_len"`
}

type objectVec struct {
	Name             string         `json:"name"`
	DEK              string         `json:"dek"`
	Salt             string         `json:"salt"`
	BlobID           string         `json:"blob_id"`
	Kind             string         `json:"kind"`
	LibraryID        string         `json:"library_id"`
	KEKGeneration    uint32         `json:"kek_generation"`
	WrappedDEK       string         `json:"wrapped_dek"`
	Plaintext        plaintextSpec  `json:"plaintext"`
	Context          string         `json:"context"`
	Header           string         `json:"header"`
	WindowKeys       []windowKeyVec `json:"window_keys"`
	CiphertextSize   int64          `json:"ciphertext_size"`
	CiphertextSHA384 string         `json:"ciphertext_sha384"`
	Ciphertext       string         `json:"ciphertext,omitempty"`
	Ranges           []rangeVec     `json:"ranges"`
}

type editVec struct {
	Op     string `json:"op"` // flip, truncate, append, swap, splice
	Offset int64  `json:"offset,omitempty"`
	Mask   byte   `json:"mask,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Hex    string `json:"hex,omitempty"`
	A      int64  `json:"a,omitempty"`
	B      int64  `json:"b,omitempty"`
	Len    int64  `json:"len,omitempty"`
	From   string `json:"from,omitempty"`
	Src    int64  `json:"src,omitempty"`
}

type negativeVec struct {
	Name            string    `json:"name"`
	Base            string    `json:"base"`
	Edits           []editVec `json:"edits,omitempty"`
	PlaintextLength *int64    `json:"plaintext_length,omitempty"`
	BlobID          string    `json:"blob_id,omitempty"`
	Kind            string    `json:"kind,omitempty"`
	DEK             string    `json:"dek,omitempty"`
	ReadOff         int64     `json:"read_off"`
	ReadN           int64     `json:"read_n"`
	Expect          string    `json:"expect"` // "auth" or "ok"
}

type wrapVec struct {
	Name          string `json:"name"`
	Use           string `json:"use"` // "dek" or "kek"
	WrappingKey   string `json:"wrapping_key"`
	Key           string `json:"key,omitempty"`
	Nonce         string `json:"nonce,omitempty"`
	BlobID        string `json:"blob_id,omitempty"`
	LibraryID     string `json:"library_id"`
	KEKGeneration uint32 `json:"kek_generation"`
	RootKeyID     string `json:"root_key_id,omitempty"`
	AD            string `json:"ad,omitempty"`
	Wrapped       string `json:"wrapped"`
	Expect        string `json:"expect"` // "ok" or "auth"
}

type vectorFile[T any] struct {
	Format string `json:"format"`
	About  string `json:"about"`
	Cases  []T    `json:"cases"`
}

func seq(start byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = start + byte(i)
	}
	return b
}

func keyOf(h string) Key {
	b, _ := hex.DecodeString(h)
	k, _ := KeyFromBytes(b)
	return k
}

func hexKey(k Key) string { return hex.EncodeToString(k.raw()[:]) }

var (
	vecKEK     = seq(0x40, 32)
	vecRoot    = seq(0x60, 32)
	vecDEK     = seq(0x00, 32)
	vecLibrary = [16]byte{0x5a, 0x0b, 0x6f, 0x1e, 0x2d, 0x3c, 0x4b, 0x8a, 0x99, 0xa8, 0xb7, 0xc6, 0xd5, 0xe4, 0xf3, 0x02}
	vecRootID  = [16]byte(seq(0xe0, 16))
)

const maxCiphertextHex = 4096

type objectSpec struct {
	name, blobID, kind string
	plaintext          plaintextSpec
}

func objectSpecs() []objectSpec {
	mv1 := func(n int64) plaintextSpec { return plaintextSpec{Pattern: "mv1", Length: n} }
	const c = ChunkSize
	return []objectSpec{
		{"empty", "11111111-1111-4111-8111-111111111100", "original", mv1(0)},
		{"one byte", "11111111-1111-4111-8111-111111111101", "original", mv1(1)},
		{"hello", "11111111-1111-4111-8111-111111111102", "subtitle", plaintextSpec{Hex: hex.EncodeToString([]byte("hello")), Length: 5}},
		{"100 bytes", "11111111-1111-4111-8111-111111111103", "artwork", mv1(100)},
		{"C-1", "11111111-1111-4111-8111-111111111104", "original", mv1(c - 1)},
		{"C", "11111111-1111-4111-8111-111111111105", "original", mv1(c)},
		{"C+1", "11111111-1111-4111-8111-111111111106", "original", mv1(c + 1)},
		{"2C", "11111111-1111-4111-8111-111111111107", "original", mv1(2 * c)},
		{"3C+5", "11111111-1111-4111-8111-111111111108", "rendition", mv1(3*c + 5)},
		{"1024C", "11111111-1111-4111-8111-111111111109", "original", mv1(WindowChunks * c)},
		{"1024C+1", "11111111-1111-4111-8111-11111111110a", "original", mv1(WindowChunks*c + 1)},
	}
}

func saltFor(name string) [SaltSize]byte {
	h := sha512.Sum384([]byte("vector salt " + name))
	return [SaltSize]byte(h[:SaltSize])
}

// encryptVec writes the vector's object to dst with its fixed salt and
// key block.
func encryptVec(dst io.Writer, v objectVec) error {
	lib, _ := hex.DecodeString(v.LibraryID)
	w, _ := hex.DecodeString(v.WrappedDEK)
	salt, _ := hex.DecodeString(v.Salt)
	kb := KeyBlock{LibraryID: [16]byte(lib), KEKGeneration: v.KEKGeneration, WrappedDEK: [WrappedKeySize]byte(w)}
	wr, err := newWriter(dst, keyOf(v.DEK), Context{v.BlobID, v.Kind}, kb, [SaltSize]byte(salt))
	if err != nil {
		return err
	}
	if _, err := io.CopyBuffer(wr, v.Plaintext.reader(), make([]byte, 50000)); err != nil {
		return err
	}
	return wr.Close()
}

func buildObjectVec(s objectSpec) (objectVec, error) {
	dek := keyOf(hex.EncodeToString(vecDEK))
	salt := saltFor(s.name)
	c := Context{s.blobID, s.kind}
	ad, err := dekAD(s.blobID, vecLibrary, 1)
	if err != nil {
		return objectVec{}, err
	}
	wrapped, err := wrapKey(keyOf(hex.EncodeToString(vecKEK)), dek, ad, [NonceSize]byte(seq(0xc0, NonceSize)))
	if err != nil {
		return objectVec{}, err
	}
	l := s.plaintext.Length
	size, _ := CiphertextSize(l)
	v := objectVec{
		Name: s.name, DEK: hexKey(dek), Salt: hex.EncodeToString(salt[:]), BlobID: s.blobID, Kind: s.kind,
		LibraryID: hex.EncodeToString(vecLibrary[:]), KEKGeneration: 1, WrappedDEK: hex.EncodeToString(wrapped[:]),
		Plaintext: s.plaintext, Context: hex.EncodeToString(c.bytes()), Header: hex.EncodeToString(headerBytes(salt)),
		CiphertextSize: size, Ranges: []rangeVec{},
	}
	for w := uint64(0); w <= uint64((chunkCount(l)-1)>>windowLog2); w++ {
		k, err := windowKey(dek, salt, c.bytes(), w)
		if err != nil {
			return objectVec{}, err
		}
		v.WindowKeys = append(v.WindowKeys, windowKeyVec{Window: w, Key: hexKey(k)})
	}
	h := sha512.New384()
	var small bytes.Buffer
	dst := io.Writer(h)
	if size <= maxCiphertextHex {
		dst = io.MultiWriter(h, &small)
	}
	if err := encryptVec(dst, v); err != nil {
		return objectVec{}, err
	}
	v.CiphertextSHA384 = hex.EncodeToString(h.Sum(nil))
	if size <= maxCiphertextHex {
		v.Ciphertext = hex.EncodeToString(small.Bytes())
	}
	var ranges [][2]int64
	if l > 0 {
		ranges = append(ranges, [2]int64{0, 1}, [2]int64{l - 1, 1}, [2]int64{0, l})
	}
	if l > ChunkSize {
		ranges = append(ranges, [2]int64{ChunkSize - 1, 2}, [2]int64{ChunkSize, 1})
	}
	if l > WindowChunks*ChunkSize {
		ranges = append(ranges, [2]int64{WindowChunks*ChunkSize - 1, 2})
	}
	for _, r := range ranges {
		sp, err := SpanOf(l, r[0], r[1])
		if err != nil {
			return objectVec{}, err
		}
		v.Ranges = append(v.Ranges, rangeVec{r[0], r[1], sp.FirstChunk, sp.LastChunk, sp.CipherOff, sp.CipherLen})
	}
	return v, nil
}

func i64(n int64) *int64 { return &n }

func negativeVecs(objs map[string]objectVec) ([]negativeVec, error) {
	const c = ChunkSize
	const f = sealedChunkSize
	chunk := func(i int64) int64 { return PreambleSize + i*f }
	// The empty final chunk a broken writer would have added after chunk
	// 0 of "C+1" (sealed with index 1 and the final flag, no plaintext).
	b := objs["C+1"]
	salt, _ := hex.DecodeString(b.Salt)
	ctx, _ := hex.DecodeString(b.Context)
	aead, err := windowAEAD(keyOf(b.DEK), [SaltSize]byte(salt), ctx, 0)
	if err != nil {
		return nil, err
	}
	nonce := chunkNonce(1, true)
	emptyFinal := aead.Seal(nil, nonce[:], nil, nil)

	n := []negativeVec{
		{Name: "flipped body byte in chunk 0", Base: "3C+5", Edits: []editVec{{Op: "flip", Offset: chunk(0) + 7, Mask: 0x01}}, ReadN: 1},
		{Name: "flipped tag of the final chunk", Base: "3C+5", Edits: []editVec{{Op: "flip", Offset: chunk(3) + 5 + 15, Mask: 0x80}}, ReadOff: 3 * c, ReadN: 5},
		{Name: "chunks 0 and 1 swapped", Base: "3C+5", Edits: []editVec{{Op: "swap", A: chunk(0), B: chunk(1), Len: f}}, ReadN: 1},
		{Name: "chunk 1 from another object under the same DEK", Base: "3C+5", Edits: []editVec{{Op: "splice", From: "2C", Src: chunk(0), Offset: chunk(1), Len: f}}, ReadOff: c, ReadN: 1},
		{Name: "truncated at a chunk boundary, length claimed to match", Base: "2C", Edits: []editVec{{Op: "truncate", Size: chunk(1)}}, PlaintextLength: i64(c), ReadN: c},
		{Name: "truncated mid-chunk", Base: "2C", Edits: []editVec{{Op: "truncate", Size: chunk(1) + 100}}, ReadN: 1},
		{Name: "extra chunk after the final", Base: "C", Edits: []editVec{{Op: "splice", From: "2C", Src: chunk(1), Offset: chunk(1), Len: f}}, PlaintextLength: i64(2 * c), ReadN: 1},
		{Name: "empty final chunk appended", Base: "C+1", Edits: []editVec{{Op: "truncate", Size: chunk(1)}, {Op: "append", Hex: hex.EncodeToString(emptyFinal)}}, PlaintextLength: i64(c), ReadN: c},
		{Name: "another blob id", Base: "100 bytes", BlobID: objs["one byte"].BlobID, ReadN: 100},
		{Name: "another kind", Base: "100 bytes", Kind: "original", ReadN: 100},
		{Name: "another DEK", Base: "100 bytes", DEK: hex.EncodeToString(vecKEK), ReadN: 100},
		{Name: "flipped salt byte", Base: "100 bytes", Edits: []editVec{{Op: "flip", Offset: 40, Mask: 0x01}}, ReadN: 100},
		{Name: "length -1", Base: "2C", PlaintextLength: i64(2*c - 1), ReadN: 1},
		{Name: "length +1", Base: "2C", PlaintextLength: i64(2*c + 1), ReadN: 1},
		{Name: "length -C", Base: "2C", PlaintextLength: i64(c), ReadN: 1},
		{Name: "length +C", Base: "2C", PlaintextLength: i64(3 * c), ReadN: 1},
		{Name: "flipped chunk 1, read within chunk 0", Base: "3C+5", Edits: []editVec{{Op: "flip", Offset: chunk(1) + 9, Mask: 0x04}}, ReadOff: c - 10, ReadN: 10, Expect: "ok"},
		{Name: "flipped chunk 1, read into chunk 1", Base: "3C+5", Edits: []editVec{{Op: "flip", Offset: chunk(1) + 9, Mask: 0x04}}, ReadOff: c - 10, ReadN: 11},
		{Name: "flipped key block byte (normal reads skip it)", Base: "100 bytes", Edits: []editVec{{Op: "flip", Offset: HeaderSize + 30, Mask: 0x01}}, ReadN: 100, Expect: "ok"},
	}
	for i := int64(0); i < paramsSize; i++ {
		n = append(n, negativeVec{Name: fmt.Sprintf("header byte %d flipped", i), Base: "100 bytes", Edits: []editVec{{Op: "flip", Offset: i, Mask: 0x01}}, ReadN: 100})
	}
	// The empty object's one chunk authenticates it too.
	n = append(n,
		negativeVec{Name: "empty object, another DEK", Base: "empty", DEK: hex.EncodeToString(vecKEK)},
		negativeVec{Name: "empty object, another blob id", Base: "empty", BlobID: objs["one byte"].BlobID},
		negativeVec{Name: "empty object, another kind", Base: "empty", Kind: "artwork"},
		negativeVec{Name: "empty object, flipped tag", Base: "empty", Edits: []editVec{{Op: "flip", Offset: PreambleSize + 3, Mask: 0x01}}},
		negativeVec{Name: "empty object, flipped salt byte", Base: "empty", Edits: []editVec{{Op: "flip", Offset: 20, Mask: 0x01}}},
	)
	for i := range n {
		if n[i].Expect == "" {
			n[i].Expect = "auth"
		}
	}
	return n, nil
}

func wrapVecs() ([]wrapVec, error) {
	kek, dek, root := keyOf(hex.EncodeToString(vecKEK)), keyOf(hex.EncodeToString(vecDEK)), keyOf(hex.EncodeToString(vecRoot))
	nonce := [NonceSize]byte(seq(0xc0, NonceSize))
	const blob = "11111111-1111-4111-8111-111111111103"
	dad, err := dekAD(blob, vecLibrary, 1)
	if err != nil {
		return nil, err
	}
	dw, err := wrapKey(kek, dek, dad, nonce)
	if err != nil {
		return nil, err
	}
	kad := kekAD(vecLibrary, 1, vecRootID)
	kw, err := wrapKey(root, kek, kad, nonce)
	if err != nil {
		return nil, err
	}
	lib, rid := hex.EncodeToString(vecLibrary[:]), hex.EncodeToString(vecRootID[:])
	d := wrapVec{Name: "DEK under a library KEK", Use: "dek", WrappingKey: hexKey(kek), Key: hexKey(dek), Nonce: hex.EncodeToString(nonce[:]),
		BlobID: blob, LibraryID: lib, KEKGeneration: 1, AD: hex.EncodeToString(dad), Wrapped: hex.EncodeToString(dw[:]), Expect: "ok"}
	k := wrapVec{Name: "library KEK under the root wrapping key", Use: "kek", WrappingKey: hexKey(root), Key: hexKey(kek), Nonce: hex.EncodeToString(nonce[:]),
		LibraryID: lib, KEKGeneration: 1, RootKeyID: rid, AD: hex.EncodeToString(kad), Wrapped: hex.EncodeToString(kw[:]), Expect: "ok"}
	neg := func(base wrapVec, name string, f func(*wrapVec)) wrapVec {
		v := base
		v.Name, v.Key, v.Nonce, v.AD, v.Expect = name, "", "", "", "auth"
		f(&v)
		return v
	}
	flipped := bytes.Clone(dw[:])
	flipped[20] ^= 1
	otherLib := hex.EncodeToString(seq(0x01, 16))
	return []wrapVec{d, k,
		neg(d, "DEK: another blob id", func(v *wrapVec) { v.BlobID = "11111111-1111-4111-8111-111111111104" }),
		neg(d, "DEK: another library", func(v *wrapVec) { v.LibraryID = otherLib }),
		neg(d, "DEK: another KEK generation", func(v *wrapVec) { v.KEKGeneration = 2 }),
		neg(d, "DEK: another KEK", func(v *wrapVec) { v.WrappingKey = hexKey(root) }),
		neg(d, "DEK: flipped ciphertext byte", func(v *wrapVec) { v.Wrapped = hex.EncodeToString(flipped) }),
		neg(d, "DEK: 59 bytes", func(v *wrapVec) { v.Wrapped = hex.EncodeToString(dw[:59]) }),
		neg(k, "KEK: another library", func(v *wrapVec) { v.LibraryID = otherLib }),
		neg(k, "KEK: another generation", func(v *wrapVec) { v.KEKGeneration = 2 }),
		neg(k, "KEK: another root key id", func(v *wrapVec) { v.RootKeyID = otherLib }),
		neg(k, "KEK: another wrapping key", func(v *wrapVec) { v.WrappingKey = hexKey(kek) }),
	}, nil
}

func encodeVectors(t *testing.T) map[string][]byte {
	t.Helper()
	var objs []objectVec
	byName := map[string]objectVec{}
	for _, s := range objectSpecs() {
		v, err := buildObjectVec(s)
		if err != nil {
			t.Fatal(err)
		}
		objs = append(objs, v)
		byName[v.Name] = v
	}
	negs, err := negativeVecs(byName)
	if err != nil {
		t.Fatal(err)
	}
	wraps, err := wrapVecs()
	if err != nil {
		t.Fatal(err)
	}
	enc := func(v any) []byte {
		b, err := json.MarshalIndent(v, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		return append(b, '\n')
	}
	return map[string][]byte{
		"object.json":          enc(vectorFile[objectVec]{"MVOB v1", "Objects: encrypt plaintext with dek, salt, blob_id, kind and the key block; expect header, window_keys, ciphertext_size, ciphertext_sha384 (and ciphertext when small) and each range's chunks. See core/vault/README.md.", objs}),
		"object-negative.json": enc(vectorFile[negativeVec]{"MVOB v1", "Each case: the object named by base in object.json, edits applied in order, then a reader opened with the case's overrides (plaintext_length, blob_id, kind, dek) reading read_n bytes at read_off. expect auth: the open or the read fails with the authentication error; ok: it returns the base plaintext's bytes.", negs}),
		"wrap.json":            enc(vectorFile[wrapVec]{"MVWK v1", "ok: wrap key under wrapping_key with nonce gives ad and wrapped, and unwrap returns key. auth: unwrap of wrapped with these fields fails.", wraps}),
	}
}

func TestVectors(t *testing.T) {
	if testing.Short() {
		t.Skip("encrypts 128 MiB")
	}
	files := encodeVectors(t)
	for name, b := range files {
		path := filepath.Join(vectorDir, name)
		if *update {
			if err := os.MkdirAll(vectorDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, b, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		disk, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("%v (run go test -run TestVectors -update)", err)
		}
		if !bytes.Equal(disk, b) {
			t.Errorf("%s differs from what the code produces", path)
		}
	}
}

func readVectors[T any](t *testing.T, name string) []T {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(vectorDir, name))
	if err != nil {
		t.Fatal(err)
	}
	var f vectorFile[T]
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Cases) == 0 {
		t.Fatalf("%s has no cases", name)
	}
	return f.Cases
}

func materialize(t *testing.T, v objectVec) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := encryptVec(&b, v); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// TestVectorFiles runs the files the way another platform's reader
// would: through the public API, from the JSON alone.
func TestVectorFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("encrypts 128 MiB")
	}
	objs := readVectors[objectVec](t, "object.json")
	byName := map[string]objectVec{}
	for _, v := range objs {
		byName[v.Name] = v
		size, err := CiphertextSize(v.Plaintext.Length)
		if err != nil || size != v.CiphertextSize {
			t.Errorf("%s: CiphertextSize = %d, %v", v.Name, size, err)
		}
		for _, r := range v.Ranges {
			sp, err := SpanOf(v.Plaintext.Length, r.Off, r.N)
			if err != nil || sp != (Span{r.FirstChunk, r.LastChunk, r.CipherOff, r.CipherLen}) {
				t.Errorf("%s: SpanOf(%d, %d) = %+v, %v", v.Name, r.Off, r.N, sp, err)
			}
		}
		// Encrypt to a file, check the digest, then read every range back.
		f, err := os.Create(filepath.Join(t.TempDir(), "obj"))
		if err != nil {
			t.Fatal(err)
		}
		h := sha512.New384()
		if err := encryptVec(io.MultiWriter(f, h), v); err != nil {
			t.Fatal(err)
		}
		if got := hex.EncodeToString(h.Sum(nil)); got != v.CiphertextSHA384 {
			t.Errorf("%s: ciphertext SHA-384 %s", v.Name, got)
		}
		var src io.ReaderAt = f
		if v.Ciphertext != "" {
			b, _ := hex.DecodeString(v.Ciphertext)
			src = bytes.NewReader(b)
			if sum := sha512.Sum384(b); hex.EncodeToString(sum[:]) != v.CiphertextSHA384 {
				t.Errorf("%s: ciphertext and its SHA-384 disagree", v.Name)
			}
		}
		hdr := make([]byte, PreambleSize)
		if _, err := src.ReadAt(hdr, 0); err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(hdr[:HeaderSize]) != v.Header {
			t.Errorf("%s: header differs", v.Name)
		}
		kb, err := ParseKeyBlock(hdr)
		if err != nil || hex.EncodeToString(kb.WrappedDEK[:]) != v.WrappedDEK || hex.EncodeToString(kb.LibraryID[:]) != v.LibraryID || kb.KEKGeneration != v.KEKGeneration {
			t.Errorf("%s: key block %+v, %v", v.Name, kb, err)
		}
		dek, err := UnwrapDEK(keyOf(hex.EncodeToString(vecKEK)), kb.WrappedDEK[:], v.BlobID, kb.LibraryID, kb.KEKGeneration)
		if err != nil || hexKey(dek) != v.DEK {
			t.Errorf("%s: key block does not unwrap to the DEK: %v", v.Name, err)
		}
		r, err := NewReader(src, v.CiphertextSize, v.Plaintext.Length, keyOf(v.DEK), Context{v.BlobID, v.Kind})
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		for _, rg := range v.Ranges {
			p := make([]byte, rg.N)
			if n, err := r.ReadAt(p, rg.Off); err != nil && !(err == io.EOF && n == len(p)) {
				t.Fatalf("%s: read %d+%d: %v", v.Name, rg.Off, rg.N, err)
			}
			if !bytes.Equal(p, v.Plaintext.slice(rg.Off, rg.N)) {
				t.Errorf("%s: read %d+%d: wrong bytes", v.Name, rg.Off, rg.N)
			}
		}
		f.Close()
	}

	for _, nv := range readVectors[negativeVec](t, "object-negative.json") {
		base := byName[nv.Base]
		obj := materialize(t, base)
		for _, e := range nv.Edits {
			switch e.Op {
			case "flip":
				obj[e.Offset] ^= e.Mask
			case "truncate":
				obj = obj[:e.Size]
			case "append":
				b, _ := hex.DecodeString(e.Hex)
				obj = append(obj, b...)
			case "swap":
				a := bytes.Clone(obj[e.A : e.A+e.Len])
				copy(obj[e.A:], obj[e.B:e.B+e.Len])
				copy(obj[e.B:], a)
			case "splice":
				from := materialize(t, byName[e.From])
				if need := e.Offset + e.Len; int64(len(obj)) < need {
					obj = append(obj, make([]byte, need-int64(len(obj)))...)
				}
				copy(obj[e.Offset:], from[e.Src:e.Src+e.Len])
			default:
				t.Fatalf("%s: unknown op %q", nv.Name, e.Op)
			}
		}
		plen, c, dek := base.Plaintext.Length, Context{base.BlobID, base.Kind}, keyOf(base.DEK)
		if nv.PlaintextLength != nil {
			plen = *nv.PlaintextLength
		}
		if nv.BlobID != "" {
			c.BlobID = nv.BlobID
		}
		if nv.Kind != "" {
			c.Kind = nv.Kind
		}
		if nv.DEK != "" {
			dek = keyOf(nv.DEK)
		}
		p := make([]byte, nv.ReadN)
		r, err := NewReader(bytes.NewReader(obj), int64(len(obj)), plen, dek, c)
		if err == nil {
			_, err = r.ReadAt(p, nv.ReadOff)
			if err == io.EOF && nv.ReadOff+nv.ReadN == plen {
				err = nil
			}
		}
		switch nv.Expect {
		case "auth":
			if !errors.Is(err, ErrAuth) {
				t.Errorf("%s: %v, want ErrAuth", nv.Name, err)
			}
		case "ok":
			if err != nil || !bytes.Equal(p, base.Plaintext.slice(nv.ReadOff, nv.ReadN)) {
				t.Errorf("%s: %v, want the plaintext", nv.Name, err)
			}
		default:
			t.Fatalf("%s: unknown expectation %q", nv.Name, nv.Expect)
		}
	}

	for _, wv := range readVectors[wrapVec](t, "wrap.json") {
		wrapped, _ := hex.DecodeString(wv.Wrapped)
		lib, _ := hex.DecodeString(wv.LibraryID)
		rid, _ := hex.DecodeString(wv.RootKeyID)
		var k Key
		var err error
		if wv.Use == "dek" {
			k, err = UnwrapDEK(keyOf(wv.WrappingKey), wrapped, wv.BlobID, [16]byte(lib), wv.KEKGeneration)
		} else {
			k, err = UnwrapKEK(keyOf(wv.WrappingKey), wrapped, [16]byte(lib), wv.KEKGeneration, [16]byte(rid))
		}
		switch wv.Expect {
		case "ok":
			if err != nil || hexKey(k) != wv.Key {
				t.Errorf("%s: %v", wv.Name, err)
			}
		case "auth":
			if !errors.Is(err, ErrAuth) {
				t.Errorf("%s: %v, want ErrAuth", wv.Name, err)
			}
		default:
			t.Fatalf("%s: unknown expectation %q", wv.Name, wv.Expect)
		}
	}
}
