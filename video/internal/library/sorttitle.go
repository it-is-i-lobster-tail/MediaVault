package library

import (
	"strings"
	"unicode"
)

// SortTitle derives the default sort key for a title: folded (see foldKey),
// a leading English article ("the", "a", "an") removed, and surrounding
// punctuation and space trimmed. Used when the scanner supplies no sort
// title.
func SortTitle(title string) string {
	s := foldKey(strings.TrimSpace(title))
	s = strings.TrimFunc(s, notAlnum)
	for _, article := range []string{"the ", "a ", "an "} {
		if rest, ok := strings.CutPrefix(s, article); ok && strings.TrimFunc(rest, notAlnum) != "" {
			s = rest
			break
		}
	}
	s = strings.TrimFunc(s, notAlnum)
	if s == "" {
		// A title made only of punctuation still needs a stable key.
		return foldKey(strings.TrimSpace(title))
	}
	return s
}

func notAlnum(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) }

// foldKey is the comparison form of a name or title: Unicode lower-case,
// combining marks dropped and the Latin letters of Latin-1 Supplement and
// Latin Extended-A reduced to their base letters (é→e, ß→ss, æ→ae, ł→l), so
// "Élan" sorts under E and "Épopée" equals "epopee". Sort keys compare
// bytewise in SQL, which is why the folding happens here.
func foldKey(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range strings.ToLower(s) {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if r >= 0xC0 && r <= 0x17F {
			if f, ok := latinFold[r]; ok {
				b.WriteString(f)
				continue
			}
		}
		b.WriteRune(r)
	}
	return b.String()
}

// nameKey is the identity of a person, genre or studio name: foldKey with
// runs of white space collapsed to one space.
func nameKey(name string) string {
	return strings.Join(strings.Fields(foldKey(name)), " ")
}

// latinFold maps lower-case letters of Latin-1 Supplement and Latin
// Extended-A to plain ASCII.
var latinFold = func() map[rune]string {
	groups := map[string]string{
		"àáâãäåāăą": "a", "æ": "ae", "çćĉċč": "c", "ďđð": "d", "èéêëēĕėęě": "e",
		"ĝğġģ": "g", "ĥħ": "h", "ìíîïĩīĭįı": "i", "ĳ": "ij", "ĵ": "j", "ķĸ": "k",
		"ĺļľŀł": "l", "ñńņňŉŋ": "n", "òóôõöøōŏő": "o", "œ": "oe", "ŕŗř": "r",
		"śŝşšſ": "s", "ß": "ss", "ţťŧ": "t", "þ": "th", "ùúûüũūŭůűų": "u",
		"ŵ": "w", "ýÿŷ": "y", "źżž": "z",
	}
	m := map[rune]string{}
	for runes, base := range groups {
		for _, r := range runes {
			m[r] = base
		}
	}
	return m
}()
