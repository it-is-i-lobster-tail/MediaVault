package vault

import (
	"bytes"
	"crypto/sha512"
	"encoding/hex"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/cryptotest"
)

// exportedAPI lists every exported function and method of the package
// that returns a value, as "Name" or "Recv.Name", read from the source.
func exportedAPI(t *testing.T) []string {
	t.Helper()
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	fset := token.NewFileSet()
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		af, err := parser.ParseFile(fset, f, src, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range af.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || !fd.Name.IsExported() || fd.Type.Results == nil {
				continue
			}
			name := fd.Name.Name
			if fd.Recv != nil {
				rt := fd.Recv.List[0].Type
				if st, ok := rt.(*ast.StarExpr); ok {
					rt = st.X
				}
				id, ok := rt.(*ast.Ident)
				if !ok || !id.IsExported() {
					continue
				}
				name = id.Name + "." + name
			}
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// leakWindow is the run of consecutive key bytes the walk looks for.
// Three bytes would be 2^-24 per position: against the random bytes the
// results print (tags, wraps, a generated key file) in a few dozen forms,
// that is several chance matches a run. Four bytes make a chance match
// rarer than one in fifty runs, and crypto/rand is seeded, so a run that
// passes keeps passing; every real leak of a key prints far more.
const leakWindow = 4

// windowNeedles are every leakWindow consecutive bytes of b, in the forms
// fmt and the encoders print bytes in, plus b whole in base64. Raw bytes
// that are all printable would match ordinary text, so they are left
// out; the fixed test keys are high bytes.
func windowNeedles(b []byte) []string {
	var n []string
	for i := 0; i+leakWindow <= len(b); i++ {
		w := b[i : i+leakWindow]
		if slices.ContainsFunc(w, func(c byte) bool { return c < 0x20 || c > 0x7e }) {
			n = append(n, string(w))
		}
		dec := make([]string, len(w))
		for j, c := range w {
			dec[j] = fmt.Sprint(c)
		}
		n = append(n, hex.EncodeToString(w), strings.ToUpper(hex.EncodeToString(w)), fmt.Sprintf("% x", w),
			strings.Join(dec, " "), strings.Join(dec, ","), strings.Join(dec, ", "))
	}
	return append(n, b64(b))
}

// keyLeakNeedles covers a key's bytes and the HMAC pads derived from it
// (key XOR 0x36 and 0x5c), the form a keyed hash.Hash prints them in.
func keyLeakNeedles(keys ...Key) []string {
	var n []string
	for _, k := range keys {
		raw := k.raw()[:]
		n = append(n, windowNeedles(raw)...)
		for _, pad := range []byte{0x36, 0x5c} {
			x := bytes.Clone(raw)
			for i := range x {
				x[i] ^= pad
			}
			n = append(n, windowNeedles(x)...)
		}
	}
	return n
}

// TestEveryResultNeverPrinted calls every exported function and method
// that returns a value and prints each result as the other printing
// tests do, looking for any leakWindow consecutive bytes of every key in
// play, and of the HMAC pads made from them, and for the plaintext. A new exported function fails the test until it is listed
// here, so a result that carries key material (a keyed hash, a struct
// with a key or plaintext in it) cannot slip out unprinted.
func TestEveryResultNeverPrinted(t *testing.T) {
	cryptotest.SetGlobalRandom(t, 39)
	kek := testKey(0xa0)
	rootA, rootB, server := seq(0x81, 32), seq(0xb0, 32), seq(0xd0, 32)
	keyText := keyFileHeader + "\nroot " + b64(rootA) + "\nroot " + b64(rootB) + "\nserver " + b64(server) + "\n"
	kr, err := ParseKeyFile([]byte(keyText))
	if err != nil {
		t.Fatal(err)
	}
	keyPath := writeKeyFile(t, t.TempDir(), 0o600, []byte(keyText))
	marker := []byte("PLAINTEXT-MARKER-0123456789")

	var obj bytes.Buffer
	w, kb, err := NewWriter(&obj, kek, testKB.LibraryID, testKB.KEKGeneration, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	w.Write(marker) // pending in the writer while it is printed
	dek, err := UnwrapDEK(kek, kb.WrappedDEK[:], testCtx.BlobID, kb.LibraryID, kb.KEKGeneration)
	if err != nil {
		t.Fatal(err)
	}
	sealed := testKey(0x90)
	sealedObj := seal(t, sealed, testCtx, marker, 0)
	r, err := NewReader(bytes.NewReader(sealedObj), int64(len(sealedObj)), int64(len(marker)), sealed, testCtx)
	if err != nil {
		t.Fatal(err)
	}
	r.ReadAt(make([]byte, 4), 0) // the reader now holds the chunk's plaintext
	wrapped, rootID, _ := kr.WrapLibraryKey(kek, testKB.LibraryID, 1)
	fromBytes, _ := KeyFromBytes(seq(0xc0, 32))
	newKey := NewKey()

	derived := map[string]func() (Key, error){
		"Keyring.AuthCodeKey": kr.AuthCodeKey, "Keyring.URLSigningKey": kr.URLSigningKey, "Keyring.SyncCursorKey": kr.SyncCursorKey,
		"Keyring.CoreTicketKey": kr.CoreTicketKey, "Keyring.CoreAudienceTicketKey": kr.CoreAudienceTicketKey,
		"Keyring.EdgeTicketKey": func() (Key, error) { return kr.EdgeTicketKey("edge-1") },
	}
	keys := []Key{kek, dek, sealed, fromBytes, newKey, kr.m.server}
	for _, rk := range kr.m.roots {
		keys = append(keys, rk.wrap)
	}
	for _, raw := range [][]byte{rootA, rootB, server} {
		k, _ := KeyFromBytes(raw)
		keys = append(keys, k)
	}
	results := map[string][]any{}
	for name, f := range derived {
		k, err := f()
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
		results[name] = []any{k, err}
	}
	call := func(name string, vs ...any) { results[name] = vs }
	call("CiphertextSize", must2(CiphertextSize(10)))
	call("PlaintextSize", must2(PlaintextSize(200)))
	call("GenerateKeyFile", GenerateKeyFile())
	call("NewWriter", w, kb, err)
	call("WrapKEK", must2(WrapKEK(kek, dek, testKB.LibraryID, 1, rootID)))
	call("Context.Validate", testCtx.Validate())
	call("KeyFromBytes", fromBytes)
	call("NewKey", newKey)
	call("UnwrapDEK", dek)
	call("UnwrapKEK", must2(UnwrapKEK(kr.m.roots[0].wrap, wrapped[:], testKB.LibraryID, 1, rootID)))
	call("Key.String", kek.String())
	call("Key.GoString", kek.GoString())
	call("Key.MAC", must2(kek.MAC(sha512.New384, marker)))
	call("ParseKeyBlock", must2(ParseKeyBlock(obj.Bytes()[:128])))
	call("LoadKeyFile", must2(LoadKeyFile(keyPath)))
	call("ParseKeyFile", kr)
	call("Keyring.HasRoot", kr.HasRoot(rootID))
	call("Keyring.RootKeyID", kr.RootKeyID())
	call("Keyring.String", kr.String())
	call("Keyring.GoString", kr.GoString())
	call("Keyring.UnwrapLibraryKey", must2(kr.UnwrapLibraryKey(wrapped[:], testKB.LibraryID, 1, rootID)))
	call("Keyring.WrapLibraryKey", wrapped, rootID)
	call("NewReader", r)
	call("Reader.ReadAt", must2(r.ReadAt(make([]byte, 4), 0)))
	call("Reader.Size", r.Size())
	call("Reader.String", r.String())
	call("Reader.GoString", r.GoString())
	call("SpanOf", must2(SpanOf(10, 0, 5)))
	call("Writer.Write", must2(w.Write(nil)))
	call("Writer.String", w.String())
	call("Writer.GoString", w.GoString())

	api := exportedAPI(t)
	for _, name := range api {
		if name == "Writer.Close" {
			continue // called last, below
		}
		if _, ok := results[name]; !ok {
			t.Errorf("%s returns a value but is not called here: add it", name)
		}
	}
	for name := range results {
		if !slices.Contains(api, name) {
			t.Errorf("%s is called here but is not an exported function returning a value", name)
		}
	}

	needles := append(keyLeakNeedles(keys...), string(marker), hex.EncodeToString(marker), b64(marker))
	values := map[string]any{}
	for name, vs := range results {
		for i, v := range vs {
			values[fmt.Sprintf("%s result %d", name, i)] = v
		}
		values[name+" results"] = vs
	}
	type holder struct {
		w *Writer
		v Writer
		r *Reader
	}
	values["unexported fields"] = holder{w, *w, r}
	checkNeverPrinted(t, needles, values)
	values = map[string]any{"Writer.Close": w.Close()}
	checkNeverPrinted(t, needles, values)
}

// must2 keeps both results of a two-result call as one argument list.
func must2[A any](a A, err error) []any { return []any{a, err} }
