package feed

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
)

// TestFeederLoadBatching: Load splits keys into LoadBatch calls (none for
// no keys, one for exactly a batch, two just past it), keeps the order
// and reports a missing key by leaving it out.
func TestFeederLoadBatching(t *testing.T) {
	s := newStore(t)
	ix := newIndex(t)
	f := start(t, s, ix, Options{LoadBatch: 3})
	catchUp(t, f)
	var all []Key
	for i := range 7 {
		id := fmt.Sprintf("d%d", i)
		s.put(id, "word")
		all = append(all, Key{"doc", id})
	}
	catchUp(t, f)
	ctx := context.Background()
	for _, c := range []struct{ n, calls int }{{0, 0}, {1, 1}, {3, 1}, {4, 2}, {6, 2}, {7, 3}} {
		s.mu.Lock()
		s.loads = nil
		s.mu.Unlock()
		docs, err := f.Load(ctx, all[:c.n])
		if err != nil || len(docs) != c.n {
			t.Fatalf("%d keys: %d docs, %v", c.n, len(docs), err)
		}
		s.mu.Lock()
		calls, big := len(s.loads), 0
		for _, l := range s.loads {
			big = max(big, len(l))
		}
		s.mu.Unlock()
		if calls != c.calls || big > 3 {
			t.Errorf("%d keys: %d source calls (want %d), largest %d", c.n, calls, c.calls, big)
		}
	}
	docs, err := f.Load(ctx, []Key{{"doc", "d0"}, {"doc", "nope"}})
	if err != nil || len(docs) != 1 || docs[0].ID != "d0" {
		t.Fatalf("a missing key: %v %v", docs, err)
	}
}

// TestFeederKeysEmptyAndPaging: an empty index lists nothing; paging by
// the last key of each page, with every limit around the size, yields
// each key once, and Keys never returns more than limit.
func TestFeederKeysEmptyAndPaging(t *testing.T) {
	s := newStore(t)
	ix := newIndex(t)
	f := start(t, s, ix, Options{})
	catchUp(t, f)
	if got := f.Keys(Key{}, 10, nil); len(got) != 0 {
		t.Fatalf("empty index: %v", got)
	}
	var want []Key
	for i := range 6 {
		id := fmt.Sprintf("k%d", i)
		s.put(id, "word")
		want = append(want, Key{"doc", id})
	}
	catchUp(t, f)
	for limit := 1; limit <= 8; limit++ {
		var got []Key
		after := Key{}
		for {
			page := f.Keys(after, limit, nil)
			if len(page) > limit {
				t.Fatalf("limit %d: page of %d", limit, len(page))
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
}

// TestSnapshotRacesWrites: a copy made the way the edge link makes one
// (the applied position, then the keys page by page and each page's
// documents loaded) while inserts, updates and deletes go on, plus the
// changes after that position applied afterwards, equals the index. Each
// page's documents are one state of the database: every source call of
// one Load sees the same newest seq while the writes go on.
func TestSnapshotRacesWrites(t *testing.T) {
	for round := range 5 {
		s := newStore(t)
		ix := newIndex(t)
		f := start(t, s, ix, Options{LoadBatch: 4, ReadBatch: 5})
		catchUp(t, f)
		rng := rand.New(rand.NewPCG(uint64(round), 7))
		for i := range 40 {
			s.put(fmt.Sprintf("d%02d", i), "word")
		}
		catchUp(t, f)

		stop := make(chan struct{})
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := rand.New(rand.NewPCG(uint64(round), 9))
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				id := fmt.Sprintf("d%02d", r.IntN(80))
				switch r.IntN(3) {
				case 0:
					s.del(id)
				default:
					s.put(id, fmt.Sprintf("word v%d", n))
				}
			}
		}()

		ctx := context.Background()
		pos := f.Status().AppliedSeq
		copyOf := map[Key]string{}
		after := Key{}
		limit := 5 + rng.IntN(5) // over LoadBatch: two or three source calls a page
		split := 0
		for {
			keys := f.Keys(after, limit, nil)
			if len(keys) == 0 {
				break
			}
			s.mu.Lock()
			s.views = nil
			s.mu.Unlock()
			docs, err := f.Load(context.WithValue(ctx, watchViews{}, true), keys)
			if err != nil {
				t.Fatal(err)
			}
			s.mu.Lock()
			views := slices.Clone(s.views)
			s.mu.Unlock()
			if len(views) > 1 {
				split++
			}
			for _, v := range views {
				if v != views[0] {
					t.Fatalf("round %d: one page read in several states of the database: %v", round, views)
				}
			}
			for _, d := range docs {
				copyOf[Key{d.Kind, d.ID}] = d.Fields[0]
			}
			after = keys[len(keys)-1]
		}
		close(stop)
		wg.Wait()
		catchUp(t, f)
		if split == 0 {
			t.Fatalf("round %d: no page took more than one source call", round)
		}

		// The changes after pos, each key as it is now.
		rows, err := s.d.QueryContext(ctx, `SELECT kind, ref_id FROM search_changes WHERE index_name = ? AND seq > ? ORDER BY seq`, testIndex, pos)
		if err != nil {
			t.Fatal(err)
		}
		var changed []Key
		for rows.Next() {
			var k Key
			if err := rows.Scan(&k.Kind, &k.ID); err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(changed, k) {
				changed = append(changed, k)
			}
		}
		rows.Close()
		docs, err := f.Load(ctx, changed)
		if err != nil {
			t.Fatal(err)
		}
		for _, k := range changed {
			delete(copyOf, k)
		}
		for _, d := range docs {
			copyOf[Key{d.Kind, d.ID}] = d.Fields[0]
		}

		truth := map[Key]string{}
		all, err := s.query(ctx, `SELECT kind, id, title FROM feedtest_docs`)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range all {
			truth[Key{d.Kind, d.ID}] = d.Fields[0]
		}
		inIndex := f.Keys(Key{}, 1<<20, nil)
		if len(inIndex) != len(truth) {
			t.Fatalf("round %d: index holds %d, the table %d", round, len(inIndex), len(truth))
		}
		if len(copyOf) != len(truth) {
			t.Fatalf("round %d: copy holds %d, the table %d", round, len(copyOf), len(truth))
		}
		for k, v := range truth {
			if copyOf[k] != v {
				t.Fatalf("round %d: %v is %q in the copy, %q in the table", round, k, copyOf[k], v)
			}
		}
	}
}
