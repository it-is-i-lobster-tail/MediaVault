package secrettest

import (
	"encoding/base64"
	"fmt"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// recorder is a testing.TB that keeps the failures instead of failing.
type recorder struct {
	testing.TB
	mu     sync.Mutex
	errors []string
}

func (r *recorder) Helper() {}

func (r *recorder) Errorf(format string, args ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.errors = append(r.errors, fmt.Sprintf(format, args...))
}

// refused is what Fatalf panics with, so a test can stop NeverPrinted where
// the real one would end the test.
type refused struct{}

func (r *recorder) Fatalf(format string, args ...any) {
	r.Errorf(format, args...)
	panic(refused{})
}

func (r *recorder) has(sub string) bool {
	for _, e := range r.errors {
		if strings.Contains(e, sub) {
			return true
		}
	}
	return false
}

// secret's base64 holds '+' and '/', so the standard and URL alphabets
// print it differently.
var secret = []byte{0xf0, 0xf1, 0xf2, 0xf3, 0xf4, 0xf5, 0xf6, 0xf7, 0xf8, 0xf9, 0xfa, 0xfb, 0xfc, 0xfd, 0xfe, 0xff}

// Each leaky type prints the secret in one form only, so the helper must
// find that form or the test fails.
type (
	leakDecimal struct{ B []byte }              // %v prints [160 161 ...]
	leakRaw     struct{ S string }              // %v prints the bytes as they are
	leakHex     struct{}                        // String prints hex
	leakHEX     struct{}                        // String prints upper-case hex
	leakB64     struct{ B []byte }              // encoding/json writes standard base64
	leakB64Raw  struct{}                        // String prints unpadded standard base64
	leakURL     struct{}                        // String prints padded base64url
	leakURLRaw  struct{}                        // String prints unpadded base64url
	leakPartial struct{}                        // String prints six bytes from the middle
	onePointer  struct{ p *struct{ b []byte } } // one pointer is not enough
	twoPointers struct{ p **[16]byte }          // two pointers are
)

func (leakHex) String() string     { return fmt.Sprintf("%x", secret) }
func (leakHEX) String() string     { return fmt.Sprintf("%X", secret) }
func (leakB64Raw) String() string  { return base64.RawStdEncoding.EncodeToString(secret) }
func (leakURL) String() string     { return base64.URLEncoding.EncodeToString(secret) }
func (leakURLRaw) String() string  { return base64.RawURLEncoding.EncodeToString(secret) }
func (leakPartial) String() string { return fmt.Sprintf("%x", secret[5:11]) }

// redact gives a type every-verb redaction, as the vault's types have.
type redacted struct{ onePointer }

func (redacted) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[redacted]")) }

func TestCatchesEveryForm(t *testing.T) {
	inner := &struct{ b []byte }{secret}
	arr := [16]byte(secret)
	pa := &arr
	for _, tc := range []struct {
		name string
		run  func(tb testing.TB)
		want string // a failure must name this
	}{
		{"decimal", func(tb testing.TB) { NeverPrinted(tb, "x", leakDecimal{secret}, secret) }, "(decimal)"},
		{"raw", func(tb testing.TB) { NeverPrinted(tb, "x", leakRaw{string(secret)}, secret) }, "(raw)"},
		{"hex", func(tb testing.TB) { NeverPrinted(tb, "x", leakHex{}, secret) }, "(hex)"},
		{"HEX", func(tb testing.TB) { NeverPrinted(tb, "x", leakHEX{}, secret) }, "(HEX)"},
		{"base64", func(tb testing.TB) { NeverPrinted(tb, "x", leakB64{secret}, secret) }, "encoding/json: prints needle 0 (base64)"},
		{"base64 raw", func(tb testing.TB) { NeverPrinted(tb, "x", leakB64Raw{}, secret) }, "(base64"},
		{"base64url", func(tb testing.TB) { NeverPrinted(tb, "x", leakURL{}, secret) }, "(base64url"},
		{"base64url raw", func(tb testing.TB) { NeverPrinted(tb, "x", leakURLRaw{}, secret) }, "(base64url"},
		{"partial", func(tb testing.TB) { NeverPrinted(tb, "x", leakPartial{}, secret) }, "(hex)"},
		// fmt's bad-verb path prints a pointer's target at depth 0 with
		// methods off, so a redacting type with one pointer still leaks.
		{"one pointer, bad verb", func(tb testing.TB) { NeverPrinted(tb, "x", redacted{onePointer{inner}}, secret) }, "unexported field, %s"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &recorder{TB: t}
			tc.run(r)
			if !r.has(tc.want) {
				t.Errorf("no failure naming %q; got %q", tc.want, r.errors)
			}
		})
	}
	// Two pointers and every-verb redaction: nothing found.
	r := &recorder{TB: t}
	NeverPrinted(r, "x", twoPointers{&pa}, secret)
	if len(r.errors) != 0 {
		t.Errorf("two pointers: %q", r.errors)
	}
	// The failure never prints the needle.
	r = &recorder{TB: t}
	NeverPrinted(r, "x", leakHex{}, secret)
	for _, e := range r.errors {
		if strings.Contains(e, fmt.Sprintf("%x", secret[:Window])) {
			t.Fatalf("failure message holds the secret: %q", e)
		}
	}
}

