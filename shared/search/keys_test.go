package search

import (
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
