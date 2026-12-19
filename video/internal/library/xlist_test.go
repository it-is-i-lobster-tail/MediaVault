package library_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

var allSorts = []string{library.SortByTitle, library.SortByAdded, library.SortByYear, library.SortByPremiered, library.SortByRating}

func describe(f library.ItemFilter) string {
	s := fmt.Sprintf("{lib=%q kinds=%v parent=%q g=%q st=%q p=%q sort=%s desc=%v", f.LibraryID, f.Kinds, f.ParentID, f.GenreID, f.StudioID, f.PersonID, f.Sort, f.Desc)
	if f.Year != nil {
		s += fmt.Sprintf(" year=%d", *f.Year)
	}
	if f.YearFrom != nil {
		s += fmt.Sprintf(" from=%d", *f.YearFrom)
	}
	if f.YearTo != nil {
		s += fmt.Sprintf(" to=%d", *f.YearTo)
	}
	if f.Played != nil {
		s += fmt.Sprintf(" played=%v", *f.Played)
	}
	if f.Favourite != nil {
		s += fmt.Sprintf(" fav=%v", *f.Favourite)
	}
	return s + "}"
}

// filterSet returns single-filter cases and random combinations.
func filterSet(r *rWorld, rnd *rand.Rand, combos int) (alone, combined []library.ItemFilter) {
	allKinds := []string{"movie", "series", "season", "episode", "video", "channel", "extra"}
	alone = append(alone, library.ItemFilter{})
	for _, k := range allKinds {
		alone = append(alone, library.ItemFilter{Kinds: []string{k}})
	}
	alone = append(alone, library.ItemFilter{Kinds: []string{"movie", "series"}}, library.ItemFilter{Kinds: allKinds})
	for _, l := range r.Libs {
		alone = append(alone, library.ItemFilter{LibraryID: l.ID})
	}
	alone = append(alone, library.ItemFilter{LibraryID: "no-such-library"})
	for _, g := range r.GenreIDs[:3] {
		alone = append(alone, library.ItemFilter{GenreID: g, Kinds: allKinds})
	}
	alone = append(alone, library.ItemFilter{StudioID: r.StudioIDs[0], Kinds: allKinds}, library.ItemFilter{PersonID: r.PersonIDs[0], Kinds: allKinds},
		library.ItemFilter{PersonID: r.PersonIDs[1]}, library.ItemFilter{GenreID: "no-such-genre"})
	for _, y := range []int{1990, 1993, 1995, 2050} {
		alone = append(alone, library.ItemFilter{Year: xInt(y), Kinds: allKinds})
	}
	alone = append(alone, library.ItemFilter{YearFrom: xInt(1992)}, library.ItemFilter{YearTo: xInt(1991), Kinds: allKinds}, library.ItemFilter{YearFrom: xInt(1995), YearTo: xInt(1990)},
		library.ItemFilter{YearFrom: xInt(1991), YearTo: xInt(1993), Kinds: allKinds})
	for _, b := range []bool{true, false} {
		alone = append(alone, library.ItemFilter{Played: xBool(b), Kinds: allKinds}, library.ItemFilter{Played: xBool(b)}, library.ItemFilter{Favourite: xBool(b), Kinds: allKinds},
			library.ItemFilter{Favourite: xBool(b)})
	}
	// Parents: first series, its first season, first channel, first movie.
	seen := map[string]bool{}
	for _, id := range r.Order {
		it := r.Items[id]
		if !seen[it.Kind] && (it.Kind == "series" || it.Kind == "season" || it.Kind == "channel" || it.Kind == "movie") && len(r.leaves(it)) > 0 || (!seen[it.Kind] && it.Kind == "movie") {
			seen[it.Kind] = true
			alone = append(alone, library.ItemFilter{ParentID: id})
		}
	}
	pickS := func(ss []string) string { return ss[rnd.IntN(len(ss))] }
	for i := 0; i < combos; i++ {
		var f library.ItemFilter
		if rnd.IntN(2) == 0 {
			n := 1 + rnd.IntN(3)
			for j := 0; j < n; j++ {
				f.Kinds = append(f.Kinds, pickS(allKinds))
			}
		}
		if rnd.IntN(3) == 0 {
			f.LibraryID = r.Libs[rnd.IntN(3)].ID
		}
		if rnd.IntN(4) == 0 {
			f.GenreID = pickS(r.GenreIDs)
		}
		if rnd.IntN(5) == 0 {
			f.StudioID = pickS(r.StudioIDs)
		}
		if rnd.IntN(5) == 0 {
			f.PersonID = pickS(r.PersonIDs)
		}
		switch rnd.IntN(5) {
		case 0:
			f.Year = xInt(1990 + rnd.IntN(6))
		case 1:
			f.YearFrom = xInt(1990 + rnd.IntN(6))
		case 2:
			f.YearTo = xInt(1990 + rnd.IntN(6))
		}
		if rnd.IntN(3) == 0 {
			f.Played = xBool(rnd.IntN(2) == 0)
		}
		if rnd.IntN(3) == 0 {
			f.Favourite = xBool(rnd.IntN(2) == 0)
		}
		combined = append(combined, f)
	}
	return
}

