package search

import (
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

// reference is the naive engine the real one is checked against: every
// search reads every document and matches words by brute force.
type reference struct {
	weights []float64
	docs    map[docKey]Document
}

func newReference(s Schema) *reference {
	r := &reference{docs: map[docKey]Document{}}
	for _, f := range s.Fields {
		r.weights = append(r.weights, f.Weight)
	}
	return r
}

func (r *reference) upsert(d Document)      { r.docs[docKey{d.Kind, d.ID}] = d }
func (r *reference) remove(kind, id string) { delete(r.docs, docKey{kind, id}) }
func (r *reference) load(docs []Document) {
	r.docs = map[docKey]Document{}
	for _, d := range docs {
		r.upsert(d)
	}
}

// osaDistance is the optimal string alignment distance by full dynamic
// programming, independent of the engine's one-edit check.
func osaDistance(a, b string) int {
	x, y := []rune(a), []rune(b)
	d := make([][]int, len(x)+1)
	for i := range d {
		d[i] = make([]int, len(y)+1)
		d[i][0] = i
	}
	for j := range d[0] {
		d[0][j] = j
	}
	for i := 1; i <= len(x); i++ {
		for j := 1; j <= len(y); j++ {
			cost := 1
			if x[i-1] == y[j-1] {
				cost = 0
			}
			d[i][j] = min(d[i-1][j]+1, d[i][j-1]+1, d[i-1][j-1]+cost)
			if i > 1 && j > 1 && x[i-1] == y[j-2] && x[i-2] == y[j-1] {
				d[i][j] = min(d[i][j], d[i-2][j-2]+1)
			}
		}
	}
	return d[len(x)][len(y)]
}

func (r *reference) search(q Query) []Hit {
	words := parseQuery(q.Text)
	if len(words) == 0 {
		return nil
	}
	maxW := slices.Max(r.weights)
	norm := float64(len(words)) * maxW
	var out []candidate
	for _, d := range r.docs {
		if len(q.Kinds) > 0 && !slices.Contains(q.Kinds, d.Kind) {
			continue
		}
		if !q.Scopes.All && d.Scope != "" && !slices.Contains(q.Scopes.IDs, d.Scope) {
			continue
		}
		total := 0.0
		for wi, w := range words {
			best := 0.0
			for f, text := range d.Fields {
				terms := db.SearchTerms(text)
				n := uint8(min(len(terms), 255))
				for _, t := range terms {
					fa := 0.0
					switch {
					case t == w:
						fa = factorExact
					case wi == len(words)-1 && strings.HasPrefix(t, w):
						fa = factorPrefix
					case utf8.RuneCountInString(w) >= typoMinRunes && osaDistance(w, t) == 1:
						fa = factorTypo
					}
					if fa > 0 {
						best = max(best, contribution(r.weights[f], fa, n))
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
		dd := &deltaDoc{kind: d.Kind, id: d.ID, scope: d.Scope}
		out = append(out, candidate{score: total / norm, tie: d.Tie, kind: d.Kind, dd: dd})
	}
	slices.SortFunc(out, func(a, b candidate) int {
		if better(&a, &b) {
			return -1
		}
		return 1
	})
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	limit = min(limit, MaxLimit)
	if len(out) > limit {
		out = out[:limit]
	}
	hits := make([]Hit, len(out))
	for i, c := range out {
		hits[i] = Hit{Kind: c.kind, ID: c.dd.id, Scope: c.dd.scope, Score: c.score}
	}
	return hits
}
