package metadata

import (
	"bytes"
	"regexp"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

type charset int

const (
	csUTF8 charset = iota
	cs1252
)

// lookupCharset maps an encoding label to a supported charset. ISO-8859-1
// is decoded as Windows-1252, as browsers do: the C1 range it adds is never
// meant as control characters in real files.
func lookupCharset(label string) (charset, bool) {
	switch strings.ToLower(strings.TrimSpace(label)) {
	case "utf-8", "utf8", "us-ascii", "ascii", "ansi_x3.4-1968":
		return csUTF8, true
	case "iso-8859-1", "iso8859-1", "iso_8859-1", "latin1", "latin-1", "l1",
		"windows-1252", "cp1252", "x-cp1252":
		return cs1252, true
	}
	return csUTF8, false
}

// win1252 holds the code points for bytes 0x80–0x9F; the rest of the
// charset maps byte to code point directly. Unassigned bytes map to 0 and
// are dropped.
var win1252 = [32]rune{
	0x20AC, 0, 0x201A, 0x0192, 0x201E, 0x2026, 0x2020, 0x2021,
	0x02C6, 0x2030, 0x0160, 0x2039, 0x0152, 0, 0x017D, 0,
	0, 0x2018, 0x2019, 0x201C, 0x201D, 0x2022, 0x2013, 0x2014,
	0x02DC, 0x2122, 0x0161, 0x203A, 0x0153, 0, 0x017E, 0x0178,
}

func rune1252(c byte) rune {
	if c >= 0x80 && c < 0xA0 {
		return win1252[c-0x80]
	}
	return rune(c)
}

// xmlDropped reports characters encoding/xml refuses even in non-strict
// mode; they are removed so one stray control byte does not cost the
// whole file. The text cleaners drop the other controls later.
func xmlDropped(r rune) bool {
	return (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0xFFFE || r == 0xFFFF
}

// needsCleaning reports whether valid UTF-8 b holds a character that
// xmlDropped removes.
func needsCleaning(b []byte) bool {
	for i, c := range b {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' {
			return true
		}
		if c == 0xEF && i+2 < len(b) && b[i+1] == 0xBF && (b[i+2] == 0xBE || b[i+2] == 0xBF) {
			return true
		}
	}
	return false
}

// cleanUTF8 returns b with invalid bytes and xmlDropped characters
// removed. It returns b itself when there is nothing to remove.
func cleanUTF8(b []byte) []byte {
	if utf8.Valid(b) && !needsCleaning(b) {
		return b
	}
	out := make([]byte, 0, len(b))
	for i := 0; i < len(b); {
		r, size := utf8.DecodeRune(b[i:])
		if !(r == utf8.RuneError && size == 1) && !xmlDropped(r) {
			out = append(out, b[i:i+size]...)
		}
		i += size
	}
	return out
}

// decode1252 transcodes Windows-1252 to UTF-8, dropping xmlDropped and
// unassigned characters. The output is sized exactly in a first pass.
func decode1252(b []byte) []byte {
	n := 0
	for _, c := range b {
		if r := rune1252(c); r != 0 && !xmlDropped(r) {
			n += utf8.RuneLen(r)
		}
	}
	out := make([]byte, 0, n)
	for _, c := range b {
		if r := rune1252(c); r != 0 && !xmlDropped(r) {
			out = utf8.AppendRune(out, r)
		}
	}
	return out
}

// decodeUTF16 transcodes UTF-16 to UTF-8, turning lone surrogates into
// U+FFFD and dropping xmlDropped characters; a trailing odd byte is
// ignored. The output is sized exactly in a first pass.
func decodeUTF16(b []byte, bigEndian bool) []byte {
	unit := func(i int) rune {
		if bigEndian {
			return rune(b[i])<<8 | rune(b[i+1])
		}
		return rune(b[i+1])<<8 | rune(b[i])
	}
	each := func(f func(rune)) {
		for i := 0; i+1 < len(b); i += 2 {
			r := unit(i)
			if utf16.IsSurrogate(r) {
				if i+3 < len(b) {
					if pr := utf16.DecodeRune(r, unit(i+2)); pr != utf8.RuneError {
						f(pr)
						i += 2
						continue
					}
				}
				r = utf8.RuneError
			}
			if !xmlDropped(r) {
				f(r)
			}
		}
	}
	n := 0
	each(func(r rune) { n += utf8.RuneLen(r) })
	out := make([]byte, 0, n)
	each(func(r rune) { out = utf8.AppendRune(out, r) })
	return out
}

var reXMLEncoding = regexp.MustCompile(`<\?xml[^>]{0,200}?encoding\s*=\s*["']([A-Za-z0-9._:-]{1,40})["']`)

// toUTF8 converts a sidecar to clean UTF-8 (valid, without the characters
// XML forbids). The order of evidence is: a byte order mark; then content
// that is valid UTF-8 is UTF-8 whatever the declaration says (tools often
// declare ISO-8859-1 and write UTF-8); then a declared single-byte charset;
// then a Windows-1252 guess for text that is not valid UTF-8 (common for
// NFOs written by old Windows tools). It copies b only when it must.
func toUTF8(b []byte, w *warnings) []byte {
	switch {
	case bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}):
		b = b[3:]
		if !utf8.Valid(b) {
			w.add("text after a UTF-8 byte order mark is not valid UTF-8; dropping the invalid bytes")
		}
		return cleanUTF8(b)
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE}):
		return decodeUTF16(b[2:], false)
	case bytes.HasPrefix(b, []byte{0xFE, 0xFF}):
		return decodeUTF16(b[2:], true)
	case len(b) >= 2 && b[0] == '<' && b[1] == 0:
		return decodeUTF16(b, false)
	case len(b) >= 2 && b[0] == 0 && b[1] == '<':
		return decodeUTF16(b, true)
	}
	head := b
	if len(head) > 1024 {
		head = head[:1024]
	}
	declared, known := csUTF8, false
	if m := reXMLEncoding.FindSubmatch(head); m != nil {
		label := string(m[1])
		if declared, known = lookupCharset(label); !known && !strings.EqualFold(label, "utf-16") {
			w.add("unsupported encoding %q; guessing", label)
		}
	}
	if utf8.Valid(b) {
		return cleanUTF8(b)
	}
	if !known || declared != cs1252 {
		w.add("text is not valid UTF-8; decoded as Windows-1252")
	}
	return decode1252(b)
}
