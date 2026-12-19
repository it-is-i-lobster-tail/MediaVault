// Package secrettest checks that a value holding secrets prints none of
// them: in any verb fmt knows, in any shape a caller might hold it in,
// and through slog, encoding/json and encoding/xml. It is for tests only:
// only _test.go files import it (TestOnlyTestsImport checks), and it uses
// the standard library alone.
//
// A window of a needle made only of ASCII hex digits has no raw form:
// %p, %v of a pointer and %b, %o, %d, %x of one print an address as
// digits, and the heap's hex digits spell "abcd" often enough that the
// raw form would match an address, not a leak, in some runs and not in
// others. The decimal form has one such window too (see digitText).
// Its hex, decimal and base64 forms stay, as does the raw form of every
// other window. A needle left with no raw form at all is refused, since
// nothing of it could be told from an address.
package secrettest

import (
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
)

// Window is the shortest run of a needle's bytes looked for: a print of
// any Window consecutive bytes, in any form, is a leak.
const Window = 4

// HexWindow is the shortest run looked for in hex anywhere in a text. It
// is longer than Window because %p, %v and %x of a pointer print its
// address as hex digits. With a randomised heap base an address is 12
// digits, so a 4-byte window (8 digits) can sit inside one by chance, and
// across the hundreds of addresses a package's tests print that is likely
// enough to fail a run now and then; a 5-byte window (10 digits) almost
// never can. A 4-byte window in hex still counts when its 8 digits stand
// alone, with no hex digit before or after: the data segment's addresses
// are 6 or 7 digits and the heap's 10 to 12, so none is an 8-digit token,
// and a four-byte key fingerprint printed by itself is the likeliest real
// leak of this kind.
const HexWindow = 5

// Verbs are the format strings every shape is printed with: every verb
// letter fmt knows, the flag forms that print differently, and one verb
// fmt does not know (its bad-verb path prints the operand again).
var Verbs = []string{
	"%v", "%+v", "%#v", "%T", "%t", "%b", "%c", "%d", "%o", "%O", "%q", "%x", "%X", "%U",
	"%e", "%E", "%f", "%F", "%g", "%G", "%s", "%p", "% x", "%#x", "%10v", "%z",
}

// form is one printed form of a needle window, named for the failure
// message so the failure never prints the needle.
type form struct {
	kind   string
	needle int
	text   string
	alone  bool // matches only with no hex digit on either side
}

// hexDigits reports whether b is only ASCII hex digits, a run an address
// can spell.
func hexDigits(b []byte) bool {
	for _, c := range b {
		if !isHexDigit(c) {
			return false
		}
	}
	return true
}

func isHexDigit(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'
}

// separated returns the forms fmt prints a byte array in under the verbs
// that put a separator between bytes: % x, % X and %#v (hex, "0xa0, 0xa1"),
// %o, %b and the \x escapes of %q. A window of ASCII digits has no spaced
// hex form: % x of any text holding those digits prints it.
func separated(ni int, b []byte) []form {
	var out []form
	joined := func(sep string, f func(byte) string) string {
		p := make([]string, len(b))
		for i, c := range b {
			p[i] = f(c)
		}
		return strings.Join(p, sep)
	}
	if !hexDigits(b) {
		out = append(out, form{kind: "spaced hex", needle: ni, text: joined(" ", func(c byte) string { return fmt.Sprintf("%02x", c) })},
			form{kind: "spaced HEX", needle: ni, text: joined(" ", func(c byte) string { return fmt.Sprintf("%02X", c) })})
	}
	out = append(out,
		form{kind: "hex list", needle: ni, text: joined(", ", func(c byte) string { return fmt.Sprintf("%#x", c) })},
		form{kind: "hex list", needle: ni, text: joined(" ", func(c byte) string { return fmt.Sprintf("%#x", c) })},
		form{kind: "binary", needle: ni, text: joined(" ", func(c byte) string { return fmt.Sprintf("%b", c) })})
	if o := joined(" ", func(c byte) string { return fmt.Sprintf("%o", c) }); !digitText(o) {
		out = append(out, form{kind: "octal", needle: ni, text: o})
	}
	if q := strconv.Quote(string(b)); strings.Contains(q, `\x`) {
		out = append(out, form{kind: "escaped", needle: ni, text: q[1 : len(q)-1]})
	}
	return out
}

