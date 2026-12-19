package vault

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"reflect"
	"strings"
	"testing"
)

// leaks reports whether s shows consecutive bytes of k in any common
// rendering: hex, spaced hex, 0x-prefixed, decimal, octal, binary, raw
// bytes. Three bytes are enough for the forms with a separator, which an
// address never has; the unseparated hex and binary forms need four,
// because %x, %v and %b of a pointer print its address as one run of
// digits and, with a randomised heap base, 16 bits (binary) or 24 bits
// (hex) of adjacent key bytes turn up in an address often enough to fail
// a run.
func leaks(s string, k []byte) bool {
	for i := 0; i+3 <= len(k); i++ {
		b := k[i : i+3]
		for _, n := range []string{
			fmt.Sprintf("% x", b), fmt.Sprintf("% X", b),
			fmt.Sprintf("%#x, %#x, %#x", b[0], b[1], b[2]), fmt.Sprintf("%#x %#x %#x", b[0], b[1], b[2]),
			fmt.Sprintf("%d %d %d", b[0], b[1], b[2]), fmt.Sprintf("%d, %d, %d", b[0], b[1], b[2]),
			fmt.Sprintf("%o %o %o", b[0], b[1], b[2]),
			// What fmt prints for bytes under %b: unpadded groups, one space apart.
			fmt.Sprintf("%b %b %b", b[0], b[1], b[2]),
			string(b), fmt.Sprintf("%q", b), fmt.Sprintf("%v", b), fmt.Sprintf("%#v", b),
		} {
			if strings.Contains(s, n) {
				return true
			}
		}
		if i+4 <= len(k) {
			c := k[i : i+4]
			if strings.Contains(s, fmt.Sprintf("%x", c)) || strings.Contains(s, fmt.Sprintf("%X", c)) ||
				strings.Contains(s, fmt.Sprintf("%08b%08b%08b%08b", c[0], c[1], c[2], c[3])) ||
				strings.Contains(s, fmt.Sprintf("%b %b %b %b", c[0], c[1], c[2], c[3])) {
				return true
			}
		}
	}
	return false
}

type nopWriter struct{ n int }

func (w *nopWriter) Write(p []byte) (int, error) { w.n += len(p); return len(p), nil }

// opaqueSrc keeps fmt from printing the whole object through the reader's
// source, which would only add ciphertext noise to the leak search.
type opaqueSrc struct {
	read func([]byte, int64) (int, error)
}

func (o opaqueSrc) ReadAt(p []byte, off int64) (int, error) { return o.read(p, off) }

type exported struct {
	K Key
	P *Key
	W *Writer
}
type unexp struct {
	k Key
	p *Key
	r *Reader
}