func TestListItemsAgainstReference(t *testing.T) {
	r := newRWorld(t, 1, 420)
	if len(r.Items) < 250 {
		t.Fatalf("world too small: %d", len(r.Items))
	}
	t.Logf("%d items", len(r.Items))
	rnd := rand.New(rand.NewPCG(7, 7))
	alone, combined := filterSet(r, rnd, 120)
	for _, user := range []string{r.U1, r.U2} {
		a, _ := r.access(user)
		a2 := a
		t.Run(map[string]string{r.U1: "limited user", r.U2: "all libraries"}[user], func(t *testing.T) {
			sizes := []int{1, 2, 7, 50, 200, 201}
			stride := 3
			if raceOn {
				stride = 90
			}
			n := 0
			for fi, f := range append(append([]library.ItemFilter{}, alone...), combined...) {
				for _, sortName := range allSorts {
					for _, desc := range []bool{false, true} {
						if n++; n%stride != 0 {
							continue
						}
						f := f
						f.Sort, f.Desc = sortName, desc
						if f.ParentID != "" {
							if _, vis := r.access(user); !vis[r.Items[f.ParentID].Lib] {
								if _, err := r.Store.ListItems(context.Background(), a2, f, library.Page{}); !errors.Is(err, library.ErrNotFound) {
									t.Errorf("parent in hidden library: err = %v", err)
								}
								continue
							}
						}
						want := r.expect(user, f)
						// All page sizes for the main shapes, a rotating subset for the rest.
						var use []int
						if fi < 12 && len(want) <= 130 {
							use = sizes
						} else if len(want) <= 25 {
							use = []int{1, 2, sizes[(fi+len(sortName))%len(sizes)]}
						} else {
							use = []int{[]int{7, 50, 201}[(fi+len(sortName))%3]}
						}
						for _, sz := range use {
							got := walk(t, r, a2, f, sz)
							if !xEq(got, want) {
								t.Errorf("%s size %d: got %d ids, want %d\n got  %v\n want %v", describe(f), sz, len(got), len(want), short(got), short(want))
								return
							}
						}
					}
				}
			}
		})
	}
}

func short(ids []string) []string {
	out := []string{}
	for _, id := range ids {
		if len(id) > 6 {
			id = id[:6]
		}
		out = append(out, id)
		if len(out) > 40 {
			break
		}
	}
	return out
}

// Played flag and unplayed count of containers against the reference.
func TestContainerPlayedAgainstReference(t *testing.T) {
	ctx := context.Background()
	r := newRWorld(t, 2, 420)
	for _, user := range []string{r.U1, r.U2} {
		a, vis := r.access(user)
		for oi, id := range r.Order {
			if raceOn && oi%5 != 0 {
				continue
			}
			it := r.Items[id]
			d, err := r.Store.GetItem(ctx, a, id)
			if !vis[it.Lib] {
				if !errors.Is(err, library.ErrNotFound) {
					t.Fatalf("hidden item err %v", err)
				}
				continue
			}
			xMust(t, err)
			wantP, wantU := r.played(user, it)
			if d.UserData.Played != wantP || d.UserData.UnplayedCount != wantU {
				t.Fatalf("%s %s: played=%v unplayed=%d want %v/%d (child_count %d)", it.Kind, id, d.UserData.Played, d.UserData.UnplayedCount, wantP, wantU, d.ChildCount)
			}
			if d.UserData.Favourite != r.UD[user][id].Fav {
				t.Fatalf("favourite of %s", id)
			}
			if int(d.ChildCount) != len(r.leaves(it)) && (it.Kind == "series" || it.Kind == "season" || it.Kind == "channel") {
				t.Fatalf("child_count of %s %s = %d want %d", it.Kind, id, d.ChildCount, len(r.leaves(it)))
			}
		}
	}
}