// digitText reports whether text reads "30 31 32 33": the tokens % x
// prints for the ASCII digits "0123", which a temporary directory's name
// or a port puts in an error. A decimal or octal form of that shape cannot
// be told from such text, so it is not looked for.
func digitText(text string) bool {
	for _, tok := range strings.Fields(text) {
		if len(tok) != 2 || tok[0] != '3' || tok[1] < '0' || tok[1] > '9' {
			return false
		}
	}
	return true
}

// forms returns the forms of each needle that NeverPrinted looks for:
// every Window-byte window raw (unless it is only hex digits) and in the
// decimal form fmt prints a byte slice or array in ("1 2 3 4") and the
// other separated forms, every HexWindow-byte window in hex (lower and
// upper case), and the
// needle in base64 (standard and URL alphabets, with and without
// padding) cut into windows at every alignment. A needle shorter than
// Window is looked for whole.
//
// The second result lists the needles left with no raw form: every one of
// their windows is hex digits.
func forms(needles ...[]byte) ([]form, []int) {
	var out []form
	var noRaw []int
	for ni, n := range needles {
		w := min(Window, len(n))
		if w == 0 {
			continue
		}
		raw := false
		for i := 0; i+w <= len(n); i++ {
			b := n[i : i+w]
			dec := make([]string, len(b))
			for j, c := range b {
				dec[j] = strconv.Itoa(int(c))
			}
			if !hexDigits(b) {
				out = append(out, form{kind: "raw", needle: ni, text: string(b)})
				raw = true
			}
			if len(n)-i >= HexWindow || len(n) < HexWindow && i == 0 && len(b) == len(n) {
				hb := n[i:min(i+HexWindow, len(n))]
				out = append(out,
					form{kind: "hex", needle: ni, text: hex.EncodeToString(hb)},
					form{kind: "HEX", needle: ni, text: strings.ToUpper(hex.EncodeToString(hb))},
				)
			}
			if len(b) == Window && len(n) >= HexWindow {
				out = append(out,
					form{kind: "hex", needle: ni, text: hex.EncodeToString(b), alone: true},
					form{kind: "HEX", needle: ni, text: strings.ToUpper(hex.EncodeToString(b)), alone: true},
				)
			}
			out = append(out, separated(ni, b)...)
			if d := strings.Join(dec, " "); !digitText(d) {
				out = append(out, form{kind: "decimal", needle: ni, text: d})
			}
		}
		if !raw {
			noRaw = append(noRaw, ni)
		}
		// Base64 of a part of the needle lines up with the needle's own
		// encoding only at a 3-byte boundary: encode from each of the three
		// starting offsets and cut whole 4-character groups, two groups (six
		// bytes, more than Window) at a time.
		for _, enc := range []struct {
			kind string
			e    *base64.Encoding
		}{{"base64", base64.StdEncoding}, {"base64 raw", base64.RawStdEncoding}, {"base64url", base64.URLEncoding}, {"base64url raw", base64.RawURLEncoding}} {
			for shift := 0; shift < 3 && shift < len(n); shift++ {
				s := enc.e.EncodeToString(n[shift:])
				if len(n)-shift < 6 {
					out = append(out, form{kind: enc.kind, needle: ni, text: s})
					continue
				}
				full := (len(n) - shift) / 3 * 4 // characters of whole groups
				for i := 0; i+8 <= full; i += 4 {
					out = append(out, form{kind: enc.kind, needle: ni, text: s[i : i+8]})
				}
			}
		}
	}
	return out, noRaw
}

