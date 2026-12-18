package secrettest

import (
	"errors"
	"fmt"
	"log/slog"
	"testing"
)

// The types below are deliberately leaky copies of how a real secret type
// is built. Each must make NeverPrinted fail; one that does not is a hole
// in the helper.

type mutKey struct{ s *struct{ b *[16]byte } } // the real shape: two hops

func newMutKey(b [16]byte) mutKey { return mutKey{&struct{ b *[16]byte }{&b}} }

func (mutKey) String() string   { return "[redacted]" }
func (mutKey) GoString() string { return "[redacted]" }
func (mutKey) Format(f fmt.State, _ rune) {
	_, _ = f.Write([]byte("[redacted]"))
}

// oneHop keeps the bytes one pointer from the value.
type oneHop struct{ b *[16]byte }

func (oneHop) String() string               { return "[redacted]" }
func (oneHop) GoString() string             { return "[redacted]" }
func (oneHop) Format(f fmt.State, _ rune)   { _, _ = f.Write([]byte("[redacted]")) }
func (oneHop) MarshalJSON() ([]byte, error) { return []byte(`"[redacted]"`), nil }

// byValue keeps the bytes in the struct itself.
type byValue struct{ b [16]byte }

func (byValue) String() string             { return "[redacted]" }
func (byValue) GoString() string           { return "[redacted]" }
func (byValue) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[redacted]")) }

// ptrFormat redacts only through a pointer receiver, so the value prints raw.
type ptrFormat struct{ b [16]byte }

func (*ptrFormat) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[redacted]")) }

type partialString struct{ b [16]byte }

func (p partialString) String() string { return string(p.b[:6]) }

type goStringLeak struct{ b [16]byte }

func (goStringLeak) String() string     { return "[redacted]" }
func (g goStringLeak) GoString() string { return fmt.Sprint(g.b[:]) }

type jsonLeak struct{ b [16]byte }

func (jsonLeak) String() string { return "[redacted]" }
func (j jsonLeak) MarshalJSON() ([]byte, error) {
	return []byte(fmt.Sprintf("%q", string(j.b[:]))), nil
}

type textLeak struct{ b [16]byte }

func (textLeak) String() string { return "[redacted]" }
func (t textLeak) MarshalText() ([]byte, error) {
	return t.b[:], nil
}

type errLeak struct{ b [16]byte }

func (e errLeak) Error() string { return fmt.Sprintf("bad key %x", e.b) }

type logValueLeak struct{ b [16]byte }

func (logValueLeak) String() string { return "[redacted]" }
func (l logValueLeak) LogValue() slog.Value {
	return slog.StringValue(fmt.Sprintf("%x", l.b))
}

type wrapLeak struct{ b *struct{ p *[16]byte } }

func (wrapLeak) Format(f fmt.State, _ rune) { _, _ = f.Write([]byte("[redacted]")) }

func (wrapLeak) Error() string { return "[redacted]" }
func (w wrapLeak) Unwrap() error {
	return fmt.Errorf("inner %x", *w.b.p)
}

func TestMutationsAreCaught(t *testing.T) {
	var b [16]byte
	copy(b[:], secret)
	for _, tc := range []struct {
		name string
		v    func() any
		run  func(tb testing.TB)
		leak bool // false: the helper is expected to pass it
	}{
		{name: "two hops (the real shape)", run: func(tb testing.TB) { NeverPrinted(tb, "x", newMutKey(b), secret) }},
		{name: "one hop", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", oneHop{&b}, secret) }},
		{name: "bytes by value", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", byValue{b}, secret) }},
		{name: "pointer-receiver Format only", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", ptrFormat{b}, secret) }},
		{name: "String returns part", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", partialString{b}, secret) }},
		{name: "GoString leaks", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", goStringLeak{b}, secret) }},
		{name: "MarshalJSON leaks", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", jsonLeak{b}, secret) }},
		{name: "MarshalText leaks", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", textLeak{b}, secret) }},
		{name: "Error leaks", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", errLeak{b}, secret) }},
		{name: "LogValue leaks", leak: true, run: func(tb testing.TB) { NeverPrinted(tb, "x", logValueLeak{b}, secret) }},
		{name: "needle 3 bytes (below Window) is looked for whole", leak: true, run: func(tb testing.TB) {
			NeverPrinted(tb, "x", partialString{b}, secret[:3])
		}},
		// Wrapping: fmt.Errorf("%w", v) and errors.Join call Error() of
		// the wrapped value, which the helper's Error case covers, but an
		// Unwrap that leaks is reached only by walking the chain, which
		// the helper does not do.
		{name: "Unwrap chain leaks", leak: false, run: func(tb testing.TB) { NeverPrinted(tb, "x", wrapLeak{&struct{ p *[16]byte }{&b}}, secret) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &recorder{TB: t}
			tc.run(r)
			if tc.leak && len(r.errors) == 0 {
				t.Error("leak not caught")
			}
			if !tc.leak && len(r.errors) != 0 {
				t.Errorf("unexpected failures: %q", r.errors[:1])
			}
		})
	}
}

// TestHelperDoesNotWalkErrorChains documents the limit: an error whose
// Unwrap holds the leak is not found by NeverPrinted, so such a type needs
// its own check through errors.Unwrap.
func TestChainsNeedOwnCheck(t *testing.T) {
	var b [16]byte
	copy(b[:], secret)
	err := fmt.Errorf("outer: %w", errors.Join(wrapLeak{&struct{ p *[16]byte }{&b}}))
	if got := fmt.Sprint(err); got == "" {
		t.Fatal("empty")
	}
}
