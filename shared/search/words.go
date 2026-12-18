package search

import (
	"strings"
	"unicode"
)

// Words. Text is split into words of letters and digits, lower-cased and
// stripped of the diacritics of Latin letters, the same way for documents
// and queries, whatever the database or the server's locale: the index
// compares words, never the database.

// Terms splits text into the words a search can find, folded as the
// index folds them. A product that scores something beside the index (music
// scores the caller's own playlists) uses it so that both read text alike.
func Terms(text string) []string {
	words := splitWords(text)
	for i, w := range words {
		words[i] = foldWord(w)
	}
	return words
}

// splitWords splits text into words of letters and digits. Combining marks
// (Unicode Mn) are dropped first, so text in decomposed form ("e" + U+0301,
// as macOS and iOS produce) stays one word.
func splitWords(text string) []string {
	text = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, text)
	return strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

// foldWord lower-cases a word and removes the diacritics of Latin letters,
// one letter for one (ligatures such as æ and ß stay).
func foldWord(w string) string {
	var b strings.Builder
	b.Grow(len(w))
	for _, r := range strings.ToLower(w) {
		if f, ok := latinFold[r]; ok {
			r = f
		}
		b.WriteRune(r)
	}
	return b.String()
}

// latinFold maps lower-case Latin letters with diacritics (Latin-1
// Supplement, Latin Extended-A and the Vietnamese vowels of Latin Extended
// Additional) to their base letter.
var latinFold = func() map[rune]rune {
	groups := map[rune]string{
		'a': "àáâãäåāăąǎǟǡǻȁȃȧạảấầẩẫậắằẳẵặ",
		'c': "çćĉċč",
		'd': "ďđ",
		'e': "èéêëēĕėęěȅȇȩẹẻẽếềểễệ",
		'g': "ĝğġģǧǵ",
		'h': "ĥħȟ",
		'i': "ìíîïĩīĭįıǐȉȋịỉ",
		'j': "ĵǰ",
		'k': "ķǩ",
		'l': "ĺļľŀł",
		'n': "ñńņňŉǹ",
		'o': "òóôõöøōŏőơǒǫǭǿȍȏȫȭȯȱọỏốồổỗộớờởỡợ",
		'r': "ŕŗřȑȓ",
		's': "śŝşšșſ",
		't': "ţťŧț",
		'u': "ùúûüũūŭůűųưǔǖǘǚǜȕȗụủứừửữự",
		'w': "ŵ",
		'y': "ýÿŷȳỳỵỷỹ",
		'z': "źżž",
	}
	m := map[rune]rune{}
	for base, runes := range groups {
		for _, r := range runes {
			m[r] = base
		}
	}
	return m
}()
