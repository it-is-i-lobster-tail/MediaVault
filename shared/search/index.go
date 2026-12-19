package search

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"
)

// Limits of a schema and of a search.
const (
	// MaxFields is the most text fields a schema may have: a field number
	// shares a uint32 with the term number in the forward index.
	MaxFields = 1 << fieldBits
	// MaxQueryWords is the most words of a query that count; later ones
	// are ignored.
	MaxQueryWords = 8
	// MaxWordRunes is the length a query word is cut to.
	MaxWordRunes = 64
	// DefaultLimit is the number of hits a search with no limit returns.
	DefaultLimit = 20
	// MaxLimit is the most hits one search returns.
	MaxLimit = 1000
)

// ErrClosed is returned by changes to an index after Close.
var ErrClosed = errors.New("search: index closed")

// Field is one text field of a schema. Weight is what an exact match of a
// word in this field is worth relative to the other fields.
type Field struct {
	Name   string
	Weight float64
}

// Schema names an index and its text fields.
type Schema struct {
	Name   string
	Fields []Field
}

// Document is one searchable thing. Fields holds one string per schema
// field, in schema order (missing trailing fields are empty). Scope is the
// library the document belongs to; an empty scope is visible to everyone.
// Tie orders documents of equal score, higher first. The JSON names are
// the edge link's (SearchDocument in core/api/edge.yaml), which carries a
// document as it is: a field added here needs a name there.
type Document struct {
	Kind   string   `json:"kind"`
	ID     string   `json:"id"`
	Scope  string   `json:"scope"`
	Fields []string `json:"fields"`
	Tie    int64    `json:"tie"`
}

// Scopes is the allow rule of a search: every scope, or only the listed
// ones. Documents with an empty scope are always allowed. The zero value
// allows only those, so a caller that forgets to fill it in sees nothing
// private.
type Scopes struct {
	All bool
	IDs []string
}

// Query is one search. Kinds, when not empty, keeps only those kinds.
// Limit is clamped to 1..MaxLimit, DefaultLimit when zero.
type Query struct {
	Text   string
	Kinds  []string
	Scopes Scopes
	Limit  int
}

// Hit is one result. Score is in (0, 1] and comparable across indexes.
type Hit struct {
	Kind  string
	ID    string
	Scope string
	Score float64
}

// Stats describes what an index holds.
type Stats struct {
	Documents    int
	Terms        int
	Bytes        int64
	LoadedAt     time.Time
	LoadDuration time.Duration
}

// Index is one in-memory search index. Searches may run from any number of
// goroutines at once and never wait for a change or a load; changes and
// loads are serialised among themselves.
type Index struct {
	name      string
	weights   []float64
	rel       []float64 // weights over maxWeight
	maxWeight float64

	cur atomic.Pointer[view]

	mu       sync.Mutex
	seq      uint64
	keys     map[docKey]*deltaDoc // live delta documents, writers only
	pending  int                  // changes since the base was built
	closed   bool
	gen      uint64 // bumped by Load so a merge of an older base is dropped
	merging  bool
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	mergeAt  int
	syncMode bool // tests: merge inline so results are deterministic
}

type docKey struct{ kind, id string }

// view is what one search reads: an immutable base, the delta documents
// visible to it and the change number it was published at. A document
// killed at a later change is still alive for this view.
type view struct {
	base     *segment
	delta    []*deltaDoc
	seq      uint64
	live     int
	loadedAt time.Time
	loadDur  time.Duration
}

func alive(killedAt, seq uint64) bool { return killedAt == 0 || killedAt > seq }

// deltaDoc is a document changed since the base was built. Its terms are
// kept as strings: the delta is small and is scanned, not indexed.
type deltaDoc struct {
	kind, id, scope string
	tie             int64
	terms           [][]string // distinct terms per field, sorted
	fieldLen        []uint8
	killed          atomic.Uint64
}

// defaultMergeAt is the number of changes after which the delta is merged
// into a new base: a search scans the delta linearly, so it has to stay
// small, and a merge costs a pass over the whole base.
const defaultMergeAt = 4096

