package search

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"unicode/utf8"
)

// A forward-index entry is a term number in the low bits and a field
// number in the top fieldBits bits, so a document's entries are one
// []uint32 with no pointers.
const (
	fieldBits = 3
	termBits  = 32 - fieldBits
	termMask  = 1<<termBits - 1
	maxTerms  = 1 << termBits

	// Terms outside these rune lengths cannot be one edit from a query
	// word that gets typo matching (5 to MaxWordRunes runes).
	minTypoTermRunes = typoMinRunes - 1
	maxTypoTermRunes = MaxWordRunes + 1

	noDoc = ^uint32(0)
)

// segment is an immutable base: every term in one sorted byte arena, every
// posting list in one []uint32, the documents as parallel arrays. Only
// killed changes after publication, by atomic stores.
type segment struct {
	nfields int
	rel     []float64 // field weight over the heaviest field's

	termArena []byte
	termOff   []uint32 // nterms+1
	postOff   []uint32 // nterms+1, into postings
	postings  []uint32 // doc numbers, ascending per term
	postBest  []uint8  // per posting: bound on the term's relative weight there
	dels      []uint64 // deletion hash<<32 | term, ascending

	fwdOff   []uint32 // ndocs+1, into fwd
	fwd      []uint32 // entries, ascending by term then field per doc
	fieldLen []uint8  // ndocs*nfields, words per field (capped at 255)
	kind     []uint16
	kinds    []string
	scope    []uint32
	scopes   []string
	scopeIdx map[string]uint32
	tie      []int64
	idArena  []byte
	idOff    []uint32 // ndocs+1
	keyHash  []uint64 // ascending, parallel to keyDoc
	keyDoc   []uint32
	sorted   []uint32        // doc numbers in (kind, id) byte order, for paging keys
	killed   []atomic.Uint64 // change number that removed the doc, 0 = alive
}

func emptySegment(rel []float64) *segment {
	return &segment{nfields: len(rel), rel: rel, termOff: []uint32{0}, postOff: []uint32{0},
		fwdOff: []uint32{0}, idOff: []uint32{0}, scopeIdx: map[string]uint32{}}
}

func (s *segment) numDocs() int  { return len(s.tie) }
func (s *segment) numTerms() int { return len(s.termOff) - 1 }

func (s *segment) term(t uint32) []byte { return s.termArena[s.termOff[t]:s.termOff[t+1]] }
func (s *segment) id(d uint32) []byte   { return s.idArena[s.idOff[d]:s.idOff[d+1]] }
func (s *segment) entries(d uint32) []uint32 {
	return s.fwd[s.fwdOff[d]:s.fwdOff[d+1]]
}

func (s *segment) bytes() int64 {
	n := int64(cap(s.termArena)) + 4*int64(cap(s.termOff)+cap(s.postOff)+cap(s.postings)) + int64(cap(s.postBest)) +
		8*int64(cap(s.dels)) + 4*int64(cap(s.fwdOff)+cap(s.fwd)) + int64(cap(s.fieldLen)) +
		2*int64(cap(s.kind)) + 4*int64(cap(s.scope)) + 8*int64(cap(s.tie)) +
		int64(cap(s.idArena)) + 4*int64(cap(s.idOff)) + 12*int64(cap(s.keyHash)) + 4*int64(cap(s.sorted)) + 8*int64(cap(s.killed))
	for _, k := range s.kinds {
		n += 16 + int64(len(k))
	}
	for _, sc := range s.scopes {
		n += 48 + 2*int64(len(sc))
	}
	return n
}

// findTerm returns the number of term b.
func (s *segment) findTerm(b []byte) (uint32, bool) {
	n := s.numTerms()
	i := sort.Search(n, func(i int) bool { return bytes.Compare(s.term(uint32(i)), b) >= 0 })
	if i < n && bytes.Equal(s.term(uint32(i)), b) {
		return uint32(i), true
	}
	return 0, false
}

// prefixRange returns the terms that start with p: terms are sorted by
// bytes, so they are one run.
func (s *segment) prefixRange(p []byte) (lo, hi uint32) {
	n := s.numTerms()
	l := sort.Search(n, func(i int) bool { return bytes.Compare(s.term(uint32(i)), p) >= 0 })
	h := l + sort.Search(n-l, func(i int) bool {
		t := s.term(uint32(l + i))
		return bytes.Compare(t[:min(len(t), len(p))], p) > 0
	})
	return uint32(l), uint32(h)
}

