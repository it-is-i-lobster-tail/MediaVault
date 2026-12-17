package search

import (
	"slices"
	"strings"
)

// candidate is a scored document of the base (dd nil) or of the delta.
type candidate struct {
	score float64
	tie   int64
	kind  string
	idB   []byte
	dd    *deltaDoc
	doc   uint32
}

func (c *candidate) idString() string {
	if c.dd != nil {
		return c.dd.id
	}
	return string(c.idB)
}

func cmpID(a, b *candidate) int {
	switch {
	case a.dd != nil && b.dd != nil:
		return strings.Compare(a.dd.id, b.dd.id)
	case a.dd == nil && b.dd == nil:
		return compareBytes(a.idB, b.idB)
	case a.dd != nil:
		return -compareBytesString(b.idB, a.dd.id)
	default:
		return compareBytesString(a.idB, b.dd.id)
	}
}

func compareBytes(a, b []byte) int {
	return strings.Compare(string(a), string(b))
}

func compareBytesString(a []byte, b string) int {
	for i := 0; i < len(a) && i < len(b); i++ {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return len(a) - len(b)
}

// better orders hits: score, then tie-break, then kind and id, so equal
// scores still come out in one order.
func better(a, b *candidate) bool {
	if a.score != b.score {
		return a.score > b.score
	}
	if a.tie != b.tie {
		return a.tie > b.tie
	}
	if a.kind != b.kind {
		return a.kind < b.kind
	}
	return cmpID(a, b) < 0
}

// topK keeps the best limit candidates in a heap whose root is the worst.
// A base document matching the driving word through several terms is
// reached once per term; base tells which are held so it enters once. An
// evicted one cannot come back: it was worse than all that stayed.
type topK struct {
	limit int
	h     []candidate
	base  map[uint32]struct{}
}

func (k *topK) worse(i, j int) bool { return better(&k.h[j], &k.h[i]) }

func (k *topK) offer(c candidate) {
	if c.dd == nil {
		if _, ok := k.base[c.doc]; ok {
			return
		}
		if k.base == nil {
			k.base = map[uint32]struct{}{}
		}
	}
	if len(k.h) < k.limit {
		if c.dd == nil {
			k.base[c.doc] = struct{}{}
		}
		k.h = append(k.h, c)
		for i := len(k.h) - 1; i > 0; {
			p := (i - 1) / 2
			if !k.worse(i, p) {
				break
			}
			k.h[i], k.h[p] = k.h[p], k.h[i]
			i = p
		}
		return
	}
	if !better(&c, &k.h[0]) {
		return
	}
	if k.h[0].dd == nil {
		delete(k.base, k.h[0].doc)
	}
	if c.dd == nil {
		k.base[c.doc] = struct{}{}
	}
	k.h[0] = c
	for i := 0; ; {
		l, r, m := 2*i+1, 2*i+2, i
		if l < len(k.h) && k.worse(l, m) {
			m = l
		}
		if r < len(k.h) && k.worse(r, m) {
			m = r
		}
		if m == i {
			break
		}
		k.h[i], k.h[m] = k.h[m], k.h[i]
		i = m
	}
}

// admits says whether a candidate's score could still enter the heap:
// a cheap test before kind and id are looked at.
func (k *topK) admits(score float64) bool {
	return len(k.h) < k.limit || score >= k.h[0].score
}

// Search returns the documents matching every word of q.Text, best first.
func (ix *Index) Search(q Query) []Hit {
	words := parseQuery(q.Text)
	if len(words) == 0 {
		return nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	v := ix.cur.Load()
	top := &topK{limit: limit}
	norm := float64(len(words)) * ix.maxWeight

	matches := make([]wordMatch, len(words))
	for i, w := range words {
		matches[i] = resolveWord(v.base, w, i == len(words)-1)
	}
	ix.searchBase(v, q, matches, norm, top)
	ix.searchDelta(v, q, matches, norm, top)

	slices.SortFunc(top.h, func(a, b candidate) int {
		if better(&a, &b) {
			return -1
		}
		return 1
	})
	hits := make([]Hit, len(top.h))
	for i := range top.h {
		c := &top.h[i]
		h := Hit{Kind: c.kind, ID: c.idString(), Score: c.score}
		if c.dd != nil {
			h.Scope = c.dd.scope
		} else {
			h.Scope = v.base.scopes[v.base.scope[c.doc]]
		}
		hits[i] = h
	}
	return hits
}

// searchBase reads the postings of the most selective word and scores
// each document from its forward entries, so the other words cost a scan
// of a handful of entries rather than a posting-list intersection.
func (ix *Index) searchBase(v *view, q Query, matches []wordMatch, norm float64, top *topK) {
	s := v.base
	g := 0
	for i := range matches {
		m := &matches[i]
		if m.cost == 0 {
			return
		}
		if m.cost < matches[g].cost {
			g = i
		}
	}
	var kindOK, scopeOK []bool
	if len(q.Kinds) > 0 {
		kindOK = make([]bool, len(s.kinds))
		for _, k := range q.Kinds {
			if i := slices.Index(s.kinds, k); i >= 0 {
				kindOK[i] = true
			}
		}
	}
	if !q.Scopes.All {
		scopeOK = make([]bool, len(s.scopes))
		if i, ok := s.scopeIdx[""]; ok {
			scopeOK[i] = true
		}
		for _, id := range q.Scopes.IDs {
			if i, ok := s.scopeIdx[id]; ok {
				scopeOK[i] = true
			}
		}
	}
	nf := s.nfields
	gm := &matches[g]
	// The best the other words can add, in the units of a normalised
	// score times the word count; with the posting's own bound this skips
	// most postings of a common word without touching the document.
	others := 0.0
	for i := range matches {
		if i == g {
			continue
		}
		m := &matches[i]
		switch {
		case m.exact != noDoc:
			others += factorExact
		case m.lo < m.hi:
			others += factorPrefix
		default:
			others += factorTypo
		}
	}
	const slack = 1 + 1e-9 // rounding must never skip a document that qualifies
	words := float64(len(matches))
	visit := func(t uint32) {
		fg := gm.factor(t)
		if len(top.h) == top.limit && (others+fg)/words*slack < top.h[0].score {
			return
		}
		lo, hi := s.postOff[t], s.postOff[t+1]
		for pi := lo; pi < hi; pi++ {
			d := s.postings[pi]
			if len(top.h) == top.limit && (others+fg*float64(s.postBest[pi])/255)/words*slack < top.h[0].score {
				continue
			}
			if kindOK != nil && !kindOK[s.kind[d]] {
				continue
			}
			if scopeOK != nil && !scopeOK[s.scope[d]] {
				continue
			}
			if !alive(s.killed[d].Load(), v.seq) {
				continue
			}
			ents := s.entries(d)
			fl := s.fieldLen[int(d)*nf : int(d)*nf+nf]
			total := 0.0
			for i := range matches {
				m := &matches[i]
				best := 0.0
				for _, e := range ents {
					if f := m.factor(e & termMask); f > 0 {
						fld := e >> termBits
						best = max(best, contribution(ix.weights[fld], f, fl[fld]))
					}
				}
				if best == 0 {
					total = 0
					break
				}
				total += best
			}
			if total == 0 {
				continue
			}
			score := total / norm
			if !top.admits(score) {
				continue
			}
			top.offer(candidate{score: score, tie: s.tie[d], kind: s.kinds[s.kind[d]], idB: s.id(d), doc: d})
		}
	}
	// Best matches first, so the heap's floor rises early and prunes more.
	if gm.prefix {
		for t := gm.lo; t < gm.hi; t++ {
			if t == gm.exact {
				visit(t)
			}
		}
		for t := gm.lo; t < gm.hi; t++ {
			if t != gm.exact {
				visit(t)
			}
		}
	} else if gm.exact != noDoc {
		visit(gm.exact)
	}
	for _, t := range gm.typos {
		visit(t)
	}
}

// searchDelta scores every live delta document: the delta is kept small
// enough that a scan is cheaper than indexing it.
func (ix *Index) searchDelta(v *view, q Query, matches []wordMatch, norm float64, top *topK) {
	if len(v.delta) == 0 {
		return
	}
	var kinds, scopes map[string]bool
	if len(q.Kinds) > 0 {
		kinds = map[string]bool{}
		for _, k := range q.Kinds {
			kinds[k] = true
		}
	}
	if !q.Scopes.All {
		scopes = map[string]bool{"": true}
		for _, id := range q.Scopes.IDs {
			scopes[id] = true
		}
	}
	for _, dd := range v.delta {
		if !alive(dd.killed.Load(), v.seq) {
			continue
		}
		if kinds != nil && !kinds[dd.kind] {
			continue
		}
		if scopes != nil && !scopes[dd.scope] {
			continue
		}
		total := 0.0
		for i := range matches {
			m := &matches[i]
			best := 0.0
			for f, ts := range dd.terms {
				for _, t := range ts {
					if fa := m.factorString(t); fa > 0 {
						best = max(best, contribution(ix.weights[f], fa, dd.fieldLen[f]))
					}
				}
			}
			if best == 0 {
				total = 0
				break
			}
			total += best
		}
		if total == 0 {
			continue
		}
		top.offer(candidate{score: total / norm, tie: dd.tie, kind: dd.kind, dd: dd})
	}
}