// shape is one way a caller might hold v.
type shape struct {
	name string
	v    any
}

type exported[T any] struct{ V T }
type unexported[T any] struct{ v T }
type exportedPtr[T any] struct{ V *T }
type unexportedPtr[T any] struct{ v *T }
type anyField struct{ A any }

func shapes[T any](v T) []shape {
	p := &v
	return []shape{
		{"value", v},
		{"pointer", p},
		{"exported field", exported[T]{v}},
		{"unexported field", unexported[T]{v}},
		{"exported pointer field", exportedPtr[T]{p}},
		{"unexported pointer field", unexportedPtr[T]{p}},
		{"pointer to struct with exported field", &exported[T]{v}},
		{"pointer to struct with unexported field", &unexported[T]{v}},
		{"slice", []T{v}},
		{"array", [1]T{v}},
		{"map value", map[string]T{"k": v}},
		{"any", any(v)},
		{"any field", anyField{v}},
	}
}

// NeverPrinted fails t, naming the shape, the way of printing and the
// needle's form and index (never its bytes), for every print of v in
// which any form of a needle appears.
func NeverPrinted[T any](t testing.TB, name string, v T, needles ...[]byte) {
	t.Helper()
	fs, noRaw := forms(needles...)
	if len(noRaw) > 0 {
		t.Fatalf("%s: needle %d is only ASCII hex digits, which a printed address can spell: choose other bytes", name, noRaw[0])
	}
	m := newMatcher(fs)
	for _, s := range shapes(v) {
		for _, p := range prints(s.v) {
			if f, ok := m.find(p.out); ok {
				t.Errorf("%s: %s, %s: prints needle %d (%s)", name, s.name, p.how, f.needle, f.kind)
			}
		}
	}
}

type printed struct{ how, out string }

func prints(v any) []printed {
	var out []printed
	for _, verb := range Verbs {
		out = append(out, printed{verb, fmt.Sprintf(verb, v)})
	}
	out = append(out, printed{"Sprint", fmt.Sprint(v)}, printed{"Sprintln", fmt.Sprintln(v)})
	var text, js bytes.Buffer
	logging.New(&text, slog.LevelInfo, "text", "secrettest").Info("m", "v", v)
	logging.New(&js, slog.LevelInfo, "json", "secrettest").Info("m", "v", v)
	out = append(out, printed{"slog text", text.String()}, printed{"slog json", js.String()})
	if b, err := json.Marshal(v); err == nil {
		out = append(out, printed{"encoding/json", string(b)})
	}
	if b, err := xml.Marshal(v); err == nil {
		out = append(out, printed{"encoding/xml", string(b)})
	}
	return out
}

// matcher finds any form in a text in one pass, by the forms' first
// Window bytes, so many needles over many prints stay cheap.
type matcher struct {
	byPrefix map[string][]form
	short    []form // forms shorter than Window
}

func newMatcher(fs []form) matcher {
	m := matcher{byPrefix: map[string][]form{}}
	for _, f := range fs {
		if len(f.text) < Window {
			m.short = append(m.short, f)
			continue
		}
		k := f.text[:Window]
		m.byPrefix[k] = append(m.byPrefix[k], f)
	}
	return m
}

func (m matcher) find(s string) (form, bool) {
	for _, f := range m.short {
		if strings.Contains(s, f.text) {
			return f, true
		}
	}
	for i := 0; i+Window <= len(s); i++ {
		for _, f := range m.byPrefix[s[i:i+Window]] {
			if !strings.HasPrefix(s[i:], f.text) {
				continue
			}
			if f.alone && (i > 0 && isHexDigit(s[i-1]) || i+len(f.text) < len(s) && isHexDigit(s[i+len(f.text)])) {
				continue
			}
			return f, true
		}
	}
	return form{}, false
}
