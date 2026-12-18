package db

import (
	"strings"
	"unicode"
)

// Search on Postgres. SQLite's search_index is an FTS5 table whose
// unicode61 tokenizer (remove_diacritics 2) splits text into words of
// letters and digits, lower-cases them and removes diacritics. Postgres's
// own text search would tokenize by the server's locale and needs the
// unaccent extension for diacritics, so MediaVault makes the words itself,
// here, the same way on both sides of a search: SearchTerms for the text
// stored in a row's terms (a tsvector built from the words as they are),
// SearchWord for each word of a query.

// SearchTerms splits text into the words a search can find, normalised by
// SearchWord.
func SearchTerms(text string) []string {
	words := SplitSearchWords(text)
	for i, w := range words {
		words[i] = SearchWord(w)
	}
	return words
}

// SplitSearchWords splits text into words of letters and digits, as the
// FTS5 tokenizer does. Combining marks (Unicode Mn) are dropped first, so
// text in decomposed form ("e" + U+0301, as macOS and iOS produce) stays
// one word.
func SplitSearchWords(text string) []string {
	text = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return r
	}, text)
	return strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsNumber(r) })
}

// SearchWord lower-cases a word and removes the diacritics of Latin
// letters, one letter for one (ligatures such as æ and ß stay, as in FTS5).
func SearchWord(w string) string {
	var b strings.Builder
	b.Grow(len(w))
	for _, r := range strings.ToLower(w) {
		if f, ok := searchFold[r]; ok {
			r = f
		}
		b.WriteRune(r)
	}
	return b.String()
}

// searchFold maps lower-case Latin letters with diacritics (Latin-1
// Supplement, Latin Extended-A and the Vietnamese vowels of Latin Extended
// Additional) to their base letter.
var searchFold = func() map[rune]rune {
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

// InsertSearchRowPostgres adds a search_index row on Postgres. Its
// arguments are those of SQLite's insert (rowid, title, original title,
// overview, people, ref id, ref kind, library id) followed by the terms of
// the titles, of the people and of the overview (SearchTerms of each).
const InsertSearchRowPostgres = `INSERT INTO search_index (rowid, title, original_title, overview, people, ref_id, ref_kind, library_id, terms)
VALUES (?, ?, ?, ?, ?, ?, ?, ?,
    setweight(array_to_tsvector(CAST(? AS text[])), 'A') ||
    setweight(array_to_tsvector(CAST(? AS text[])), 'B') ||
    setweight(array_to_tsvector(CAST(? AS text[])), 'D'))`