// New makes an empty index for schema.
func New(s Schema) (*Index, error) {
	if s.Name == "" {
		return nil, errors.New("search: schema has no name")
	}
	if len(s.Fields) == 0 || len(s.Fields) > MaxFields {
		return nil, fmt.Errorf("search: schema %s: %d fields, want 1 to %d", s.Name, len(s.Fields), MaxFields)
	}
	ix := &Index{name: s.Name, keys: map[docKey]*deltaDoc{}, mergeAt: defaultMergeAt}
	for _, f := range s.Fields {
		if !(f.Weight > 0) || math.IsInf(f.Weight, 0) {
			return nil, fmt.Errorf("search: schema %s: field %q: weight must be positive", s.Name, f.Name)
		}
		ix.weights = append(ix.weights, f.Weight)
		ix.maxWeight = max(ix.maxWeight, f.Weight)
	}
	for _, w := range ix.weights {
		ix.rel = append(ix.rel, w/ix.maxWeight)
	}
	ix.cur.Store(&view{base: emptySegment(ix.rel)})
	return ix, nil
}

// Name returns the schema's name.
func (ix *Index) Name() string { return ix.name }

func (ix *Index) checkDoc(d *Document) error {
	if d.Kind == "" || d.ID == "" {
		return fmt.Errorf("search: %s: document without kind or id", ix.name)
	}
	if len(d.Fields) > len(ix.weights) {
		return fmt.Errorf("search: %s: document %s/%s has %d fields, schema has %d", ix.name, d.Kind, d.ID, len(d.Fields), len(ix.weights))
	}
	if !utf8.ValidString(d.Kind) || !utf8.ValidString(d.ID) || !utf8.ValidString(d.Scope) {
		return fmt.Errorf("search: %s: document key is not UTF-8", ix.name)
	}
	return nil
}

// Load replaces the whole content of the index with docs. The new content
// is built aside and swapped in at once: searches meanwhile see the old
// content, and changes wait. A document key seen twice keeps the last one.
// On an error from docs or a bad document the old content stays.
// docs must not call back into the index: Load holds its writer lock.
func (ix *Index) Load(docs iter.Seq2[Document, error]) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.closed {
		return ErrClosed
	}
	start := time.Now()
	b := newBuilder(ix.rel)
	for d, err := range docs {
		if err != nil {
			return fmt.Errorf("search: %s: load: %w", ix.name, err)
		}
		if err := ix.checkDoc(&d); err != nil {
			return err
		}
		if err := b.add(&d); err != nil {
			return fmt.Errorf("search: %s: %w", ix.name, err)
		}
	}
	seg := b.finish()
	ix.gen++
	ix.merging = false
	if ix.cancel != nil {
		ix.cancel()
		ix.cancel = nil
	}
	ix.seq++
	clear(ix.keys)
	ix.pending = 0
	ix.cur.Store(&view{base: seg, seq: ix.seq, live: seg.numDocs(), loadedAt: start, loadDur: time.Since(start)})
	return nil
}

func newDeltaDoc(d *Document, nfields int) *deltaDoc {
	dd := &deltaDoc{kind: d.Kind, id: d.ID, scope: d.Scope, tie: d.Tie,
		terms: make([][]string, nfields), fieldLen: make([]uint8, nfields)}
	for f, text := range d.Fields {
		words := Terms(text)
		dd.fieldLen[f] = uint8(min(len(words), 255))
		slices.Sort(words)
		dd.terms[f] = slices.Compact(words)
	}
	return dd
}

// killLive marks the live version of key dead at change seq. Called with
// mu held; the current view is the writers' truth.
func (ix *Index) killLive(v *view, kind, id string, seq uint64) bool {
	k := docKey{kind, id}
	if dd := ix.keys[k]; dd != nil {
		dd.killed.Store(seq)
		delete(ix.keys, k)
		return true
	}
	if d, ok := v.base.findDoc(kind, id); ok && v.base.killed[d].Load() == 0 {
		v.base.killed[d].Store(seq)
		ix.pending++
		return true
	}
	return false
}

// Upsert adds d or replaces the document with its kind and id. The next
// search sees it.
func (ix *Index) Upsert(d Document) error {
	if err := ix.checkDoc(&d); err != nil {
		return err
	}
	dd := newDeltaDoc(&d, len(ix.weights))
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.closed {
		return ErrClosed
	}
	v := ix.cur.Load()
	ix.seq++
	live := v.live
	if ix.killLive(v, d.Kind, d.ID, ix.seq) {
		live--
	}
	ix.keys[docKey{d.Kind, d.ID}] = dd
	ix.pending++
	// Appending may write into the backing array past the end of an older
	// view's slice; no view reads past its own length.
	nv := *v
	nv.delta = append(v.delta, dd)
	nv.seq = ix.seq
	nv.live = live + 1
	ix.cur.Store(&nv)
	ix.maybeMerge()
	return nil
}

