package search

import (
	"errors"
	"fmt"
	"iter"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"
)

var testSchema = Schema{Name: "video", Fields: []Field{
	{Name: "title", Weight: 1},
	{Name: "people", Weight: 0.6},
	{Name: "overview", Weight: 0.3},
}}

func docsOf(docs ...Document) iter.Seq2[Document, error] {
	return func(yield func(Document, error) bool) {
		for _, d := range docs {
			if !yield(d, nil) {
				return
			}
		}
	}
}

func doc(kind, id, scope string, fields ...string) Document {
	return Document{Kind: kind, ID: id, Scope: scope, Fields: fields}
}

func newTestIndex(t *testing.T, docs ...Document) *Index {
	t.Helper()
	ix, err := New(testSchema)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	if err := ix.Load(docsOf(docs...)); err != nil {
		t.Fatal(err)
	}
	return ix
}

var everyone = Scopes{All: true}

func ids(hits []Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ID
	}
	return out
}

func search(ix *Index, text string) []string {
	return ids(ix.Search(Query{Text: text, Scopes: everyone}))
}

func sameSet(got, want []string) bool {
	a, b := slices.Clone(got), slices.Clone(want)
	slices.Sort(a)
	slices.Sort(b)
	return slices.Equal(a, b)
}

func TestNewRejectsBadSchemas(t *testing.T) {
	for _, s := range []Schema{
		{Fields: []Field{{"t", 1}}},
		{Name: "x"},
		{Name: "x", Fields: []Field{{"t", 0}}},
		{Name: "x", Fields: make([]Field, MaxFields+1)},
	} {
		if _, err := New(s); err == nil {
			t.Errorf("New(%+v) accepted", s)
		}
	}
}

func TestFolding(t *testing.T) {
	ix := newTestIndex(t,
		doc("movie", "1", "", "Amélie"),
		doc("movie", "2", "", "ÉMILE ZOLA"),
		doc("movie", "3", "", "Straße"),
	)
	for q, want := range map[string][]string{
		"amelie":        {"1"},
		"AMÉLIE":        {"1"},
		"ame\u0301lie":  {"1"}, // decomposed, as macOS and iOS type it
		"emile":         {"2"},
		"Émile, zola!":  {"2"},
		"straße":        {"3"},
		"strasse":       nil, // ligatures stay, as in the database search
		"  ...  ":       nil,
		"zola émile":    {"2"},
		"Zo":            {"2"},
		"ÉMI":           {"2"},
		"amelie émile":  nil,
		"amelie\temile": nil,
	} {
		if got := search(ix, q); !sameSet(got, want) {
			t.Errorf("%q: got %v, want %v", q, got, want)
		}
	}
}