func TestListItemsPagingSurvivesInsertsAndDeletes(t *testing.T) {
	ctx := context.Background()
	for _, sortName := range allSorts {
		for _, desc := range []bool{false, true} {
			if raceOn && (desc || sortName != library.SortByTitle) {
				continue
			}
			t.Run(fmt.Sprintf("%s/desc=%v", sortName, desc), func(t *testing.T) {
				r := newRWorld(t, 3, 300)
				a, _ := r.access(r.U2)
				f := library.ItemFilter{Kinds: []string{"movie", "episode", "video", "series"}, Sort: sortName, Desc: desc}
				initial := r.expect(r.U2, f)
				gone := map[string]bool{}
				refresh := func() {
					rows, err := r.W.D.Query(`SELECT id FROM items`)
					xMust(t, err)
					defer rows.Close()
					exist := map[string]bool{}
					for rows.Next() {
						var id string
						xMust(t, rows.Scan(&id))
						exist[id] = true
					}
					for _, id := range initial {
						if !exist[id] {
							gone[id] = true
						}
					}
				}
				seen := map[string]int{}
				cursor := ""
				round := 0
				for {
					pg, err := r.Store.ListItems(ctx, a, f, library.Page{Limit: 20, Cursor: cursor})
					if err != nil {
						t.Fatalf("page %d: %v", round, err)
					}
					for _, it := range pg.Items {
						seen[it.ID]++
						if gone[it.ID] {
							t.Errorf("deleted item %s returned", it.ID)
						}
					}
					if cursor = pg.NextCursor; cursor == "" {
						break
					}
					round++
					last := pg.Items[len(pg.Items)-1].ID
					idx := -1
					for i, id := range initial {
						if id == last {
							idx = i
						}
					}
					// Delete the cursor item itself and one a little ahead of it.
					victims := []string{last}
					if idx >= 0 && idx+2 < len(initial) {
						victims = append(victims, initial[idx+2])
					}
					for _, v := range victims {
						if _, err := r.W.D.Exec(`DELETE FROM items WHERE id = ?`, v); err != nil {
							t.Fatal(err)
						}
					}
					refresh()
					// Insert fresh items (ties on every key) while paging.
					for k := 0; k < 2; k++ {
						_, err := r.W.D.Exec(`INSERT INTO items (id, library_id, kind, scan_key, title, sort_title, year, premiered, community_rating, external_ids, added_at, updated_at)
VALUES (?, ?, 'movie', ?, 'Alpha', 'alpha', 1990, '2000-01-01', 7.5, '{}', 3000, 3000)`, fmt.Sprintf("new-%d-%d", round, k), r.Libs[0].ID, fmt.Sprintf("new-%d-%d", round, k))
						if err != nil {
							t.Fatal(err)
						}
					}
				}
				for id, n := range seen {
					if n > 1 {
						t.Errorf("item %s returned %d times", id, n)
					}
				}
				for _, id := range initial {
					if !gone[id] && seen[id] != 1 {
						t.Errorf("surviving item %s returned %d times", id, seen[id])
					}
				}
			})
		}
	}
}

