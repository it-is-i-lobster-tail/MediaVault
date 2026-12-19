package search

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"
)

func FuzzParseQuery(f *testing.F) {
	for _, s := range []string{"", "star wars", "Amélie", "ame\u0301lie", "a b c d e f g h i j", "İstanbul", "\xff\xfe", "日本語のタイトル", strings.Repeat("x", 100), "-- ; '\" OR 1=1"} {
		f.Add(s)
	}
	ix, err := New(testSchema)
	if err != nil {
		f.Fatal(err)
	}
	if err := ix.Load(docsOf(doc("movie", "1", "", "Star Wars", "Mark Hamill"), doc("movie", "2", "l", "Amélie"))); err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, text string) {
		words := parseQuery(text)
		if len(words) > MaxQueryWords {
			t.Fatalf("%d words", len(words))
		}
		for _, w := range words {
			if w == "" || utf8.RuneCountInString(w) > MaxWordRunes || !utf8.ValidString(w) {
				t.Fatalf("bad word %q", w)
			}
		}
		for _, h := range ix.Search(Query{Text: text, Scopes: everyone}) {
			if !(h.Score > 0 && h.Score <= 1) {
				t.Fatalf("score %v", h.Score)
			}
		}
	})
}

// fuzzWords are chosen to sit near each other: prefixes, one-edit
// neighbours and folded forms.
var fuzzWords = []string{"star", "stars", "start", "wars", "ward", "matrix", "matrxi", "matrices",
	"Émile", "emile", "emil", "the", "a", "ab", "abcde", "abcdf", "abdce", "bacde", "zz", "straße"}

// changeOps runs the operations encoded in data against an index and the
// reference, comparing searches along the way. mergeAt small makes merges
// happen; sync makes them happen at a fixed point.
func changeOps(t *testing.T, data []byte, sync bool) {
	ix, err := New(testSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ix.mergeAt = 3
	ix.syncMode = sync
	ref := newReference(testSchema)
	next := func() int {
		if len(data) == 0 {
			return 0
		}
		b := data[0]
		data = data[1:]
		return int(b)
	}
	text := func() string {
		n := next() % 4
		var ws []string
		for range n {
			ws = append(ws, fuzzWords[next()%len(fuzzWords)])
		}
		return strings.Join(ws, " ")
	}
	mkdoc := func() Document {
		d := Document{Kind: []string{"movie", "series"}[next()%2], ID: fmt.Sprint(next() % 8),
			Scope: []string{"", "l1", "l2"}[next()%3], Tie: int64(next()%3 - 1)}
		for range next() % 4 {
			d.Fields = append(d.Fields, text())
		}
		return d
	}
	compare := func(q Query) {
		t.Helper()
		got, want := ix.Search(q), ref.search(q)
		if !slices.Equal(got, want) {
			t.Fatalf("query %+v:\n got %v\nwant %v", q, got, want)
		}
	}
	// Keys pages in key order through base, merged base and delta alike.
	compareKeys := func(limit int) {
		t.Helper()
		var want []Key
		for k := range ref.docs {
			want = append(want, Key{k.kind, k.id})
		}
		slices.SortFunc(want, cmpKey)
		var got []Key
		for after := (Key{}); ; {
			page := ix.Keys(after, limit, nil)
			if len(page) == 0 {
				break
			}
			got = append(got, page...)
			after = page[len(page)-1]
		}
		if !slices.Equal(got, want) {
			t.Fatalf("keys by %d:\n got %v\nwant %v", limit, got, want)
		}
	}
	for len(data) > 0 {
		switch next() % 8 {
		case 0, 1, 2:
			d := mkdoc()
			if err := ix.Upsert(d); err != nil {
				t.Fatal(err)
			}
			ref.upsert(d)
		case 3:
			kind, id := []string{"movie", "series"}[next()%2], fmt.Sprint(next()%8)
			if err := ix.Delete(kind, id); err != nil {
				t.Fatal(err)
			}
			ref.remove(kind, id)
		case 4:
			var docs []Document
			for range next() % 6 {
				docs = append(docs, mkdoc())
			}
			if err := ix.Load(docsOf(docs...)); err != nil {
				t.Fatal(err)
			}
			ref.load(docs)
		case 5:
			compare(Query{Text: text(), Scopes: everyone, Limit: 50})
			compareKeys(1 + next()%3)
		case 6:
			q := Query{Text: text(), Limit: 1 + next()%5}
			if next()%2 == 0 {
				q.Kinds = []string{"series"}
			}
			if next()%2 == 0 {
				q.Scopes.IDs = []string{"l1"}
			}
			compare(q)
		case 7:
			w := fuzzWords[next()%len(fuzzWords)]
			compare(Query{Text: w[:1+next()%len(w)], Scopes: everyone, Limit: 1 + next()%4})
		}
	}
	if !sync {
		ix.Close()
	}
	if st := ix.Stats(); st.Documents != len(ref.docs) {
		t.Fatalf("documents = %d, reference has %d", st.Documents, len(ref.docs))
	}
	compareKeys(2)
	for _, w := range fuzzWords {
		compare(Query{Text: w, Scopes: everyone, Limit: 50})
		compare(Query{Text: "the " + w, Scopes: everyone, Limit: 50})
	}
}

func FuzzChanges(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3, 1, 5, 0, 1, 5, 0, 2, 3})
	f.Add([]byte("upsert and delete and search and load, over and over again"))
	f.Add([]byte{4, 5, 0, 0, 0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 3, 0, 1, 0, 1, 1, 0, 2, 2, 7, 5, 1})
	f.Fuzz(func(t *testing.T, data []byte) {
		changeOps(t, data, true)
	})
}

