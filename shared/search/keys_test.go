package search

import (
	"fmt"
	"slices"
	"testing"
)

// TestKeys: the live keys of base and delta alike, in (kind, id) order,
// after the given key, filtered by scope and cut to the limit; a replaced
// document is listed once and a deleted one not at all.
func TestKeys(t *testing.T) {
	ix := newTestIndex(t,
		doc("movie", "b", "lib1", "Bravo"), doc("movie", "a", "lib2", "Alpha"),
		doc("episode", "z", "lib1", "Zulu"), doc("person", "p", "", "Pat"))
	if err := ix.Upsert(doc("movie", "c", "lib1", "Charlie")); err != nil {
		t.Fatal(err)
	}
	if err := ix.Upsert(doc("movie", "b", "lib1", "Bravo again")); err != nil {
		t.Fatal(err)
	}
	if err := ix.Delete("episode", "z"); err != nil {
		t.Fatal(err)
	}
	k := func(kind, id string) Key { return Key{Kind: kind, ID: id} }
	if got, want := ix.Keys(Key{}, 10, nil), []Key{k("movie", "a"), k("movie", "b"), k("movie", "c"), k("person", "p")}; !slices.Equal(got, want) {
		t.Fatalf("all: %v", got)
	}
	if got, want := ix.Keys(k("movie", "a"), 2, nil), []Key{k("movie", "b"), k("movie", "c")}; !slices.Equal(got, want) {
		t.Fatalf("after a, 2: %v", got)
	}
	lib1 := func(s string) bool { return s == "lib1" }
	if got, want := ix.Keys(Key{}, 10, lib1), []Key{k("movie", "b"), k("movie", "c")}; !slices.Equal(got, want) {
		t.Fatalf("lib1: %v", got)
	}
	if got := ix.Keys(k("person", "p"), 10, nil); len(got) != 0 {
		t.Fatalf("after the last: %v", got)
	}
	if got := ix.Keys(Key{}, 0, nil); got != nil {
		t.Fatalf("limit 0: %v", got)
	}
}

// TestKeysEmptyAndPaging: an empty index lists nothing; paging by the last
// key with every limit from 1 past the size lists each live key once,
// whether the documents are in the base, the delta or replaced between.
func TestKeysEmptyAndPaging(t *testing.T) {
	empty := newTestIndex(t)
	if got := empty.Keys(Key{}, 5, nil); len(got) != 0 {
		t.Fatalf("empty: %v", got)
	}
	ix := newTestIndex(t, doc("movie", "a", "l", "A"), doc("movie", "c", "l", "C"), doc("movie", "e", "l", "E"))
	for _, d := range []Document{doc("movie", "b", "l", "B"), doc("movie", "c", "l", "C2"), doc("show", "a", "l", "S")} {
		if err := ix.Upsert(d); err != nil {
			t.Fatal(err)
		}
	}
	if err := ix.Delete("movie", "e"); err != nil {
		t.Fatal(err)
	}
	want := []Key{{"movie", "a"}, {"movie", "b"}, {"movie", "c"}, {"show", "a"}}
	for limit := 1; limit <= len(want)+1; limit++ {
		var got []Key
		after := Key{}
		for {
			page := ix.Keys(after, limit, nil)
			if len(page) > limit {
				t.Fatalf("limit %d: %d keys", limit, len(page))
			}
			if len(page) == 0 {
				break
			}
			got = append(got, page...)
			after = page[len(page)-1]
		}
		if !slices.Equal(got, want) {
			t.Errorf("limit %d: %v", limit, got)
		}
	}
	if got := ix.Keys(Key{}, -1, nil); got != nil {
		t.Fatalf("negative limit: %v", got)
	}
	// A key between two documents, and one of an unknown kind.
	if got := ix.Keys(Key{"movie", "bb"}, 10, nil); !slices.Equal(got, []Key{{"movie", "c"}, {"show", "a"}}) {
		t.Fatalf("between: %v", got)
	}
	if got := ix.Keys(Key{"zzz", ""}, 10, nil); len(got) != 0 {
		t.Fatalf("past every kind: %v", got)
	}
	// Documents with an empty scope are kept only when keep says so.
	if got := ix.Keys(Key{}, 10, func(string) bool { return false }); len(got) != 0 {
		t.Fatalf("keep none: %v", got)
	}
}

// keysIndex is an index of n documents in its base, for paging costs.
func keysIndex(tb testing.TB, n int) *Index {
	tb.Helper()
	ix, err := New(testSchema)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { ix.Close() })
	err = ix.Load(func(yield func(Document, error) bool) {
		for i := range n {
			if !yield(doc("movie", fmt.Sprintf("%08d", i), "l", "Title"), nil) {
				return
			}
		}
	})
	if err != nil {
		tb.Fatal(err)
	}
	return ix
}

// pageNs is the time of one 100-key page from the middle of ix.
func pageNs(ix *Index, n int) float64 {
	after := Key{"movie", fmt.Sprintf("%08d", n/2)}
	r := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			if len(ix.Keys(after, 100, nil)) != 100 {
				b.Fatal("short page")
			}
		}
	})
	return float64(r.T.Nanoseconds()) / float64(r.N)
}

// TestKeysPageCostFlat: a page seeks to its cursor, so a page of an index
// of 100k documents costs about what one of 1k costs; walking the whole
// index for every page would make it a hundred times more.
func TestKeysPageCostFlat(t *testing.T) {
	if testing.Short() {
		t.Skip("timing test")
	}
	small, large := pageNs(keysIndex(t, 1000), 1000), pageNs(keysIndex(t, 100_000), 100_000)
	t.Logf("a 100-key page: %.0f ns of 1k documents, %.0f ns of 100k", small, large)
	if large > 5*small {
		t.Fatalf("a page of 100k documents costs %.1f times one of 1k", large/small)
	}
}

func BenchmarkKeysPage(b *testing.B) {
	for _, n := range []int{1000, 100_000} {
		ix := keysIndex(b, n)
		after := Key{"movie", fmt.Sprintf("%08d", n/2)}
		b.Run(fmt.Sprint(n), func(b *testing.B) {
			for b.Loop() {
				ix.Keys(after, 100, nil)
			}
		})
	}
}