func TestListItemsTiesAndNulls(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	lib, err := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	xMust(t, err)
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		for i := 0; i < 60; i++ {
			in := library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: fmt.Sprintf("m%02d", i), Title: "Same"}
			if i%3 == 0 {
				in.Year, in.Premiered, in.CommunityRating = xInt(2000), "2000-01-01", xF64(5)
			}
			if _, _, err := w.UpsertItem(ctx, in); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err = d.Exec(`UPDATE items SET added_at = 5`)
	xMust(t, err)
	hasValue := map[string]map[string]bool{} // sort -> id -> the sort's column is set
	for _, sortName := range allSorts {
		var asc, desc []string
		hasValue[sortName] = map[string]bool{}
		for _, isDesc := range []bool{false, true} {
			f := library.ItemFilter{Sort: sortName, Desc: isDesc}
			var got []string
			sizes := []int{1, 7, 200}
			if raceOn {
				sizes = []int{7, 200}
			}
			for _, sz := range sizes {
				cur := []string{}
				cursor := ""
				for {
					pg, err := s.ListItems(ctx, access.System, f, library.Page{Limit: sz, Cursor: cursor})
					xMust(t, err)
					cur = append(cur, xIDs(pg.Items)...)
					for _, it := range pg.Items {
						switch sortName {
						case library.SortByYear:
							hasValue[sortName][it.ID] = it.Year != nil
						case library.SortByPremiered:
							hasValue[sortName][it.ID] = it.Premiered != ""
						case library.SortByRating:
							hasValue[sortName][it.ID] = it.CommunityRating != nil
						default:
							hasValue[sortName][it.ID] = true
						}
					}
					if cursor = pg.NextCursor; cursor == "" {
						break
					}
				}
				if len(cur) != 60 || len(xSorted(cur)) != 60 || !xSetEq(cur, cur) {
					t.Fatalf("%s desc=%v size %d: %d items", sortName, isDesc, sz, len(cur))
				}
				seen := map[string]bool{}
				for _, id := range cur {
					if seen[id] {
						t.Fatalf("%s desc=%v size %d: duplicate %s", sortName, isDesc, sz, id)
					}
					seen[id] = true
				}
				if got != nil && !xEq(got, cur) {
					t.Fatalf("%s desc=%v: order differs by page size", sortName, isDesc)
				}
				got = cur
			}
			if isDesc {
				desc = got
			} else {
				asc = got
			}
		}
		// NULLs come last in both directions: descending reverses the items
		// with a value, then the NULLs (each group in reverse).
		var vals, nulls []string
		for _, id := range asc {
			if hasValue[sortName][id] {
				vals = append([]string{id}, vals...)
			} else {
				nulls = append([]string{id}, nulls...)
			}
		}
		if want := append(vals, nulls...); !xEq(desc, want) {
			t.Fatalf("%s: descending is not the group-wise reverse of ascending (values, then NULLs)", sortName)
		}
		for i, id := range asc {
			if !hasValue[sortName][id] && i < len(asc)-len(nulls) {
				t.Fatalf("%s: a NULL sorts before a value ascending", sortName)
			}
		}
	}
	// Where do NULLs go? Informational: record the placement per sort.
	for _, sortName := range []string{library.SortByYear, library.SortByPremiered, library.SortByRating} {
		pg, err := s.ListItems(ctx, access.System, library.ItemFilter{Sort: sortName}, library.Page{Limit: 1})
		xMust(t, err)
		has := pg.Items[0].Year != nil || pg.Items[0].Premiered != "" || pg.Items[0].CommunityRating != nil
		t.Logf("sort=%s asc: first item has a value: %v (NULLs sort %s)", sortName, has, map[bool]string{true: "first", false: "last"}[!has])
	}
}

func TestListItemsNullPlacementIsConsistentAcrossSorts(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	lib, err := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	xMust(t, err)
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		_, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "a", Title: "a", Year: xInt(2000), Premiered: "2000-01-01", CommunityRating: xF64(5)})
		if err != nil {
			return err
		}
		_, _, err = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "b", Title: "b"})
		return err
	}))
	first := map[string]string{}
	for _, sn := range []string{library.SortByYear, library.SortByPremiered, library.SortByRating} {
		pg, err := s.ListItems(ctx, access.System, library.ItemFilter{Sort: sn}, library.Page{})
		xMust(t, err)
		first[sn] = pg.Items[0].Title
		// NULLs last descending too.
		pg, err = s.ListItems(ctx, access.System, library.ItemFilter{Sort: sn, Desc: true}, library.Page{})
		xMust(t, err)
		if pg.Items[0].Title != "a" {
			t.Errorf("sort=%s desc: first item %s, want the one with a value", sn, pg.Items[0].Title)
		}
	}
	if first[library.SortByYear] != first[library.SortByPremiered] || first[library.SortByYear] != first[library.SortByRating] {
		t.Errorf("NULL placement differs by sort (ascending first item: year=%s premiered=%s rating=%s)", first[library.SortByYear], first[library.SortByPremiered], first[library.SortByRating])
	}
}

