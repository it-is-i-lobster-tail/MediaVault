package search

import (
	"slices"
	"strings"
)

// Key names one document of an index.
type Key struct{ Kind, ID string }

func cmpKey(a, b Key) int {
	if c := strings.Compare(a.Kind, b.Kind); c != 0 {
		return c
	}
	return strings.Compare(a.ID, b.ID)
}

// Keys lists, in (kind, id) byte order, up to limit keys of the documents
// the index holds now that come after `after` and whose scope keep
// accepts (nil keeps every one). It reads one view, so a change made
// meanwhile is either in the answer or not. It walks every document: it
// is for paging through a copy of the index, not for answering searches.
func (ix *Index) Keys(after Key, limit int, keep func(scope string) bool) []Key {
	if limit <= 0 {
		return nil
	}
	v := ix.cur.Load()
	var out []Key
	s := v.base
	for d := range uint32(s.numDocs()) {
		if !alive(s.killed[d].Load(), v.seq) {
			continue
		}
		kind := s.kinds[s.kind[d]]
		c := strings.Compare(kind, after.Kind)
		if c == 0 {
			c = compareBytesString(s.id(d), after.ID)
		}
		if c > 0 && (keep == nil || keep(s.scopes[s.scope[d]])) {
			out = append(out, Key{kind, string(s.id(d))})
		}
	}
	for _, dd := range v.delta {
		k := Key{dd.kind, dd.id}
		if alive(dd.killed.Load(), v.seq) && cmpKey(k, after) > 0 && (keep == nil || keep(dd.scope)) {
			out = append(out, k)
		}
	}
	slices.SortFunc(out, cmpKey)
	return out[:min(limit, len(out))]
}