// delLookup calls fn for every term with a one-rune deletion hashing to h.
func (s *segment) delLookup(h uint32, fn func(t uint32)) {
	key := uint64(h) << 32
	i, _ := slices.BinarySearch(s.dels, key)
	for ; i < len(s.dels) && s.dels[i]>>32 == uint64(h); i++ {
		fn(uint32(s.dels[i]))
	}
}

// cmpDocKey orders document d's key against kind and id, in byte order.
func (s *segment) cmpDocKey(d uint32, kind, id string) int {
	if c := strings.Compare(s.kinds[s.kind[d]], kind); c != 0 {
		return c
	}
	return compareBytesString(s.id(d), id)
}

// cmpDocs orders documents a and b of s by key, in byte order.
func (s *segment) cmpDocs(a, b uint32) int {
	if c := strings.Compare(s.kinds[s.kind[a]], s.kinds[s.kind[b]]); c != 0 {
		return c
	}
	return bytes.Compare(s.id(a), s.id(b))
}

// sortedKeys lists the doc numbers of s in (kind, id) byte order.
func (s *segment) sortedKeys() []uint32 {
	out := make([]uint32, s.numDocs())
	for d := range out {
		out[d] = uint32(d)
	}
	slices.SortFunc(out, s.cmpDocs)
	return out
}

// findDoc returns the document with kind and id, dead or alive.
func (s *segment) findDoc(kind, id string) (uint32, bool) {
	h := keyHash(kind, id)
	i, _ := slices.BinarySearch(s.keyHash, h)
	for ; i < len(s.keyHash) && s.keyHash[i] == h; i++ {
		d := s.keyDoc[i]
		if s.kinds[s.kind[d]] == kind && string(s.id(d)) == id {
			return d, true
		}
	}
	return 0, false
}

const (
	fnvOffset = 14695981039346656037
	fnvPrime  = 1099511628211
)

func keyHash(kind, id string) uint64 {
	h := uint64(fnvOffset)
	for i := 0; i < len(kind); i++ {
		h = (h ^ uint64(kind[i])) * fnvPrime
	}
	h *= fnvPrime // the separator byte 0
	for i := 0; i < len(id); i++ {
		h = (h ^ uint64(id[i])) * fnvPrime
	}
	return h
}

// hashSkip hashes b without b[from:to], so a deletion is hashed without
// being built.
func hashSkip(b []byte, from, to int) uint32 {
	h := uint64(fnvOffset)
	for i := 0; i < from; i++ {
		h = (h ^ uint64(b[i])) * fnvPrime
	}
	for i := to; i < len(b); i++ {
		h = (h ^ uint64(b[i])) * fnvPrime
	}
	return uint32(h ^ h>>32)
}

// forEachDeletion calls fn with the byte span of every rune of w whose
// removal gives a distinct string: in a run of one rune, only the first.
func forEachDeletion(w []byte, fn func(from, to int)) {
	prev := rune(-1)
	for i := 0; i < len(w); {
		r, size := utf8.DecodeRune(w[i:])
		if r != prev {
			fn(i, i+size)
		}
		prev = r
		i += size
	}
}

// appendDeletions adds the deletion-neighbourhood entries of term t.
func appendDeletions(dst []uint64, term []byte, t uint32) []uint64 {
	if n := utf8.RuneCount(term); n < minTypoTermRunes || n > maxTypoTermRunes {
		return dst
	}
	forEachDeletion(term, func(from, to int) {
		dst = append(dst, uint64(hashSkip(term, from, to))<<32|uint64(t))
	})
	return dst
}

func cmpEntry(a, b uint32) int {
	if c := int(a&termMask) - int(b&termMask); c != 0 {
		return c
	}
	return int(a>>termBits) - int(b>>termBits)
}

// sortEntries orders one document's entries; documents have a handful.
func sortEntries(e []uint32) {
	for i := 1; i < len(e); i++ {
		for j := i; j > 0 && cmpEntry(e[j-1], e[j]) > 0; j-- {
			e[j-1], e[j] = e[j], e[j-1]
		}
	}
}

// bestCode rounds up a relative contribution in (0, 1] to a byte, so a
// bound read from it is never below the real score.
func bestCode(x float64) uint8 {
	return uint8(min(255, int(x*255)+1))
}