func TestParseQuery(t *testing.T) {
	long := ""
	for range 70 {
		long += "é"
	}
	got := parseQuery("One TWO three 4 five six seven eight nine ten " + long)
	if want := []string{"one", "two", "three", "4", "five", "six", "seven", "eight"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := parseQuery(long); len(got) != 1 || len([]rune(got[0])) != MaxWordRunes || got[0][0] != 'e' {
		t.Errorf("long word: got %q", got)
	}
}

func TestPrefixOnlyLastWord(t *testing.T) {
	ix := newTestIndex(t,
		doc("movie", "1", "", "Star Wars"),
		doc("movie", "2", "", "Starship Troopers"),
		doc("movie", "3", "", "Wars of Stars"),
	)
	cases := map[string][]string{
		"star":       {"1", "2", "3"},
		"sta":        {"1", "2", "3"},
		"star wa":    {"1"}, // "stars" is not "star"
		"sta wars":   nil,   // only the last word is a prefix
		"wars star":  {"1", "3"},
		"troop":      {"2"},
		"starship t": {"2"},
	}
	for q, want := range cases {
		if got := search(ix, q); !sameSet(got, want) {
			t.Errorf("%q: got %v, want %v", q, got, want)
		}
	}
}

func TestTypo(t *testing.T) {
	ix := newTestIndex(t,
		doc("movie", "1", "", "The Matrix"),
		doc("movie", "2", "", "Alien"),
		doc("movie", "3", "", "Gladiator"),
		doc("movie", "4", "", "Heat"),
	)
	cases := map[string][]string{
		"matrix":     {"1"},
		"matrx":      {"1"}, // deletion
		"mattrix":    {"1"}, // insertion
		"metrix":     {"1"}, // substitution
		"mtarix":     {"1"}, // swap
		"matirx the": {"1"}, // a typo in a word that is not last
		"maxtirx":    nil,   // two edits
		"alein":      {"2"}, // five runes: typos allowed
		"alin":       nil,   // four runes and not a prefix: no typo
		"heta":       nil,   // four runes: no typo
		"gladiatro":  {"3"}, // swap at the end
		"lgadiator":  {"3"}, // swap at the start
		"glad":       {"3"}, // prefix
		"gladiatorz": {"3"}, // insertion at the end
		"xmatrix":    {"1"}, // insertion at the start
		"atrix":      {"1"}, // deletion at the start, five runes
		"the matrxi": {"1"}, // swap in the last word
	}
	for q, want := range cases {
		if got := search(ix, q); !sameSet(got, want) {
			t.Errorf("%q: got %v, want %v", q, got, want)
		}
	}
}

func TestEveryWordMustMatch(t *testing.T) {
	ix := newTestIndex(t,
		doc("movie", "1", "", "Blade Runner", "Harrison Ford", "A blade runner hunts replicants"),
		doc("movie", "2", "", "Blade", "Wesley Snipes", "A vampire hunter"),
		doc("movie", "3", "", "Witness", "Harrison Ford", ""),
	)
	cases := map[string][]string{
		"blade":            {"1", "2"},
		"blade ford":       {"1"},
		"harrison":         {"1", "3"},
		"harrison vampire": nil,
		"replicants ford":  {"1"},
		"blade blade":      {"1", "2"},
	}
	for q, want := range cases {
		if got := search(ix, q); !sameSet(got, want) {
			t.Errorf("%q: got %v, want %v", q, got, want)
		}
	}
}

func TestKindAndScopeFilters(t *testing.T) {
	ix := newTestIndex(t,
		doc("movie", "m1", "lib1", "Dune"),
		doc("movie", "m2", "lib2", "Dune"),
		doc("series", "s1", "lib1", "Dune Prophecy"),
		doc("person", "p1", "", "Dune Fan"),
	)
	check := func(name string, q Query, want []string) {
		t.Helper()
		q.Text = "dune"
		if got := ids(ix.Search(q)); !sameSet(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	check("all", Query{Scopes: everyone}, []string{"m1", "m2", "s1", "p1"})
	check("zero scopes see only the unscoped", Query{}, []string{"p1"})
	check("lib1", Query{Scopes: Scopes{IDs: []string{"lib1"}}}, []string{"m1", "s1", "p1"})
	check("lib2 and unknown", Query{Scopes: Scopes{IDs: []string{"lib2", "nope"}}}, []string{"m2", "p1"})
	check("movies", Query{Scopes: everyone, Kinds: []string{"movie"}}, []string{"m1", "m2"})
	check("movies and people in lib1", Query{Scopes: Scopes{IDs: []string{"lib1"}}, Kinds: []string{"movie", "person"}}, []string{"m1", "p1"})
	check("unknown kind", Query{Scopes: everyone, Kinds: []string{"album"}}, nil)

	// The same through the delta.
	if err := ix.Upsert(doc("movie", "m3", "lib3", "Dune Messiah")); err != nil {
		t.Fatal(err)
	}
	check("delta lib3", Query{Scopes: Scopes{IDs: []string{"lib3"}}, Kinds: []string{"movie"}}, []string{"m3"})
	check("delta hidden", Query{Scopes: Scopes{IDs: []string{"lib1"}}, Kinds: []string{"movie"}}, []string{"m1"})
}

func TestRanking(t *testing.T) {
	ix := newTestIndex(t,
		Document{Kind: "movie", ID: "exact-title", Fields: []string{"Alien"}},
		Document{Kind: "movie", ID: "long-title", Fields: []string{"Alien Resurrection of the Fourth Kind"}},
		Document{Kind: "movie", ID: "prefix-title", Fields: []string{"Aliens"}},
		Document{Kind: "movie", ID: "typo-title", Fields: []string{"Alein"}},
		Document{Kind: "movie", ID: "people", Fields: []string{"Other", "Alien Person"}},
		Document{Kind: "movie", ID: "overview", Fields: []string{"Other", "", "An alien"}},
	)
	got := ix.Search(Query{Text: "alien", Scopes: everyone})
	want := []string{"exact-title", "long-title", "prefix-title", "people", "typo-title", "overview"}
	if !slices.Equal(ids(got), want) {
		t.Fatalf("got %v, want %v", ids(got), want)
	}
	if got[0].Score != 1 {
		t.Errorf("exact one-word title scores %v, want 1", got[0].Score)
	}
	for i, h := range got {
		if h.Score <= 0 || h.Score > 1 || (i > 0 && h.Score > got[i-1].Score) {
			t.Errorf("bad score order at %d: %v", i, got)
		}
	}

	// Equal scores: tie-break, then kind, then id.
	ix = newTestIndex(t,
		Document{Kind: "series", ID: "b", Fields: []string{"Heat"}},
		Document{Kind: "movie", ID: "c", Fields: []string{"Heat"}},
		Document{Kind: "movie", ID: "a", Fields: []string{"Heat"}},
		Document{Kind: "movie", ID: "low", Fields: []string{"Heat"}, Tie: -1},
		Document{Kind: "movie", ID: "high", Fields: []string{"Heat"}, Tie: 5},
	)
	if err := ix.Upsert(Document{Kind: "movie", ID: "b", Fields: []string{"Heat"}}); err != nil {
		t.Fatal(err)
	}
	got = ix.Search(Query{Text: "heat", Scopes: everyone})
	want = []string{"high", "a", "b", "c", "b", "low"}
	if !slices.Equal(ids(got), want) || got[4].Kind != "series" {
		t.Errorf("ties: got %v, want %v", got, want)
	}
	if got := ix.Search(Query{Text: "heat", Scopes: everyone, Limit: 2}); !slices.Equal(ids(got), want[:2]) {
		t.Errorf("limit 2: got %v", ids(got))
	}
}

func TestUpsertAndDelete(t *testing.T) {
	ix := newTestIndex(t,
		doc("movie", "1", "", "Heat"),
		doc("movie", "2", "", "Ronin"),
	)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(ix.Upsert(doc("movie", "1", "", "Collateral")))
	if got := search(ix, "heat"); len(got) != 0 {
		t.Errorf("old version still found: %v", got)
	}
	if got := search(ix, "collateral"); !sameSet(got, []string{"1"}) {
		t.Errorf("new version: %v", got)
	}
	must(ix.Upsert(doc("movie", "1", "", "Thief")))
	must(ix.Upsert(doc("series", "1", "", "Thief")))
	if got := ix.Search(Query{Text: "thief", Scopes: everyone}); len(got) != 2 {
		t.Errorf("two kinds, one id: %v", got)
	}
	must(ix.Delete("movie", "2"))
	must(ix.Delete("movie", "2"))
	must(ix.Delete("movie", "nope"))
	if got := search(ix, "ronin"); len(got) != 0 {
		t.Errorf("deleted base doc found: %v", got)
	}
	must(ix.Delete("movie", "1"))
	if got := search(ix, "thief"); !slices.Equal(got, []string{"1"}) {
		t.Errorf("after deleting the delta doc: %v", got)
	}
	if st := ix.Stats(); st.Documents != 1 {
		t.Errorf("documents = %d, want 1", st.Documents)
	}
	must(ix.Upsert(doc("movie", "2", "", "Ronin")))
	if got := search(ix, "ronin"); !slices.Equal(got, []string{"2"}) {
		t.Errorf("re-added: %v", got)
	}
	if err := ix.Upsert(Document{Kind: "movie"}); err == nil {
		t.Error("document without id accepted")
	}
	if err := ix.Upsert(Document{Kind: "m", ID: "x", Fields: make([]string, 4)}); err == nil {
		t.Error("too many fields accepted")
	}
}

func TestLoadKeepsLastDuplicateAndFailsAtomically(t *testing.T) {
	ix := newTestIndex(t, doc("movie", "1", "", "First"), doc("movie", "1", "", "Second"))
	if got := search(ix, "first"); len(got) != 0 {
		t.Errorf("duplicate kept the first: %v", got)
	}
	if got := search(ix, "second"); len(got) != 1 {
		t.Errorf("duplicate lost the last: %v", got)
	}
	boom := errors.New("boom")
	err := ix.Load(func(yield func(Document, error) bool) {
		if yield(doc("movie", "9", "", "Other"), nil) {
			yield(Document{}, boom)
		}
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Load error = %v", err)
	}
	if got := search(ix, "second"); len(got) != 1 {
		t.Errorf("failed load replaced content: %v", got)
	}
}

func TestMergeKeepsResults(t *testing.T) {
	ix := newTestIndex(t)
	ix.mergeAt = 5
	ref := newReference(testSchema)
	words := []string{"alpha", "beta", "gamma", "delta", "alphabet", "alpah", "gamut"}
	for i := range 200 {
		d := doc("movie", fmt.Sprint(i%37), fmt.Sprint("lib", i%3), words[i%7]+" "+words[(i*3)%7], words[(i*5)%7])
		d.Tie = int64(i % 4)
		if err := ix.Upsert(d); err != nil {
			t.Fatal(err)
		}
		ref.upsert(d)
		if i%11 == 0 {
			k := fmt.Sprint((i * 7) % 37)
			if err := ix.Delete("movie", k); err != nil {
				t.Fatal(err)
			}
			ref.remove("movie", k)
		}
	}
	ix.Close() // waits for a merge in flight
	for _, q := range []string{"alpha", "alp", "gamma alpha", "alpha gam", "delta", "alpah", "zzz"} {
		qq := Query{Text: q, Scopes: everyone, Limit: 100}
		if got, want := ix.Search(qq), ref.search(qq); !slices.Equal(got, want) {
			t.Errorf("%q:\n got %v\nwant %v", q, got, want)
		}
	}
}

func TestReplaceDuringSearch(t *testing.T) {
	const n = 300
	set := func(prefix string) []Document {
		var out []Document
		for i := range n {
			out = append(out, doc("movie", fmt.Sprint(prefix, i), "", "common word", fmt.Sprint("x", i)))
		}
		return out
	}
	a, b := set("a"), set("b")
	ix := newTestIndex(t, a...)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan string, 8)
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				hits := ix.Search(Query{Text: "common", Scopes: everyone, Limit: MaxLimit})
				if len(hits) != n {
					errs <- fmt.Sprintf("saw %d hits", len(hits))
					return
				}
				first := hits[0].ID[0]
				for _, h := range hits {
					if h.ID[0] != first {
						errs <- "saw a mix of two loads"
						return
					}
				}
			}
		})
	}
	for i := range 20 {
		next := a
		if i%2 == 0 {
			next = b
		}
		if err := ix.Load(docsOf(next...)); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)
	wg.Wait()
	close(errs)
	for e := range errs {
		t.Error(e)
	}
}