// TestOnlyTestsImport: secrettest is a test helper; no program code may
// import it.
func TestOnlyTestsImport(t *testing.T) {
	const self = "github.com/it-is-i-lobster-tail/mediavault/core/secrettest"
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	fset := token.NewFileSet()
	checked := 0
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if n := d.Name(); path != root && (strings.HasPrefix(n, ".") || n == "testdata" || n == "node_modules") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.ImportsOnly)
		if err != nil {
			return err
		}
		checked++
		for _, imp := range f.Imports {
			if p, _ := strconv.Unquote(imp.Path.Value); p == self {
				t.Errorf("%s imports %s outside a test", path, self)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if checked < 100 {
		t.Fatalf("checked only %d files", checked)
	}
}

// addressPrinter prints what %p or %v of a pointer prints: hex digits that
// spell "abcd", "bcde" and "cdef" without holding any key bytes.
type addressPrinter struct{}

func (addressPrinter) Format(f fmt.State, _ rune) { f.Write([]byte("0xc0000abcdef0")) }

func seqBytes(start byte, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = start + byte(i)
	}
	return b
}

// TestHexDigitWindowsHaveNoRawForm: the needle that failed in core/vault by
// chance of the heap's address (bytes 0x50..0x6f, which hold "abcdef")
// keeps every form but the raw one of the windows an address can spell.
func TestHexDigitWindowsHaveNoRawForm(t *testing.T) {
	needle := seqBytes(0x50, 32)
	fs, noRaw := forms(needle)
	if len(noRaw) != 0 {
		t.Fatalf("noRaw = %v", noRaw)
	}
	has := func(kind, text string) bool {
		for _, f := range fs {
			if f.kind == kind && f.text == text {
				return true
			}
		}
		return false
	}
	for _, w := range []string{"abcd", "bcde", "cdef"} {
		if has("raw", w) {
			t.Errorf("raw window %q is still looked for", w)
		}
		if !has("decimal", fmt.Sprintf("%d %d %d %d", w[0], w[1], w[2], w[3])) {
			t.Errorf("window %q lost its decimal form", w)
		}
	}
	for _, w := range []string{"abcde", "bcdef"} {
		if !has("hex", fmt.Sprintf("%x", w)) {
			t.Errorf("hex window %q is not looked for", w)
		}
	}
	if !has("raw", "PQRS") {
		t.Error("a window with a non-hex byte lost its raw form")
	}

	// Today's failure as a fixed case: an address prints no leak, and a raw
	// print of the whole needle is still found through its other windows.
	r := &recorder{TB: t}
	NeverPrinted(r, "x", addressPrinter{}, needle)
	if len(r.errors) != 0 {
		t.Errorf("an address matched: %q", r.errors)
	}
	r = &recorder{TB: t}
	NeverPrinted(r, "x", leakRaw{string(needle)}, needle)
	if !r.has("(raw)") {
		t.Errorf("a raw leak was not found: %q", r.errors)
	}
}

