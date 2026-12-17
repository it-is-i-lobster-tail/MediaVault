package search

import (
	"bytes"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// typoMinRunes is the shortest query word that also matches terms one
// edit away: shorter words have too many neighbours to be useful.
const typoMinRunes = 5

// Match factors: what a word is worth by how it matched.
const (
	factorExact  = 1.0
	factorPrefix = 0.8
	factorTypo   = 0.5
)

// parseQuery returns the words of a query, folded as document terms are:
// at most MaxQueryWords of them, each cut to MaxWordRunes runes.
func parseQuery(text string) []string {
	words := db.SplitSearchWords(text)
	if len(words) > MaxQueryWords {
		words = words[:MaxQueryWords]
	}
	for i, w := range words {
		w = db.SearchWord(w)
		if utf8.RuneCountInString(w) > MaxWordRunes {
			n := 0
			for j := range w {
				if n == MaxWordRunes {
					w = w[:j]
					break
				}
				n++
			}
		}
		words[i] = w
	}
	return words
}

// lenFactor favours short fields a little: a word that is the whole title
// beats the same word in a long one, but never by enough to beat a better
// match kind or a heavier field.
func lenFactor(n uint8) float64 { return 0.9 + 0.1/float64(max(n, 1)) }

// contribution is what one matched word is worth in one field.
func contribution(weight, factor float64, fieldLen uint8) float64 {
	return weight * factor * lenFactor(fieldLen)
}

// editDistance1 reports whether a and b are exactly one insertion,
// deletion, substitution or swap of adjacent runes apart.
func editDistance1(a, b string) bool {
	if a == b {
		return false
	}
	ra, rb := []rune(a), []rune(b)
	if len(ra) < len(rb) {
		ra, rb = rb, ra
	}
	switch len(ra) - len(rb) {
	case 0:
		i := 0
		for i < len(ra) && ra[i] == rb[i] {
			i++
		}
		if slices.Equal(ra[i+1:], rb[i+1:]) {
			return true
		}
		return i+1 < len(ra) && ra[i] == rb[i+1] && ra[i+1] == rb[i] && slices.Equal(ra[i+2:], rb[i+2:])
	case 1:
		i := 0
		for i < len(rb) && ra[i] == rb[i] {
			i++
		}
		return slices.Equal(ra[i+1:], rb[i:])
	}
	return false
}

// wordMatch is one query word resolved against a base: the terms it
// matches and how. For the last word, lo..hi are the terms it prefixes
// (the exact term among them); typos never overlap that run.
type wordMatch struct {
	text   string
	prefix bool
	typo   bool
	exact  uint32 // noDoc when absent
	lo, hi uint32
	typos  []uint32 // sorted
	cost   int      // postings to read if this word drives the search
}

func (m *wordMatch) factor(t uint32) float64 {
	switch {
	case t == m.exact:
		return factorExact
	case t >= m.lo && t < m.hi:
		return factorPrefix
	case len(m.typos) > 0:
		if _, ok := slices.BinarySearch(m.typos, t); ok {
			return factorTypo
		}
	}
	return 0
}

// factorString is factor for a delta document's term.
func (m *wordMatch) factorString(t string) float64 {
	switch {
	case t == m.text:
		return factorExact
	case m.prefix && strings.HasPrefix(t, m.text):
		return factorPrefix
	case m.typo && editDistance1(m.text, t):
		return factorTypo
	}
	return 0
}

func resolveWord(s *segment, w string, prefix bool) wordMatch {
	m := wordMatch{text: w, prefix: prefix, exact: noDoc, typo: utf8.RuneCountInString(w) >= typoMinRunes}
	wb := []byte(w)
	if t, ok := s.findTerm(wb); ok {
		m.exact = t
	}
	if prefix {
		m.lo, m.hi = s.prefixRange(wb)
		m.cost = int(s.postOff[m.hi] - s.postOff[m.lo])
	} else if m.exact != noDoc {
		m.cost = int(s.postOff[m.exact+1] - s.postOff[m.exact])
	}
	if !m.typo || s.numTerms() == 0 {
		return m
	}
	var cand []uint32
	add := func(t uint32) {
		if (t < m.lo || t >= m.hi) && t != m.exact {
			cand = append(cand, t)
		}
	}
	// Insertions: a term whose deletion is the word.
	s.delLookup(hashSkip(wb, 0, 0), add)
	buf := make([]byte, 0, len(wb))
	forEachDeletion(wb, func(from, to int) {
		buf = append(append(buf[:0], wb[:from]...), wb[to:]...)
		// Deletions: the word less one rune is a term.
		if t, ok := s.findTerm(buf); ok {
			add(t)
		}
		// Substitutions and swaps share a deletion with the word.
		s.delLookup(hashSkip(wb, from, to), add)
	})
	slices.Sort(cand)
	cand = slices.Compact(cand)
	for _, t := range cand {
		// Hashes collide and shared deletions over-match: check each.
		if tb := s.term(t); !bytes.Equal(tb, wb) && editDistance1(w, string(tb)) {
			m.typos = append(m.typos, t)
			m.cost += int(s.postOff[t+1] - s.postOff[t])
		}
	}
	return m
}
