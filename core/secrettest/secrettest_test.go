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