// TestHexOnlyNeedleRefused: a needle with no window an address cannot
// spell is refused before anything is printed, naming its index, not its
// bytes.
func TestHexOnlyNeedleRefused(t *testing.T) {
	for _, n := range [][]byte{[]byte("cafe1234deadbeef"), []byte("ab12"), []byte("abc"), []byte("20260101")} {
		r := &recorder{TB: t}
		func() {
			defer func() {
				if p := recover(); p != nil {
					if _, ok := p.(refused); !ok {
						panic(p)
					}
				}
			}()
			NeverPrinted(r, "x", struct{}{}, secret, n)
			t.Errorf("a needle of %d bytes not refused", len(n))
		}()
		if !r.has("needle 1 is only ASCII hex digits") {
			t.Errorf("failure does not name needle 1: %q", r.errors)
		}
		for _, e := range r.errors {
			if strings.Contains(e, string(n)) {
				t.Errorf("failure holds the needle: %q", e)
			}
		}
	}
}

// digitsPrinter prints what % x prints for the text "0123456789" in a path.
type digitsPrinter struct{}

func (digitsPrinter) Format(f fmt.State, _ rune) { f.Write([]byte("30 31 32 33 34 35 36 37 38 39")) }

// TestDigitTextIsNotDecimalLeak: spaced hex of digit text equals the
// decimal form of bytes 30 to 39 and the octal form of bytes 24 to 31, and failed one run in a hundred in
// core/vault through a temporary directory's name. The neighbouring
// windows keep their decimal form, so a printed byte slice is still found.
func TestDigitTextIsNotDecimalLeak(t *testing.T) {
	needle := seqBytes(0x10, 32)
	r := &recorder{TB: t}
	NeverPrinted(r, "x", digitsPrinter{}, needle)
	if len(r.errors) != 0 {
		t.Errorf("digit text matched: %q", r.errors)
	}
	r = &recorder{TB: t}
	NeverPrinted(r, "x", leakDecimal{needle}, needle)
	if !r.has("(decimal)") {
		t.Errorf("a printed byte slice was not found: %q", r.errors)
	}
}

// TestSeparatedForms: the forms fmt prints a byte array in under %#v, % x,
// %o, %b and %q are found; they went unseen while only the decimal form
// with its brackets was looked for.
func TestSeparatedForms(t *testing.T) {
	needle := seqBytes(0xa0, 32)
	var a [32]byte
	copy(a[:], needle)
	for _, verb := range []string{"%#v", "% x", "% X", "%#x", "%o", "%b", "%q", "%08b", "% #x"} {
		out := fmt.Sprintf(verb, a)
		fs, _ := forms(needle)
		if _, ok := newMatcher(fs).find(out); !ok {
			t.Errorf("%s of a byte array is not found: %.60q", verb, out)
		}
	}
}

// TestFourByteFingerprintStandingAlone: eight hex digits of a needle count
// when no hex digit touches them, at either end of a text too, and not
// inside a longer run such as a 12-digit address; a whole key in hex is
// found through its 5-byte windows.
func TestFourByteFingerprintStandingAlone(t *testing.T) {
	needle := seqBytes(0xa0, 32)
	fs, _ := forms(needle)
	m := newMatcher(fs)
	fp := fmt.Sprintf("%x", needle[:4])
	for _, tc := range []struct {
		name, text string
		found      bool
	}{
		{"in a call", "Key(" + fp + ")", true},
		{"at the start", fp + " is the id", true},
		{"at the end", "id " + fp, true},
		{"alone", fp, true},
		{"upper case", "Key(" + strings.ToUpper(fp) + ")", true},
		{"inside an address", "0x" + fp + "0123", false},
		{"after address digits", "0xc0" + fp, false},
		{"before address digits", fp + "9f", false},
		{"whole key in hex", fmt.Sprintf("%x", needle), true},
	} {
		if _, ok := m.find(tc.text); ok != tc.found {
			t.Errorf("%s: found = %v, want %v: %q", tc.name, ok, tc.found, tc.text)
		}
	}
}
