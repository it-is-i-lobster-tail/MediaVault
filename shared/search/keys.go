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
// meanwhile is either in the answer or not. A page costs a binary search
// of the base plus the documents it walks past (live ones keep refuses,
// and dead ones, which the next merge drops), plus a scan of the delta,
// which merges keep small: not the size of the index.
func (ix *Index) Keys(after Key, limit int, keep func(scope string) bool) []Key {
	if limit <= 0 {
		return nil
	}
	v := ix.cur.Load()
	s := v.base
	i, _ := slices.BinarySearchFunc(s.sorted, after, func(d uint32, k Key) int {
		if s.cmpDocKey(d, k.Kind, k.ID) <= 0 {
			return -1
		}
		return 1
	})
	var base []Key
	for ; i < len(s.sorted) && len(base) < limit; i++ {
		d := s.sorted[i]
		if alive(s.killed[d].Load(), v.seq) && (keep == nil || keep(s.scopes[s.scope[d]])) {
			base = append(base, Key{s.kinds[s.kind[d]], string(s.id(d))})
		}
	}
	var delta []Key
	for _, dd := range v.delta {
		k := Key{dd.kind, dd.id}
		if alive(dd.killed.Load(), v.seq) && cmpKey(k, after) > 0 && (keep == nil || keep(dd.scope)) {
			delta = append(delta, k)
		}
	}
	if len(delta) == 0 {
		return base
	}
	slices.SortFunc(delta, cmpKey)
	out := make([]Key, 0, min(limit, len(base)+len(delta)))
	for len(out) < limit && (len(base) > 0 || len(delta) > 0) {
		if len(delta) == 0 || len(base) > 0 && cmpKey(base[0], delta[0]) < 0 {
			out, base = append(out, base[0]), base[1:]
		} else {
			out, delta = append(out, delta[0]), delta[1:]
		}
	}
	return out
}
