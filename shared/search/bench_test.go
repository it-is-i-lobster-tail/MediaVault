package search

import (
	"context"
	"fmt"
	"math/rand/v2"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// The corpus of the package doc's numbers: 2,000,000 documents of about
// six words drawn from a Zipf distribution over a vocabulary of 1,000,000
// random words, ids shaped like UUIDs. Built once per process, and only by
// a benchmark, so a plain go test never pays for it.
const (
	benchDocs  = 2_000_000
	benchVocab = 1_500_000
)

type benchCorpus struct {
	ix       *Index
	build    time.Duration
	heap     uint64
	samples  [][]string // the words of every 2000th document
	vocab    []string
	building sync.Once
}

var corpus benchCorpus

func makeVocab(r *rand.Rand) []string {
	const letters = "abcdefghijklmnopqrstuvwxyzaeiouaeiou"
	seen := make(map[string]struct{}, benchVocab)
	vocab := make([]string, 0, benchVocab)
	buf := make([]byte, 0, 12)
	for len(vocab) < benchVocab {
		buf = buf[:0]
		for range 3 + r.IntN(8) {
			buf = append(buf, letters[r.IntN(len(letters))])
		}
		if _, ok := seen[string(buf)]; ok {
			continue
		}
		seen[string(buf)] = struct{}{}
		vocab = append(vocab, string(buf))
	}
	return vocab
}

func (c *benchCorpus) get(b *testing.B) *benchCorpus {
	c.building.Do(func() {
		r := rand.New(rand.NewPCG(1, 2))
		c.vocab = makeVocab(r)
		zipf := rand.NewZipf(r, 1.05, 1, benchVocab-1)
		word := func() string { return c.vocab[zipf.Uint64()] }
		var ms runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&ms)
		before := ms.HeapAlloc
		ix, err := New(Schema{Name: "video", Fields: []Field{{"title", 1}, {"people", 0.6}, {"overview", 0.3}}})
		if err != nil {
			b.Fatal(err)
		}
		kinds := []string{"movie", "episode", "series", "person"}
		docs := func(yield func(Document, error) bool) {
			var words []string
			for i := range benchDocs {
				words = words[:0]
				field := func(n int) string {
					start := len(words)
					for range n {
						words = append(words, word())
					}
					return strings.Join(words[start:], " ")
				}
				d := Document{
					Kind:   kinds[i%len(kinds)],
					ID:     fmt.Sprintf("%08x-%04x-4%03x-%04x-%012x", r.Uint32(), r.Uint32()&0xffff, r.Uint32()&0xfff, r.Uint32()&0xffff, r.Uint64()&0xffffffffffff),
					Scope:  fmt.Sprint("library-", i%12),
					Fields: []string{field(1 + r.IntN(3)), field(1 + r.IntN(2)), field(1 + r.IntN(4))},
					Tie:    int64(r.IntN(1000)),
				}
				if i%2000 == 0 {
					c.samples = append(c.samples, slices.Clone(words))
				}
				if !yield(d, nil) {
					return
				}
			}
		}
		start := time.Now()
		if err := ix.Load(docs); err != nil {
			b.Fatal(err)
		}
		c.build = time.Since(start)
		runtime.GC()
		runtime.ReadMemStats(&ms)
		c.heap = ms.HeapAlloc - before
		c.ix = ix
	})
	return c
}

func benchQueries(b *testing.B, name string, queries []Query) {
	c := corpus.get(b)
	b.Run(name, func(b *testing.B) {
		times := make([]time.Duration, 0, b.N)
		hits := 0
		b.ResetTimer()
		for i := 0; b.Loop(); i++ {
			t := time.Now()
			hits += len(c.ix.Search(queries[i%len(queries)]))
			times = append(times, time.Since(t))
		}
		b.StopTimer()
		slices.Sort(times)
		st := c.ix.Stats()
		b.ReportMetric(float64(times[len(times)/2].Microseconds()), "p50-µs")
		b.ReportMetric(float64(times[len(times)*99/100].Microseconds()), "p99-µs")
		b.ReportMetric(float64(hits)/float64(len(times)), "hits/op")
		b.ReportMetric(c.build.Seconds(), "build-s")
		b.ReportMetric(float64(st.Bytes)/1e6, "MB-held")
		b.ReportMetric(float64(c.heap)/1e6, "MB-heap")
		b.ReportMetric(float64(st.Terms), "terms")
	})
}

// BenchmarkSearch2M measures the 2M-document corpus. Query words come from
// documents, so frequent words are asked for as often as they occur.
func BenchmarkSearch2M(b *testing.B) {
	if testing.Short() {
		b.Skip("builds a 2M-document corpus")
	}
	c := corpus.get(b)
	r := rand.New(rand.NewPCG(3, 4))
	var prefix1, words3, typo []Query
	for _, ws := range c.samples {
		w := ws[r.IntN(len(ws))]
		prefix1 = append(prefix1, Query{Text: w[:min(len(w), 3)], Scopes: everyone})
		if len(ws) >= 3 {
			i := r.IntN(len(ws) - 2)
			words3 = append(words3, Query{Text: strings.Join(ws[i:i+3], " "), Scopes: everyone})
		}
		for _, w := range ws {
			if len(w) >= 6 {
				b := []byte(w)
				i := 1 + r.IntN(len(b)-2)
				b[i], b[i+1] = b[i+1], b[i]
				if b[i] == b[i+1] {
					b[i] = 'q'
				}
				typo = append(typo, Query{Text: string(b), Scopes: everyone})
				break
			}
		}
	}
	benchQueries(b, "prefix1", prefix1)
	benchQueries(b, "words3", words3)
	benchQueries(b, "typo", typo)
}

// BenchmarkMerge2M measures folding a full delta into the 2M-document base,
// the work a background merge does every defaultMergeAt changes.
func BenchmarkMerge2M(b *testing.B) {
	if testing.Short() {
		b.Skip("builds a 2M-document corpus")
	}
	c := corpus.get(b)
	ix, err := New(Schema{Name: "video", Fields: []Field{{"title", 1}, {"people", 0.6}, {"overview", 0.3}}})
	if err != nil {
		b.Fatal(err)
	}
	ix.cur.Store(c.ix.cur.Load())
	ix.mergeAt = 1 << 30
	for i := range defaultMergeAt - 1 {
		if err := ix.Upsert(Document{Kind: "movie", ID: fmt.Sprint("new-", i), Fields: []string{strings.Join(c.samples[i%len(c.samples)], " ")}}); err != nil {
			b.Fatal(err)
		}
	}
	v := ix.cur.Load()
	for b.Loop() {
		if _, _, _, err := mergeSegment(context.Background(), v.base, v.delta, v.seq); err != nil {
			b.Fatal(err)
		}
	}
}