// postingsFrom inverts a forward index whose entries are sorted per doc,
// with each posting's best relative weight times length factor.
func (s *segment) postingsFrom(nterms int) {
	fwdOff, fwd, nf := s.fwdOff, s.fwd, s.nfields
	postOff := make([]uint32, nterms+1)
	ndocs := len(fwdOff) - 1
	for d := range ndocs {
		prev := uint32(noDoc)
		for _, e := range fwd[fwdOff[d]:fwdOff[d+1]] {
			if t := e & termMask; t != prev {
				postOff[t+1]++
				prev = t
			}
		}
	}
	for t := range nterms {
		postOff[t+1] += postOff[t]
	}
	postings := make([]uint32, postOff[nterms])
	best := make([]uint8, postOff[nterms])
	fill := slices.Clone(postOff[:nterms])
	for d := range ndocs {
		prev := uint32(noDoc)
		for _, e := range fwd[fwdOff[d]:fwdOff[d+1]] {
			t, f := e&termMask, e>>termBits
			c := bestCode(s.rel[f] * lenFactor(s.fieldLen[d*nf+int(f)]))
			if t != prev {
				postings[fill[t]] = uint32(d)
				best[fill[t]] = c
				fill[t]++
				prev = t
			} else {
				best[fill[t]-1] = max(best[fill[t]-1], c)
			}
		}
	}
	s.postOff, s.postings, s.postBest = postOff, postings, best
}

// builder collects documents for Load. Term numbers are given in order of
// first sight and renumbered in byte order by finish.
type builder struct {
	nfields  int
	rel      []float64
	termMap  map[string]uint32
	terms    []string
	fwdOff   []uint32
	fwd      []uint32
	fieldLen []uint8
	kind     []uint16
	kinds    []string
	kindIdx  map[string]uint16
	scope    []uint32
	scopes   []string
	scopeIdx map[string]uint32
	tie      []int64
	idArena  []byte
	idOff    []uint32
}

func newBuilder(rel []float64) *builder {
	return &builder{nfields: len(rel), rel: rel, termMap: map[string]uint32{}, fwdOff: []uint32{0},
		kindIdx: map[string]uint16{}, scopeIdx: map[string]uint32{}, idOff: []uint32{0}}
}

func (b *builder) add(d *Document) error {
	if len(b.tie) == int(noDoc) {
		return fmt.Errorf("too many documents")
	}
	ki, ok := b.kindIdx[d.Kind]
	if !ok {
		if len(b.kinds) > 0xffff {
			return fmt.Errorf("too many kinds")
		}
		ki = uint16(len(b.kinds))
		b.kinds = append(b.kinds, d.Kind)
		b.kindIdx[d.Kind] = ki
	}
	si, ok := b.scopeIdx[d.Scope]
	if !ok {
		si = uint32(len(b.scopes))
		b.scopes = append(b.scopes, d.Scope)
		b.scopeIdx[d.Scope] = si
	}
	start := len(b.fwd)
	for f := range b.nfields {
		var words []string
		if f < len(d.Fields) {
			words = Terms(d.Fields[f])
		}
		b.fieldLen = append(b.fieldLen, uint8(min(len(words), 255)))
		for _, w := range words {
			t, ok := b.termMap[w]
			if !ok {
				if len(b.terms) == maxTerms {
					return fmt.Errorf("too many distinct terms")
				}
				t = uint32(len(b.terms))
				b.terms = append(b.terms, w)
				b.termMap[w] = t
			}
			b.fwd = append(b.fwd, t|uint32(f)<<termBits)
		}
	}
	e := b.fwd[start:]
	slices.SortFunc(e, cmpEntry)
	b.fwd = b.fwd[:start+len(slices.Compact(e))]
	b.fwdOff = append(b.fwdOff, uint32(len(b.fwd)))
	b.kind = append(b.kind, ki)
	b.scope = append(b.scope, si)
	b.tie = append(b.tie, d.Tie)
	b.idArena = append(b.idArena, d.ID...)
	b.idOff = append(b.idOff, uint32(len(b.idArena)))
	return nil
}