func TestStats(t *testing.T) {
	ix := newTestIndex(t, doc("movie", "1", "", "Alpha Beta"), doc("movie", "2", "", "beta gamma"))
	st := ix.Stats()
	if st.Documents != 2 || st.Terms != 3 || st.Bytes <= 0 || st.LoadedAt.IsZero() || st.LoadDuration < 0 {
		t.Errorf("stats = %+v", st)
	}
	if err := ix.Upsert(doc("movie", "3", "", "delta")); err != nil {
		t.Fatal(err)
	}
	if st := ix.Stats(); st.Documents != 3 || st.Terms != 4 {
		t.Errorf("after upsert: %+v", st)
	}
}

func TestCloseStopsBackgroundWork(t *testing.T) {
	before := runtime.NumGoroutine()
	for range 5 {
		ix, err := New(testSchema)
		if err != nil {
			t.Fatal(err)
		}
		ix.mergeAt = 1
		for i := range 50 {
			if err := ix.Upsert(doc("movie", fmt.Sprint(i), "", "word")); err != nil {
				t.Fatal(err)
			}
		}
		ix.Close()
		if err := ix.Upsert(doc("movie", "x", "", "word")); !errors.Is(err, ErrClosed) {
			t.Errorf("upsert after close: %v", err)
		}
		if got := search(ix, "word"); len(got) == 0 {
			t.Error("search after close found nothing")
		}
	}
	deadline := time.Now().Add(2 * time.Second)
	for runtime.NumGoroutine() > before && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before {
		t.Errorf("%d goroutines left, %d before", n, before)
	}
}

func TestEditDistance1(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"abc", "abc", false}, {"abc", "abd", true}, {"abc", "acb", true}, {"abc", "bac", true},
		{"abc", "ab", true}, {"abc", "bc", true}, {"abc", "abcd", true}, {"abc", "xabc", true},
		{"abc", "cba", false}, {"abc", "a", false}, {"ééa", "éa", true}, {"aé", "éa", true},
		{"abcd", "badc", false}, {"", "a", true},
	} {
		if got := editDistance1(c.a, c.b); got != c.want {
			t.Errorf("editDistance1(%q, %q) = %v", c.a, c.b, got)
		}
		if got := osaDistance(c.a, c.b) == 1; got != c.want {
			t.Errorf("osaDistance(%q, %q) disagrees", c.a, c.b)
		}
	}
}