// Delete removes the document with kind and id, if there is one. The next
// search no longer finds it.
func (ix *Index) Delete(kind, id string) error {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if ix.closed {
		return ErrClosed
	}
	v := ix.cur.Load()
	if !ix.killLive(v, kind, id, ix.seq+1) {
		return nil
	}
	ix.seq++
	nv := *v
	nv.seq = ix.seq
	nv.live--
	ix.cur.Store(&nv)
	ix.maybeMerge()
	return nil
}

// Close stops a merge running in the background and refuses later
// changes. Searches keep answering from the last content.
func (ix *Index) Close() error {
	ix.mu.Lock()
	if ix.closed {
		ix.mu.Unlock()
		return nil
	}
	ix.closed = true
	if ix.cancel != nil {
		ix.cancel()
		ix.cancel = nil
	}
	ix.mu.Unlock()
	ix.wg.Wait()
	return nil
}

// maybeMerge starts folding the delta into a new base once it has grown.
// The merge reads a fixed view, so changes go on meanwhile; install then
// carries over what changed after that view. Called with mu held.
func (ix *Index) maybeMerge() {
	if ix.merging || ix.closed || ix.pending < ix.mergeAt {
		return
	}
	v := ix.cur.Load()
	if ix.syncMode {
		nb, remapB, remapD, err := mergeSegment(context.Background(), v.base, v.delta, v.seq)
		if err == nil {
			ix.install(v, nb, remapB, remapD)
		}
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	ix.merging, ix.cancel = true, cancel
	gen := ix.gen
	ix.wg.Add(1)
	go func() {
		defer ix.wg.Done()
		defer cancel()
		nb, remapB, remapD, err := mergeSegment(ctx, v.base, v.delta, v.seq)
		ix.mu.Lock()
		defer ix.mu.Unlock()
		if gen != ix.gen || ix.closed {
			return
		}
		ix.merging, ix.cancel = false, nil
		if err != nil {
			return
		}
		ix.install(v, nb, remapB, remapD)
		ix.maybeMerge()
	}()
}

// install publishes a merged base built from v. Kills after v's change
// number are copied onto the new base, and delta documents added after v
// stay in the delta. Called with mu held.
func (ix *Index) install(v *view, nb *segment, remapB, remapD []uint32) {
	cur := ix.cur.Load()
	ix.pending = 0
	for d := range v.base.killed {
		if k := v.base.killed[d].Load(); k > v.seq {
			nb.killed[remapB[d]].Store(k)
			ix.pending++
		}
	}
	n := len(v.delta)
	for j, dd := range cur.delta[:n] {
		if k := dd.killed.Load(); k > v.seq {
			nb.killed[remapD[j]].Store(k)
			ix.pending++
		}
	}
	rest := slices.Clone(cur.delta[n:])
	clear(ix.keys)
	for _, dd := range rest {
		if dd.killed.Load() == 0 {
			ix.keys[docKey{dd.kind, dd.id}] = dd
		}
	}
	ix.pending += len(rest)
	nv := *cur
	nv.base, nv.delta = nb, rest
	ix.cur.Store(&nv)
}

// Stats reports what the index holds now.
func (ix *Index) Stats() Stats {
	v := ix.cur.Load()
	st := Stats{Documents: v.live, Terms: v.base.numTerms(), Bytes: v.base.bytes(), LoadedAt: v.loadedAt, LoadDuration: v.loadDur}
	extra := map[string]struct{}{}
	for _, dd := range v.delta {
		st.Bytes += 160 + int64(len(dd.kind)+len(dd.id)+len(dd.scope))
		if !alive(dd.killed.Load(), v.seq) {
			continue
		}
		for _, ts := range dd.terms {
			for _, t := range ts {
				st.Bytes += 16 + int64(len(t))
				if _, ok := v.base.findTerm([]byte(t)); !ok {
					extra[t] = struct{}{}
				}
			}
		}
	}
	st.Terms += len(extra)
	return st
}