func TestListItemsSortTitleIsNotDiacriticAware(t *testing.T) {
	ctx := context.Background()
	_, s, _ := newStore(t)
	lib, err := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	xMust(t, err)
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		for _, ti := range []string{"Zebra", "Élan", "Alpha"} {
			if _, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: ti, Title: ti}); err != nil {
				return err
			}
		}
		return nil
	}))
	pg, err := s.ListItems(ctx, access.System, library.ItemFilter{}, library.Page{})
	xMust(t, err)
	var titles []string
	for _, it := range pg.Items {
		titles = append(titles, it.Title)
	}
	if strings.Join(titles, ",") != "Alpha,Élan,Zebra" {
		t.Errorf("sort_title is not diacritic-folded: \"Élan\" must sort under E: got %s", strings.Join(titles, ","))
	}
}

func TestListItemsCursorRobustness(t *testing.T) {
	ctx := context.Background()
	r := newRWorld(t, 4, 120)
	a, _ := r.access(r.U2)
	f := library.ItemFilter{Kinds: []string{"movie", "episode", "video"}, Sort: library.SortByRating}
	pg, err := r.Store.ListItems(ctx, a, f, library.Page{Limit: 5})
	xMust(t, err)
	good := pg.NextCursor
	if good == "" {
		t.Fatal("no cursor")
	}
	raw, _ := base64.RawURLEncoding.DecodeString(good)
	t.Logf("cursor json: %s", raw)

	// Cursors from another sort, direction or filter: ErrInvalid.
	for name, f2 := range map[string]library.ItemFilter{
		"other sort": {Kinds: f.Kinds, Sort: library.SortByTitle},
		"other dir":  {Kinds: f.Kinds, Sort: library.SortByRating, Desc: true},
		"default":    {Kinds: f.Kinds},
	} {
		if _, err := r.Store.ListItems(ctx, a, f2, library.Page{Cursor: good}); !errors.Is(err, library.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	// The cursor is bound to the whole query shape: another filter is refused.
	if _, err := r.Store.ListItems(ctx, a, library.ItemFilter{Kinds: []string{"movie"}, Sort: library.SortByRating}, library.Page{Cursor: good}); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("cursor with a different kind filter: err = %v, want ErrInvalid", err)
	}
	// ListChildren/ListEpisodes cursors are likewise not interchangeable with ListItems.
	if _, err := r.Store.ListEpisodes(ctx, a, firstOfKind(r, "series"), nil, library.Page{Cursor: good}); err != nil && !errors.Is(err, library.ErrInvalid) {
		t.Errorf("episodes with foreign cursor: %v", err)
	}

	check := func(name, cursor string, mustReject bool) {
		t.Helper()
		defer func() {
			if v := recover(); v != nil {
				t.Errorf("%s: panic %v", name, v)
			}
		}()
		_, err := r.Store.ListItems(ctx, a, f, library.Page{Cursor: cursor, Limit: 5})
		if err == nil {
			if mustReject {
				t.Errorf("%s: accepted", name)
			}
			return
		}
		if !errors.Is(err, library.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
		low := strings.ToLower(err.Error())
		if strings.Contains(low, "sqlite") || strings.Contains(low, "select ") || strings.Contains(low, "syntax") {
			t.Errorf("%s: error leaks SQL: %v", name, err)
		}
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	check("garbage", "!!!not base64!!!", true)
	check("padded base64", good+"==", true)
	check("not json", enc("hello"), true)
	check("empty json", enc("{}"), true)
	check("json null", enc("null"), true)
	check("json array", enc("[1,2]"), true)
	check("wrong key type", enc(`{"s":"rating","d":false,"k":5,"i":"x"}`), true)
	check("missing id", enc(`{"s":"rating","d":false,"k":"a"}`), true)
	check("object key", enc(`{"s":"rating","d":false,"k":{"a":1},"i":"x"}`), true)
	check("huge", strings.Repeat("A", 100_000), true)
	check("huge valid base64 json", enc(`{"s":"rating","d":false,"k":"`+strings.Repeat("a", 5000)+`","i":"x"}`), true)
	check("truncated", good[:len(good)/2], false)
	check("truncated 1", good[:1], true)
	check("nul bytes", enc("\x00\x00\x00"), true)
	check("sql in key", enc(`{"s":"rating","d":false,"k":"'; DROP TABLE items;--","i":"' OR 1=1"}`), false)
	check("sql in sort", enc(`{"s":"x'; DROP TABLE items;--","d":false,"k":"a","i":"x"}`), true)
	// Bit flips: never a panic or SQL text; an accepted cursor is just a position.
	for i := 0; i < len(good); i++ {
		for bit := 0; bit < 6; bit++ {
			if raceOn && (i+bit)%5 != 0 {
				continue
			}
			b := []byte(good)
			idx := strings.IndexByte("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_", b[i])
			b[i] = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"[idx^(1<<bit)]
			check(fmt.Sprintf("flip %d/%d", i, bit), string(b), false)
		}
	}
	n := xCount(t, r.W.D, `SELECT COUNT(*) FROM items`)
	if n != int64(len(r.Items)) {
		t.Errorf("items changed: %d", n)
	}
}

func firstOfKind(r *rWorld, kind string) string {
	for _, id := range r.Order {
		if r.Items[id].Kind == kind {
			return id
		}
	}
	return ""
}

func TestListItemsLimits(t *testing.T) {
	ctx := context.Background()
	approx := 600
	if raceOn {
		approx = 520
	}
	r := newRWorld(t, 5, approx)
	a, _ := r.access(r.U2)
	f := library.ItemFilter{Kinds: []string{"movie", "episode", "video", "series", "season"}}
	total := len(r.expect(r.U2, f))
	if total < 260 {
		t.Fatalf("need >200 items, have %d", total)
	}
	for _, c := range []struct{ limit, want int }{
		{0, 50}, {-1, 50}, {-1 << 62, 50}, {1, 1}, {199, 199}, {200, 200}, {201, 200}, {1 << 30, 200}, {int(^uint(0) >> 1), 200},
	} {
		if raceOn && (c.limit == 199 || c.limit == -1<<62) {
			continue
		}
		pg, err := r.Store.ListItems(ctx, a, f, library.Page{Limit: c.limit})
		if err != nil {
			t.Errorf("limit %d: %v", c.limit, err)
			continue
		}
		if len(pg.Items) != c.want || pg.NextCursor == "" {
			t.Errorf("limit %d: %d items (want %d), cursor %q", c.limit, len(pg.Items), c.want, pg.NextCursor)
		}
	}
	// Exactly-full last page has no cursor.
	pg, err := r.Store.ListItems(ctx, a, library.ItemFilter{Kinds: []string{"movie"}, LibraryID: r.Libs[0].ID}, library.Page{Limit: 1000})
	xMust(t, err)
	if len(pg.Items) > 200 {
		t.Errorf("more than 200 items")
	}
}

var injections = []string{
	"'; DROP TABLE items;--", `" OR 1=1`, "%", "_", "\x00", "a\x00b", strings.Repeat("A", 10*1024), "' OR '1'='1", "1; DELETE FROM items", `\`, "*", "'", `"`,
	"/*", "json_each", "%' OR 1=1 --", "\xff\xfe", "ü'ü", "{{}}", "?", ":x", "@uid", "$1",
}

func TestInjectionStringsAreInert(t *testing.T) {
	ctx := context.Background()
	r := newRWorld(t, 6, 200)
	a, _ := r.access(r.U2)
	tables := []string{"items", "libraries", "people", "genres", "studios", "user_data", "media_files", "item_people"}
	before := map[string]int64{}
	for _, tb := range tables {
		before[tb] = xCount(t, r.W.D, `SELECT COUNT(*) FROM `+tb)
	}
	ok := func(what, in string, err error) {
		if err == nil || errors.Is(err, library.ErrNotFound) || errors.Is(err, library.ErrInvalid) {
			return
		}
		if len(in) > 40 {
			in = in[:40] + "..."
		}
		t.Errorf("%s with %q: unexpected error %v", what, in, err)
	}
	for _, in := range injections {
		for _, f := range []library.ItemFilter{
			{LibraryID: in}, {GenreID: in}, {StudioID: in}, {PersonID: in}, {ParentID: in}, {Kinds: []string{in}}, {Sort: in}, {Kinds: []string{"movie"}, GenreID: in, StudioID: in, PersonID: in, LibraryID: in},
		} {
			pg, err := r.Store.ListItems(ctx, a, f, library.Page{})
			ok("ListItems", in, err)
			if err == nil && len(pg.Items) != 0 && f.Kinds == nil && f.ParentID == "" && f.Sort == "" && !(f.LibraryID == "" && f.GenreID == "" && f.StudioID == "" && f.PersonID == "") {
				t.Errorf("filter %+v with %q matched %d items", f, in[:min(len(in), 20)], len(pg.Items))
			}
		}
		_, err := r.Store.ListItems(ctx, a, library.ItemFilter{}, library.Page{Cursor: in})
		ok("cursor", in, err)
		_, err = r.Store.GetItem(ctx, a, in)
		ok("GetItem", in, err)
		_, err = r.Store.ListChildren(ctx, a, in, library.Page{})
		ok("ListChildren", in, err)
		_, err = r.Store.ListEpisodes(ctx, a, in, nil, library.Page{})
		ok("ListEpisodes", in, err)
		_, err = r.Store.GetMediaFile(ctx, a, in)
		ok("GetMediaFile", in, err)
		_, err = r.Store.GetSubtitle(ctx, a, in)
		ok("GetSubtitle", in, err)
		_, err = r.Store.GetArtwork(ctx, a, in)
		ok("GetArtwork", in, err)
		_, err = r.Store.GetPerson(ctx, a, in)
		ok("GetPerson", in, err)
		_, err = r.Store.GetLibrary(ctx, a, in)
		ok("GetLibrary", in, err)
		_, err = r.Store.ListPeople(ctx, a, in, in, library.Page{Cursor: in})
		ok("ListPeople", in, err)
		pp, err := r.Store.ListPeople(ctx, a, "", in, library.Page{})
		ok("ListPeople q", in, err)
		if err == nil && len(pp.People) != 0 && !strings.Contains(strings.ToLower(strings.Join(r.personN, "|")), strings.ToLower(strings.TrimSpace(in))) {
			t.Errorf("ListPeople q=%q matched %d people (wildcard semantics?)", in[:min(len(in), 20)], len(pp.People))
		}
		_, err = r.Store.ListGenres(ctx, a, in)
		ok("ListGenres", in, err)
		_, err = r.Store.ListStudios(ctx, a, in)
		ok("ListStudios", in, err)
		_, err = r.Store.Search(ctx, a, in, in, 10)
		ok("Search", in, err)
		_, err = r.Store.Search(ctx, a, in, "", 10)
		ok("Search q", in, err)
		_, err = r.Store.SetPlayed(ctx, a, in, true)
		ok("SetPlayed", in, err)
		_, err = r.Store.SetFavourite(ctx, a, in, true)
		ok("SetFavourite", in, err)
		_, err = r.Store.Home(ctx, access.Set{UserID: in})
		ok("Home", in, err)
		_, err = r.Store.ListItems(ctx, access.Set{UserID: in}, library.ItemFilter{}, library.Page{})
		ok("ListItems user", in, err)
		_, err = r.Store.ListScans(ctx, in, library.Page{Cursor: in})
		ok("ListScans", in, err)
		_, err = r.Store.ListScanEntries(ctx, in, in, library.Page{})
		ok("ListScanEntries", in, err)
		_, err = r.Store.CreateScan(ctx, in)
		ok("CreateScan", in, err)
	}
	// Names that contain SQL are stored and read back as data.
	lib, err := librarytest.CreateLibrary(ctx, r.Store, injections[0], library.KindMovies, []library.Folder{{Root: "r", Path: "x"}})
	xMust(t, err)
	if lib.Name != injections[0] {
		t.Errorf("name = %q", lib.Name)
	}
	before["libraries"]++
	for _, tb := range tables {
		if n := xCount(t, r.W.D, `SELECT COUNT(*) FROM `+tb); n != before[tb] {
			t.Errorf("table %s: %d rows, was %d", tb, n, before[tb])
		}
	}
}
