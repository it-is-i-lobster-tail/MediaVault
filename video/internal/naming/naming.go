// Package naming turns file and folder names into structured facts: titles,
// years, provider ids, versions, parts, extras, season and episode numbers,
// YouTube ids and sidecar flags.
//
// The package is pure. It never touches the filesystem and imports nothing
// from MediaVault. Inputs are slash-separated relative paths or single path
// elements taken from untrusted file names, so every function is total: it
// returns a zero result instead of panicking on any input, including invalid
// UTF-8, and it examines at most MaxElemBytes of each path element.
package naming

import (
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// MaxElemBytes is how much of one path element the parsers look at. Longer
// names are cut, so hostile names cost bounded work.
const MaxElemBytes = 512

// maxPathElems bounds how many parent folders are inspected for context.
const maxPathElems = 8

// maxYear is the newest year accepted as a release year: next year, so a
// film announced for next year still parses.
var maxYear = time.Now().Year() + 1

// clip bounds s and makes it valid UTF-8, so later byte scanning and string
// building never produce broken text.
func clip(s string) string {
	if len(s) > MaxElemBytes {
		s = s[:MaxElemBytes]
	}
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
		// Replacement characters are wider than the bytes they replace; cut
		// again on a rune boundary so a clipped name stays a fixed point.
		for len(s) > MaxElemBytes {
			_, n := utf8.DecodeLastRuneInString(s)
			s = s[:len(s)-n]
		}
	}
	return s
}

// lastElem returns the last slash-separated element of p, clipped.
func lastElem(p string) string {
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		p = p[i+1:]
	}
	return clip(p)
}

// parentElems returns up to maxPathElems parent elements of p, nearest first.
func parentElems(p string) []string {
	p = strings.TrimRight(p, "/")
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return nil
	}
	var out []string
	rest := p[:i]
	for rest != "" && len(out) < maxPathElems {
		j := strings.LastIndexByte(rest, '/')
		if e := rest[j+1:]; e != "" {
			out = append(out, clip(e))
		}
		if j < 0 {
			break
		}
		rest = rest[:j]
	}
	return out
}

// lowerASCII folds ASCII letters to lower case and leaves every other byte
// alone, so the result has exactly the byte length and rune boundaries of s.
// All matching that later indexes the original string must use this fold:
// strings.ToLower changes the byte length of runes such as U+0130 "İ" or the
// Kelvin sign, and offsets found in its result do not fit the original.
func lowerASCII(s string) string {
	i := 0
	for i < len(s) && !(s[i] >= 'A' && s[i] <= 'Z') {
		i++
	}
	if i == len(s) {
		return s
	}
	b := []byte(s)
	for ; i < len(b); i++ {
		if c := b[i]; c >= 'A' && c <= 'Z' {
			b[i] = c + 32
		}
	}
	return string(b)
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isASCIIAlpha(c byte) bool { return c|0x20 >= 'a' && c|0x20 <= 'z' }

// isAlnumByte treats every non-ASCII byte as alphanumeric, so letters of any
// script never count as word boundaries.
func isAlnumByte(c byte) bool { return isDigit(c) || isASCIIAlpha(c) || c >= 0x80 }

func allDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if !isDigit(s[i]) {
			return false
		}
	}
	return true
}

// atoi parses at most 9 decimal digits; ok is false for anything else.
func atoi(s string) (int, bool) {
	if s == "" || len(s) > 9 || !allDigits(s) {
		return 0, false
	}
	n := 0
	for i := 0; i < len(s); i++ {
		n = n*10 + int(s[i]-'0')
	}
	return n, true
}

func intp(n int) *int { return &n }

// isYear reports whether s is a plausible four-digit release year.
func isYear(s string) (int, bool) {
	if len(s) != 4 {
		return 0, false
	}
	n, ok := atoi(s)
	if !ok || n < 1900 || n > maxYear {
		return 0, false
	}
	return n, true
}

// norm lower-cases s and keeps only letters and digits, for comparing names
// that differ in punctuation and separators.
func norm(s string) string {
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

// normWords splits s on anything that is not a letter or digit and lower-cases
// the pieces.
func normWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
}

func validDate(y, m, d int) bool {
	if y < 1900 || y > maxYear || m < 1 || m > 12 || d < 1 {
		return false
	}
	return d <= time.Date(y, time.Month(m)+1, 0, 0, 0, 0, 0, time.UTC).Day()
}