// finish drops all but the last document of each key, renumbers terms in
// byte order and builds the segment.
func (b *builder) finish() *segment {
	n := len(b.tie)
	type kd struct {
		h uint64
		d uint32
	}
	keys := make([]kd, n)
	for d := range n {
		keys[d] = kd{keyHash(b.kinds[b.kind[d]], string(b.idArena[b.idOff[d]:b.idOff[d+1]])), uint32(d)}
	}
	slices.SortFunc(keys, func(a, c kd) int {
		if a.h != c.h {
			if a.h < c.h {
				return -1
			}
			return 1
		}
		return int(a.d) - int(c.d)
	})
	dead := make([]bool, n)
	sameKey := func(a, c uint32) bool {
		return b.kind[a] == b.kind[c] && bytes.Equal(b.idArena[b.idOff[a]:b.idOff[a+1]], b.idArena[b.idOff[c]:b.idOff[c+1]])
	}
	for i := 0; i < len(keys); {
		j := i + 1
		for j < len(keys) && keys[j].h == keys[i].h {
			j++
		}
		for x := i; x < j; x++ {
			for y := x + 1; y < j; y++ {
				if sameKey(keys[x].d, keys[y].d) {
					dead[keys[x].d] = true
					break
				}
			}
		}
		i = j
	}

	used := make([]bool, len(b.terms))
	for d := range n {
		if dead[d] {
			continue
		}
		for _, e := range b.fwd[b.fwdOff[d]:b.fwdOff[d+1]] {
			used[e&termMask] = true
		}
	}
	order := make([]uint32, 0, len(b.terms))
	for t, u := range used {
		if u {
			order = append(order, uint32(t))
		}
	}
	slices.SortFunc(order, func(x, y uint32) int { return strings.Compare(b.terms[x], b.terms[y]) })
	rank := make([]uint32, len(b.terms))
	s := &segment{nfields: b.nfields, rel: b.rel, kinds: b.kinds, scopes: b.scopes, scopeIdx: b.scopeIdx}
	s.termOff = make([]uint32, 1, len(order)+1)
	size := 0
	for _, t := range order {
		size += len(b.terms[t])
	}
	s.termArena = make([]byte, 0, size)
	for i, t := range order {
		rank[t] = uint32(i)
		s.termArena = append(s.termArena, b.terms[t]...)
		s.termOff = append(s.termOff, uint32(len(s.termArena)))
	}
	b.terms, b.termMap = nil, nil

	live := 0
	for _, x := range dead {
		if !x {
			live++
		}
	}
	remap := make([]uint32, n)
	s.fwdOff = make([]uint32, 1, live+1)
	s.fwd = make([]uint32, 0, len(b.fwd))
	s.fieldLen = make([]uint8, 0, live*b.nfields)
	s.kind = make([]uint16, 0, live)
	s.scope = make([]uint32, 0, live)
	s.tie = make([]int64, 0, live)
	s.idOff = make([]uint32, 1, live+1)
	s.idArena = make([]byte, 0, len(b.idArena))
	for d := range n {
		if dead[d] {
			remap[d] = noDoc
			continue
		}
		remap[d] = uint32(len(s.tie))
		start := len(s.fwd)
		for _, e := range b.fwd[b.fwdOff[d]:b.fwdOff[d+1]] {
			s.fwd = append(s.fwd, rank[e&termMask]|e&^termMask)
		}
		sortEntries(s.fwd[start:])
		s.fwdOff = append(s.fwdOff, uint32(len(s.fwd)))
		s.fieldLen = append(s.fieldLen, b.fieldLen[d*b.nfields:(d+1)*b.nfields]...)
		s.kind = append(s.kind, b.kind[d])
		s.scope = append(s.scope, b.scope[d])
		s.tie = append(s.tie, b.tie[d])
		s.idArena = append(s.idArena, b.idArena[b.idOff[d]:b.idOff[d+1]]...)
		s.idOff = append(s.idOff, uint32(len(s.idArena)))
	}
	b.fwd, b.idArena = nil, nil

	s.postingsFrom(len(order))
	for t := range len(order) {
		s.dels = appendDeletions(s.dels, s.term(uint32(t)), uint32(t))
	}
	slices.Sort(s.dels)
	s.dels = slices.Clip(s.dels)

	s.keyHash = make([]uint64, 0, live)
	s.keyDoc = make([]uint32, 0, live)
	for _, k := range keys {
		if nd := remap[k.d]; nd != noDoc {
			s.keyHash = append(s.keyHash, k.h)
			s.keyDoc = append(s.keyDoc, nd)
		}
	}
	s.sorted = s.sortedKeys()
	s.killed = make([]atomic.Uint64, live)
	return s
}