// TestVerifyNothingPrintsKeys formats every value that can hold key
// material with every letter verb and several flag combinations, through
// fmt, reflect.Value, encoding/json and both slog handlers. unsafe and
// spew-style walking are out of scope.
func TestVerifyNothingPrintsKeys(t *testing.T) {
	dek := testKey(0xa0)
	raw := bytes.Clone(dek.raw()[:])
	kek := testKey(0xd0)
	kekRaw := bytes.Clone(kek.raw()[:])
	w, kb, err := NewWriter(&nopWriter{}, kek, [16]byte{1}, 2, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(pattern(0, ChunkSize+10)) // one chunk sealed: window AEAD in the writer
	obj := seal(t, dek, testCtx, pattern(0, 2*ChunkSize), 0)
	r, err := NewReader(opaqueSrc{bytes.NewReader(obj).ReadAt}, int64(len(obj)), 2*ChunkSize, dek, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	r.ReadAt(make([]byte, 10), 0) // reader has an open window and a cached chunk
	kp := &dek
	vals := map[string]any{
		"Key": dek, "*Key": kp, "**Key": &kp, "Writer": *w, "*Writer": w, "*Reader": r,
		"KeyBlock": kb, "*KeyBlock": &kb,
		"exported": exported{dek, kp, w}, "*exported": &exported{dek, kp, w},
		"unexported": unexp{dek, kp, r}, "*unexported": &unexp{dek, kp, r},
		"[]Key": []Key{dek}, "map": map[string]Key{"k": dek}, "[]any": []any{dek, kp, w, r},
		"reflect Key": reflect.ValueOf(dek), "reflect *Key": reflect.ValueOf(kp),
		"reflect Reader": reflect.ValueOf(r).Elem(), "reflect Writer": reflect.ValueOf(w).Elem(),
		"chan/func nil": struct{ C chan Key }{},
		"Context+Key": struct {
			C Context
			K Key
		}{testCtx, dek},
		"error wrapping": fmt.Errorf("x: %w", errors.New("y")),
	}
	var verbs []string
	for c := 'a'; c <= 'z'; c++ {
		verbs = append(verbs, "%"+string(c), "%"+string(c-32))
	}
	verbs = append(verbs, "%+v", "%#v", "%+s", "%#s", "% x", "%#x", "%+q", "%#q", "%10v", "%-10v", "%.3v", "%08.3d", "%[1]v", "%*v", "%v%v")
	secrets := [][]byte{raw, kekRaw}
	check := func(what, s string) {
		for _, sec := range secrets {
			if leaks(s, sec) {
				t.Errorf("%s prints key bytes (key %x...): %.200q", what, sec[:2], s)
				return
			}
		}
	}
	for name, v := range vals {
		for _, vb := range verbs {
			func() {
				defer func() { recover() }() // a bad verb or a wrong arg count is not a leak
				check(name+" "+vb, fmt.Sprintf(vb, v, v))
			}()
		}
		check(name+" Sprint", fmt.Sprint(v))
		check(name+" Sprintln", fmt.Sprintln(v, v))
		if j, err := json.Marshal(v); err == nil {
			check(name+" json", string(j))
		}
		for _, h := range []func(io.Writer) slog.Handler{
			func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) },
			func(w io.Writer) slog.Handler { return slog.NewTextHandler(w, nil) },
		} {
			var b bytes.Buffer
			slog.New(h(&b)).Info("m", "v", v, slog.Any("a", v), slog.Group("g", "v", v))
			check(name+" slog", b.String())
		}
	}
	// Errors from every exported call that takes a key.
	var errs []error
	collect := func(err error) { errs = append(errs, err) }
	_, _, e := NewWriter(io.Discard, Key{}, [16]byte{}, 1, testCtx)
	collect(e)
	_, _, e = NewWriter(io.Discard, kek, [16]byte{}, 1, Context{"bad id", "k"})
	collect(e)
	_, e = NewReader(bytes.NewReader(obj), int64(len(obj)), 2*ChunkSize, testKey(1), testCtx)
	collect(e)
	_, e = open(obj, 2*ChunkSize, testKey(1), testCtx)
	collect(e)
	_, e = NewReader(bytes.NewReader(obj), int64(len(obj)), 7, dek, testCtx)
	collect(e)
	_, e = UnwrapDEK(kek, kb.WrappedDEK[:], "other", [16]byte{1}, 2)
	collect(e)
	_, e = UnwrapDEK(Key{}, kb.WrappedDEK[:], "other", [16]byte{1}, 2)
	collect(e)
	_, e = UnwrapKEK(dek, make([]byte, 60), [16]byte{}, 1, [16]byte{})
	collect(e)
	_, e = WrapKEK(Key{}, kek, [16]byte{}, 1, [16]byte{})
	collect(e)
	_, e = KeyFromBytes(raw[:5])
	collect(e)
	_, e = KeyFromBytes(make([]byte, 32))
	collect(e)
	collect(w.Close())
	_, e = w.Write([]byte{1})
	collect(e)
	_, e = ParseKeyBlock(obj[:10])
	collect(e)
	for i, e := range errs {
		if e == nil { // a lazy open and a first Close succeed
			continue
		}
		check(fmt.Sprintf("error %d %q", i, e), e.Error())
		check(fmt.Sprintf("error %d %%#v", i), fmt.Sprintf("%#v %+v", e, e))
	}
}