// TestRaceSearchesAndChanges runs searches and Stats from several
// goroutines while one writer upserts, deletes and loads, with background
// merges; it is for -race. Then a sequence with background merges is
// checked against the reference.
func TestRaceSearchesAndChanges(t *testing.T) {
	ix, err := New(testSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ix.mergeAt = 16
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for g := range 6 {
		wg.Go(func() {
			queries := []string{"shared", "shar", "shraed", "shared word", "gen", "word shared"}
			for i := 0; ; i++ {
				select {
				case <-stop:
					return
				default:
				}
				hits := ix.Search(Query{Text: queries[(g+i)%len(queries)], Scopes: everyone, Limit: 200})
				for _, h := range hits {
					if h.Score <= 0 || h.Score > 1 {
						t.Errorf("score %v", h.Score)
						return
					}
				}
				ix.Stats()
			}
		})
	}
	for round := range 30 {
		if round%10 == 0 {
			var docs []Document
			for i := range 500 {
				docs = append(docs, doc("movie", fmt.Sprint(i), fmt.Sprint("l", i%3), "shared word", fmt.Sprint("gen", round)))
			}
			if err := ix.Load(docsOf(docs...)); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 200 {
			id := fmt.Sprint((round*31 + i*7) % 700)
			if i%5 == 0 {
				if err := ix.Delete("movie", id); err != nil {
					t.Fatal(err)
				}
				continue
			}
			if err := ix.Upsert(doc("movie", id, "l1", "shared word", fmt.Sprint("gen", round))); err != nil {
				t.Fatal(err)
			}
		}
	}
	close(stop)
	wg.Wait()
	// Checked against the reference after the dust settles, async merges
	// included.
	changeOps(t, []byte("a longer sequence of operations: upsert upsert delete search load search; repeated with merges every three changes"), false)
}

// TestAgainstReferenceRandom checks a larger random history than the fuzz
// target reaches: long prefix runs, typo neighbours, limits that prune.
func TestAgainstReferenceRandom(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	var vocab []string
	for range 150 {
		w := []byte{}
		for range 3 + r.IntN(5) {
			w = append(w, "abcdeo"[r.IntN(6)])
		}
		vocab = append(vocab, string(w))
		// A neighbour one swap or one extra letter away.
		n := slices.Clone(w)
		if i := r.IntN(len(n) - 1); r.IntN(2) == 0 {
			n[i], n[i+1] = n[i+1], n[i]
		} else {
			n = append(n, 'e')
		}
		vocab = append(vocab, string(n))
	}
	text := func(n int) string {
		var ws []string
		for range n {
			ws = append(ws, vocab[int(float64(len(vocab))*r.Float64()*r.Float64())])
		}
		return strings.Join(ws, " ")
	}
	mk := func(i int) Document {
		return Document{Kind: []string{"movie", "series", "person"}[i%3], ID: fmt.Sprint(i % 2500),
			Scope: fmt.Sprint("l", i%4), Fields: []string{text(1 + r.IntN(3)), text(r.IntN(3)), text(r.IntN(5))}, Tie: int64(r.IntN(3))}
	}
	ix, err := New(testSchema)
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ix.mergeAt = 100
	ref := newReference(testSchema)
	var docs []Document
	for i := range 2000 {
		docs = append(docs, mk(i))
	}
	if err := ix.Load(docsOf(docs...)); err != nil {
		t.Fatal(err)
	}
	ref.load(docs)
	for round := range 400 {
		i := r.IntN(3000)
		if r.IntN(4) == 0 {
			d := mk(i)
			if err := ix.Delete(d.Kind, d.ID); err != nil {
				t.Fatal(err)
			}
			ref.remove(d.Kind, d.ID)
		} else {
			d := mk(i)
			if err := ix.Upsert(d); err != nil {
				t.Fatal(err)
			}
			ref.upsert(d)
		}
		if round%2 == 0 {
			q := Query{Text: text(1 + r.IntN(3)), Limit: 1 + r.IntN(30), Scopes: everyone}
			if r.IntN(3) == 0 {
				q.Text = q.Text[:1+r.IntN(len(q.Text))]
			}
			if r.IntN(3) == 0 {
				q.Kinds = []string{"movie", "person"}
			}
			if r.IntN(3) == 0 {
				q.Scopes = Scopes{IDs: []string{"l1", "l3"}}
			}
			if got, want := ix.Search(q), ref.search(q); !slices.Equal(got, want) {
				t.Fatalf("round %d, query %+v:\n got %v\nwant %v", round, q, got, want)
			}
		}
	}
}