// mergeSegment builds a new base from the documents of base and delta
// alive at change seq. Live base documents keep their order and come
// first, so every array is remapped in one pass without re-sorting; only
// the delta's own terms, deletions and keys are sorted. remapB and remapD
// give the new number of each base and delta document alive at seq.
func mergeSegment(ctx context.Context, base *segment, delta []*deltaDoc, seq uint64) (nb *segment, remapB, remapD []uint32, err error) {
	nf := base.nfields
	remapB = make([]uint32, base.numDocs())
	n := 0
	for d := range remapB {
		if alive(base.killed[d].Load(), seq) {
			remapB[d] = uint32(n)
			n++
		} else {
			remapB[d] = noDoc
		}
	}
	nBase := n
	remapD = make([]uint32, len(delta))
	var liveDelta []*deltaDoc
	for j, dd := range delta {
		if alive(dd.killed.Load(), seq) {
			remapD[j] = uint32(n)
			n++
			liveDelta = append(liveDelta, dd)
		} else {
			remapD[j] = noDoc
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}

	// Terms: the base's still used, plus the delta's.
	used := make([]bool, base.numTerms())
	for d, nd := range remapB {
		if nd != noDoc {
			for _, e := range base.entries(uint32(d)) {
				used[e&termMask] = true
			}
		}
	}
	var dterms []string
	for _, dd := range liveDelta {
		for _, ts := range dd.terms {
			dterms = append(dterms, ts...)
		}
	}
	slices.Sort(dterms)
	dterms = slices.Compact(dterms)
	var newTerms []string // delta terms the base lacks, sorted
	for _, t := range dterms {
		if bt, ok := base.findTerm([]byte(t)); ok {
			used[bt] = true
		} else {
			newTerms = append(newTerms, t)
		}
	}
	if base.numTerms()+len(newTerms) > maxTerms {
		return nil, nil, nil, fmt.Errorf("too many distinct terms")
	}
	nb = &segment{nfields: nf, rel: base.rel}
	termMapB := make([]uint32, base.numTerms())
	deltaTerm := make(map[string]uint32, len(dterms))
	nb.termOff = []uint32{0}
	nb.termArena = make([]byte, 0, len(base.termArena))
	bi, ni := 0, 0
	nt := uint32(0)
	push := func(b []byte) {
		nb.termArena = append(nb.termArena, b...)
		nb.termOff = append(nb.termOff, uint32(len(nb.termArena)))
		nt++
	}
	var newIDs []uint32
	for bi < base.numTerms() || ni < len(newTerms) {
		for bi < base.numTerms() && !used[bi] {
			termMapB[bi] = noDoc
			bi++
		}
		if bi >= base.numTerms() && ni >= len(newTerms) {
			break
		}
		if ni < len(newTerms) && (bi >= base.numTerms() || strings.Compare(newTerms[ni], string(base.term(uint32(bi)))) < 0) {
			deltaTerm[newTerms[ni]] = nt
			newIDs = append(newIDs, nt)
			push([]byte(newTerms[ni]))
			ni++
			continue
		}
		termMapB[bi] = nt
		push(base.term(uint32(bi)))
		bi++
	}
	for _, t := range dterms {
		if _, ok := deltaTerm[t]; !ok {
			bt, _ := base.findTerm([]byte(t))
			deltaTerm[t] = termMapB[bt]
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}

	// Documents.
	nb.kinds = slices.Clone(base.kinds)
	kindIdx := make(map[string]uint16, len(nb.kinds))
	for i, k := range nb.kinds {
		kindIdx[k] = uint16(i)
	}
	nb.scopes = slices.Clone(base.scopes)
	nb.scopeIdx = make(map[string]uint32, len(nb.scopes))
	for i, sc := range nb.scopes {
		nb.scopeIdx[sc] = uint32(i)
	}
	nb.fwdOff = make([]uint32, 1, n+1)
	nb.fwd = make([]uint32, 0, len(base.fwd))
	nb.fieldLen = make([]uint8, 0, n*nf)
	nb.kind = make([]uint16, 0, n)
	nb.scope = make([]uint32, 0, n)
	nb.tie = make([]int64, 0, n)
	nb.idOff = make([]uint32, 1, n+1)
	nb.idArena = make([]byte, 0, len(base.idArena))
	for d, nd := range remapB {
		if nd == noDoc {
			continue
		}
		for _, e := range base.entries(uint32(d)) {
			nb.fwd = append(nb.fwd, termMapB[e&termMask]|e&^termMask)
		}
		nb.fwdOff = append(nb.fwdOff, uint32(len(nb.fwd)))
		nb.fieldLen = append(nb.fieldLen, base.fieldLen[d*nf:(d+1)*nf]...)
		nb.kind = append(nb.kind, base.kind[d])
		nb.scope = append(nb.scope, base.scope[d])
		nb.tie = append(nb.tie, base.tie[d])
		nb.idArena = append(nb.idArena, base.id(uint32(d))...)
		nb.idOff = append(nb.idOff, uint32(len(nb.idArena)))
	}
	for _, dd := range liveDelta {
		ki, ok := kindIdx[dd.kind]
		if !ok {
			if len(nb.kinds) > 0xffff {
				return nil, nil, nil, fmt.Errorf("too many kinds")
			}
			ki = uint16(len(nb.kinds))
			nb.kinds = append(nb.kinds, dd.kind)
			kindIdx[dd.kind] = ki
		}
		si, ok := nb.scopeIdx[dd.scope]
		if !ok {
			si = uint32(len(nb.scopes))
			nb.scopes = append(nb.scopes, dd.scope)
			nb.scopeIdx[dd.scope] = si
		}
		start := len(nb.fwd)
		for f, ts := range dd.terms {
			for _, t := range ts {
				nb.fwd = append(nb.fwd, deltaTerm[t]|uint32(f)<<termBits)
			}
		}
		sortEntries(nb.fwd[start:])
		nb.fwdOff = append(nb.fwdOff, uint32(len(nb.fwd)))
		nb.fieldLen = append(nb.fieldLen, dd.fieldLen...)
		nb.kind = append(nb.kind, ki)
		nb.scope = append(nb.scope, si)
		nb.tie = append(nb.tie, dd.tie)
		nb.idArena = append(nb.idArena, dd.id...)
		nb.idOff = append(nb.idOff, uint32(len(nb.idArena)))
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}

	nb.postingsFrom(nb.numTerms())
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}

	// Deletions: the base's renumbered (order kept, as renumbering is
	// monotonic), merged with the new terms'.
	var add []uint64
	for _, t := range newIDs {
		add = appendDeletions(add, nb.term(t), t)
	}
	slices.Sort(add)
	nb.dels = make([]uint64, 0, len(base.dels)+len(add))
	ai := 0
	for _, e := range base.dels {
		t := termMapB[uint32(e)]
		if t == noDoc {
			continue
		}
		e = e&^0xffffffff | uint64(t)
		for ai < len(add) && add[ai] < e {
			nb.dels = append(nb.dels, add[ai])
			ai++
		}
		nb.dels = append(nb.dels, e)
	}
	nb.dels = append(nb.dels, add[ai:]...)

	// Keys, the same way.
	type kd struct {
		h uint64
		d uint32
	}
	addK := make([]kd, len(liveDelta))
	for j, dd := range liveDelta {
		addK[j] = kd{keyHash(dd.kind, dd.id), uint32(nBase + j)}
	}
	slices.SortFunc(addK, func(a, c kd) int {
		if a.h != c.h {
			if a.h < c.h {
				return -1
			}
			return 1
		}
		return int(a.d) - int(c.d)
	})
	nb.keyHash = make([]uint64, 0, n)
	nb.keyDoc = make([]uint32, 0, n)
	ai = 0
	for i, h := range base.keyHash {
		d := remapB[base.keyDoc[i]]
		if d == noDoc {
			continue
		}
		for ai < len(addK) && addK[ai].h < h {
			nb.keyHash = append(nb.keyHash, addK[ai].h)
			nb.keyDoc = append(nb.keyDoc, addK[ai].d)
			ai++
		}
		nb.keyHash = append(nb.keyHash, h)
		nb.keyDoc = append(nb.keyDoc, d)
	}
	for ; ai < len(addK); ai++ {
		nb.keyHash = append(nb.keyHash, addK[ai].h)
		nb.keyDoc = append(nb.keyDoc, addK[ai].d)
	}
	// Key order: the base's, renumbered, merged with the delta's sorted.
	addS := make([]uint32, len(liveDelta))
	for j := range liveDelta {
		addS[j] = uint32(nBase + j)
	}
	slices.SortFunc(addS, nb.cmpDocs)
	nb.sorted = make([]uint32, 0, n)
	ai = 0
	for _, d := range base.sorted {
		nd := remapB[d]
		if nd == noDoc {
			continue
		}
		for ai < len(addS) && nb.cmpDocs(addS[ai], nd) < 0 {
			nb.sorted = append(nb.sorted, addS[ai])
			ai++
		}
		nb.sorted = append(nb.sorted, nd)
	}
	nb.sorted = append(nb.sorted, addS[ai:]...)
	nb.killed = make([]atomic.Uint64, n)
	return nb, remapB, remapD, nil
}