// TestVerifyZeroSemantics: Zero on one copy invalidates all, twice is
// harmless, nothing panics on a dead key, and a writer or reader keeps
// working on its own copy, or refuses cleanly after Close.
func TestVerifyZeroSemantics(t *testing.T) {
	a := testKey(7)
	b, c := a, a
	pa := &a
	a.Zero()
	a.Zero()
	var z Key
	z.Zero()
	for name, k := range map[string]Key{"a": a, "copy b": b, "copy c": c, "*pa": *pa, "zero": z} {
		if k.valid() {
			t.Errorf("%s still valid after Zero", name)
		}
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%s: panic %v", name, p)
				}
			}()
			if _, _, err := NewWriter(io.Discard, k, [16]byte{}, 0, testCtx); !errors.Is(err, errNoKey) {
				t.Errorf("%s NewWriter: %v", name, err)
			}
			if _, err := UnwrapKEK(k, make([]byte, 60), [16]byte{}, 0, [16]byte{}); !errors.Is(err, errNoKey) {
				t.Errorf("%s UnwrapKEK: %v", name, err)
			}
			if _, err := UnwrapDEK(testKey(1), make([]byte, 60), "x", [16]byte{}, 0); !errors.Is(err, ErrAuth) {
				t.Errorf("good KEK, junk wrap: %v", err)
			}
			_ = fmt.Sprintf("%v %+v %#v", k, k, k)
		}()
	}
	// A key that was NewKey'd is valid and independent of a zeroed one.
	n1, n2 := NewKey(), NewKey()
	if !n1.valid() || n1.equal(n2) {
		t.Error("NewKey: invalid or repeated")
	}
	// Writer: caller's KEK zeroed mid-object does not matter; Close ends use.
	kek := testKey(9)
	var buf bytes.Buffer
	w, kb, err := NewWriter(&buf, kek, [16]byte{5}, 1, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	kek.Zero()
	if _, err := w.Write(pattern(0, ChunkSize+5)); err != nil {
		t.Fatalf("write after the caller zeroed the KEK: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	size := buf.Len()
	if _, err := w.Write([]byte{1}); err == nil {
		t.Error("Write after Close")
	}
	if err := w.Close(); err == nil {
		t.Error("second Close")
	}
	if _, err := w.Write(nil); err == nil {
		t.Error("empty Write after Close")
	}
	if buf.Len() != size {
		t.Error("closed writer wrote")
	}
	if kb.WrappedDEK == ([WrappedKeySize]byte{}) {
		t.Error("empty key block returned")
	}
	// Reader keeps its private copy when the caller zeroes theirs.
	dek := testKey(11)
	obj := seal(t, dek, testCtx, pattern(0, 3*ChunkSize), 0)
	r, err := NewReader(bytes.NewReader(obj), int64(len(obj)), 3*ChunkSize, dek, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	dek.Zero()
	p := make([]byte, 100)
	if _, err := r.ReadAt(p, 2*ChunkSize); err != nil || !bytes.Equal(p, pattern(2*ChunkSize, 100)) {
		t.Errorf("reader after caller Zero: %v", err)
	}
	if _, err := NewReader(bytes.NewReader(obj), int64(len(obj)), 3*ChunkSize, dek, testCtx); !errors.Is(err, errNoKey) {
		t.Errorf("new reader with a zeroed key: %v", err)
	}
}

// TestVerifyNoSharedDEKOrSalt: a few thousand objects from one KEK and
// one context share no DEK, salt or wrap nonce.
func TestVerifyNoSharedDEKOrSalt(t *testing.T) {
	kek := testKey(21)
	lib := [16]byte{3}
	salts, nonces, deks := map[string]bool{}, map[string]bool{}, map[string]bool{}
	const n = 4000
	for i := 0; i < n; i++ {
		var b bytes.Buffer
		w, kb, err := NewWriter(&b, kek, lib, 1, testCtx)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte{byte(i)})
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		dek, err := UnwrapDEK(kek, kb.WrappedDEK[:], testCtx.BlobID, lib, 1)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := open(b.Bytes(), 1, dek, testCtx); err != nil || got[0] != byte(i) {
			t.Fatalf("object %d: %v", i, err)
		}
		s, nn, d := string(b.Bytes()[16:48]), string(kb.WrappedDEK[:12]), string(dek.raw()[:])
		if salts[s] || nonces[nn] || deks[d] {
			t.Fatalf("object %d repeats a salt, wrap nonce or DEK", i)
		}
		salts[s], nonces[nn], deks[d] = true, true, true
	}
}

// TestVerifyEmptyObject: an empty object is refused at open for every
// wrong input and every changed byte outside the key block; the key block
// does not matter to a normal read; a non-empty object still opens lazily.
func TestVerifyEmptyObject(t *testing.T) {
	kek := testKey(31)
	var b bytes.Buffer
	w, kb, err := NewWriter(&b, kek, [16]byte{4}, 1, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	obj := b.Bytes()
	dek, _ := UnwrapDEK(kek, kb.WrappedDEK[:], testCtx.BlobID, [16]byte{4}, 1)
	opens := func(o []byte, plen int64, k Key, c Context) error {
		_, err := NewReader(bytes.NewReader(o), int64(len(o)), plen, k, c)
		return err
	}
	if err := opens(obj, 0, dek, testCtx); err != nil {
		t.Fatal(err)
	}
	for name, err := range map[string]error{
		"wrong key":       opens(obj, 0, testKey(99), testCtx),
		"wrong blob id":   opens(obj, 0, dek, Context{"zz", testCtx.Kind}),
		"wrong kind":      opens(obj, 0, dek, Context{testCtx.BlobID, "other"}),
		"length 1":        opens(obj, 1, dek, testCtx),
		"truncated":       opens(obj[:len(obj)-1], 0, dek, testCtx),
		"extended":        opens(append(bytes.Clone(obj), 0), 0, dek, testCtx),
		"short of header": opens(obj[:20], 0, dek, testCtx),
	} {
		if err != ErrAuth {
			t.Errorf("%s: %v, want ErrAuth", name, err)
		}
	}
	for i := range obj {
		for bit := 0; bit < 8; bit++ {
			bad := bytes.Clone(obj)
			bad[i] ^= 1 << bit
			err := opens(bad, 0, dek, testCtx)
			inKeyBlock := i >= HeaderSize && i < PreambleSize
			if inKeyBlock && err != nil {
				t.Fatalf("key block byte %d changed a normal read: %v", i, err)
			}
			if !inKeyBlock && err != ErrAuth {
				t.Fatalf("byte %d bit %d: %v, want ErrAuth", i, bit, err)
			}
		}
	}
	// Non-empty objects stay lazy: opening with a wrong key succeeds, the read fails.
	full := seal(t, dek, testCtx, pattern(0, 10), 0)
	r, err := NewReader(bytes.NewReader(full), int64(len(full)), 10, testKey(99), testCtx)
	if err != nil {
		t.Fatalf("non-empty open with the wrong key: %v", err)
	}
	if _, err := r.ReadAt(make([]byte, 1), 0); err != ErrAuth {
		t.Errorf("read with the wrong key: %v", err)
	}
	// Reading an empty reader yields EOF, not an error.
	er, _ := NewReader(bytes.NewReader(obj), int64(len(obj)), 0, dek, testCtx)
	if n, err := er.ReadAt(make([]byte, 4), 0); n != 0 || err != io.EOF {
		t.Errorf("empty read = %d, %v", n, err)
	}
}
