package library_test

// A seeded random library and a brute-force reference implementation of
// ListItems, used by the list, paging and played-semantics tests.

import (
	"context"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"math/rand/v2"
	"sort"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

type rItem struct {
	ID, Lib, Kind, Parent, Series string
	Title, SortTitle              string
	Year                          *int
	Prem                          string
	Rating                        *float64
	Season, Index                 *int
	Added                         int64
	Genres, Studios, People       map[string]bool
}

type rUD struct{ Played, Fav bool }

type rWorld struct {
	W *world // reuses the DB/store/clock; libraries are rLibs
	D interface {
		Exec(string, ...any) (any, error)
	}
	Store           *library.Store
	Items           map[string]*rItem
	Order           []string // creation order
	Libs            [3]library.Library
	GenreIDs        []string
	StudioIDs       []string
	PersonIDs       []string
	U1, U2          string
	UD              map[string]map[string]rUD
	rnd             *rand.Rand
	genreN, studioN []string
	personN         []string
}

var rTitles = []string{"Alpha", "Beta", "Gamma", "The Alpha", "A Beta", "Delta", "Alpha", "Beta", "Eta", "Theta", "alpha", "BETA"}
var rPrem = []string{"", "", "2000-01-01", "2000-06-15", "2010-01-01", "2010-01-01", "2020-12-31"}
var rRatings = []*float64{nil, nil, xF64(3.5), xF64(7.5), xF64(7.5), xF64(8), xF64(9.25)}

func newRWorld(t testing.TB, seed uint64, approx int) *rWorld {
	t.Helper()
	ctx := context.Background()
	d, s, clock := librarytest.Open(t)
	r := &rWorld{Store: s, Items: map[string]*rItem{}, UD: map[string]map[string]rUD{}, rnd: rand.New(rand.NewPCG(seed, 99)), U1: "u1", U2: "u2"}
	r.W = &world{D: d, S: s, Clock: clock}
	librarytest.CreateUser(t, d, r.U1, "u1", false)
	librarytest.CreateUser(t, d, r.U2, "u2", true)
	kinds := []string{library.KindMovies, library.KindShows, library.KindYouTube}
	for i := range r.Libs {
		l, err := librarytest.CreateLibrary(ctx, s, fmt.Sprintf("lib%d", i), kinds[i], []library.Folder{{Root: "r", Path: fmt.Sprintf("l%d", i)}})
		xMust(t, err)
		r.Libs[i] = l
	}
	librarytest.Grant(t, d, r.U1, r.Libs[0].ID)
	librarytest.Grant(t, d, r.U1, r.Libs[1].ID)
	r.UD[r.U1], r.UD[r.U2] = map[string]rUD{}, map[string]rUD{}

	pick := func(n int) int { return r.rnd.IntN(n) }
	for i := 0; i < 5; i++ {
		r.genreN = append(r.genreN, fmt.Sprintf("genre%d", i))
	}
	for i := 0; i < 3; i++ {
		r.studioN = append(r.studioN, fmt.Sprintf("studio%d", i))
	}
	for i := 0; i < 6; i++ {
		r.personN = append(r.personN, fmt.Sprintf("Person %d", i))
	}
	seq := 0
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		mk := func(lib int, kind, parent, series string, season, index *int) string {
			seq++
			it := &rItem{Lib: r.Libs[lib].ID, Kind: kind, Parent: parent, Series: series, Season: season, Index: index,
				Title: rTitles[pick(len(rTitles))], Prem: rPrem[pick(len(rPrem))], Rating: rRatings[pick(len(rRatings))],
				Genres: map[string]bool{}, Studios: map[string]bool{}, People: map[string]bool{}}
			it.SortTitle = library.SortTitle(it.Title)
			if pick(3) > 0 {
				it.Year = xInt(1990 + pick(6))
			}
			in := library.ItemInput{LibraryID: it.Lib, Kind: kind, ScanKey: fmt.Sprintf("k%d", seq), ParentID: parent, SeriesID: series, Title: it.Title,
				Year: it.Year, Premiered: it.Prem, CommunityRating: it.Rating, SeasonNumber: season, IndexNumber: index}
			id, _, err := w.UpsertItem(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			it.ID = id
			r.Items[id] = it
			r.Order = append(r.Order, id)
			var gs, ss []string
			for gi, g := range r.genreN {
				if pick(4) == 0 {
					gs = append(gs, g)
					it.Genres[r.genreN[gi]] = true
				}
			}
			for _, g := range r.studioN {
				if pick(5) == 0 {
					ss = append(ss, g)
					it.Studios[g] = true
				}
			}
			var cr []library.CreditInput
			for _, p := range r.personN {
				if pick(8) == 0 {
					cr = append(cr, library.CreditInput{Name: p, Role: "actor"})
					it.People[p] = true
				}
			}
			xMust(t, w.SetItemGenres(ctx, id, gs))
			xMust(t, w.SetItemStudios(ctx, id, ss))
			if _, err := w.SetItemPeople(ctx, id, cr); err != nil {
				t.Fatal(err)
			}
			return id
		}
		var movies []string
		for i := 0; i < approx*100/300; i++ {
			movies = append(movies, mk(0, "movie", "", "", nil, nil))
		}
		for i := 0; i < approx*10/300; i++ {
			m := movies[pick(len(movies))]
			mk(0, "extra", m, "", nil, nil)
		}
		for i := 0; i < approx*15/300; i++ {
			sid := mk(1, "series", "", "", nil, nil)
			nSeasons := 1 + pick(3)
			for sn := 1; sn <= nSeasons; sn++ {
				seas := mk(1, "season", sid, sid, nil, xInt(sn))
				nEps := pick(5)
				for e := 1; e <= nEps; e++ {
					mk(1, "episode", seas, sid, xInt(sn), xInt(e))
				}
			}
		}
		for i := 0; i < approx*8/300; i++ {
			ch := mk(2, "channel", "", "", nil, nil)
			nVids := pick(6)
			for v := 0; v < nVids; v++ {
				mk(2, "video", ch, "", nil, nil)
			}
		}
		for i := 0; i < approx*20/300; i++ {
			mk(2, "movie", "", "", nil, nil)
		}
		return nil
	}))
	// Few distinct added_at values so the id tie-break matters.
	pool := []int64{1000, 2000, 2000, 3000, 4000, 4000, 4000, 5000}
	for _, id := range r.Order {
		it := r.Items[id]
		it.Added = pool[pick(len(pool))]
		_, err := d.Exec(`UPDATE items SET added_at = ? WHERE id = ?`, it.Added, id)
		xMust(t, err)
	}
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		for _, l := range r.Libs {
			if err := w.RecomputeLibrary(ctx, l.ID); err != nil {
				return err
			}
		}
		return nil
	}))
	// IDs of the named things.
	r.GenreIDs = r.lookup(t, "genres", r.genreN)
	r.StudioIDs = r.lookup(t, "studios", r.studioN)
	r.PersonIDs = r.lookup(t, "people", r.personN)
	// User data.
	for _, u := range []string{r.U1, r.U2} {
		for _, id := range r.Order {
			it := r.Items[id]
			leaf := it.Kind == "movie" || it.Kind == "episode" || it.Kind == "video" || it.Kind == "extra"
			ud := rUD{}
			played, pos, fav := false, int64(0), false
			if leaf {
				switch pick(8) {
				case 0, 1, 2:
					played = true
				case 3:
					pos = 1000
				}
			}
			fav = pick(6) == 0
			if !played && pos == 0 && !fav && pick(2) == 0 {
				continue
			}
			ud.Played, ud.Fav = played, fav
			r.UD[u][id] = ud
			r.W.setUD(t, u, id, played, int64(b2i(played)), pos, fav, 1)
		}
	}
	return r
}

func (r *rWorld) lookup(t testing.TB, table string, names []string) []string {
	var out []string
	for _, n := range names {
		var id string
		err := r.W.D.QueryRow(`SELECT id FROM `+table+` WHERE name = ?`, n).Scan(&id)
		if err != nil {
			// Never picked: use an id that matches nothing.
			id = "none-" + n
		}
		out = append(out, id)
	}
	return out
}

func (r *rWorld) access(user string) (access.Set, map[string]bool) {
	if user == r.U2 {
		return librarytest.All(r.W.D, user), map[string]bool{r.Libs[0].ID: true, r.Libs[1].ID: true, r.Libs[2].ID: true}
	}
	return librarytest.For(r.W.D, user), map[string]bool{r.Libs[0].ID: true, r.Libs[1].ID: true}
}

func (r *rWorld) leaves(c *rItem) []string {
	var out []string
	for _, id := range r.Order {
		l := r.Items[id]
		switch c.Kind {
		case "series":
			if l.Kind == "episode" && l.Series == c.ID {
				out = append(out, id)
			}
		case "season":
			if l.Kind == "episode" && l.Parent == c.ID {
				out = append(out, id)
			}
		case "channel":
			if l.Kind == "video" && l.Parent == c.ID {
				out = append(out, id)
			}
		}
	}
	return out
}

// played is the effective played flag and unplayed count of an item for user.
func (r *rWorld) played(user string, it *rItem) (bool, int64) {
	switch it.Kind {
	case "series", "season", "channel":
		lv := r.leaves(it)
		var pl int64
		for _, id := range lv {
			if r.UD[user][id].Played {
				pl++
			}
		}
		un := int64(len(lv)) - pl
		return len(lv) > 0 && un == 0, un
	}
	return r.UD[user][it.ID].Played, 0
}

// sortKey returns an item's key for a sort and whether its value is NULL;
// NULL values come last in both directions.
func (r *rWorld) sortKey(sortName string, it *rItem) (key string, null bool) {
	switch sortName {
	case library.SortByAdded:
		return fmt.Sprintf("%020d", it.Added), false
	case library.SortByYear:
		if it.Year == nil {
			return it.SortTitle, true
		}
		return fmt.Sprintf("%06d|", *it.Year) + it.SortTitle, false
	case library.SortByPremiered:
		if it.Prem == "" {
			return it.SortTitle, true
		}
		return it.Prem + "|" + it.SortTitle, false
	case library.SortByRating:
		if it.Rating == nil {
			return it.SortTitle, true
		}
		return fmt.Sprintf("%08.3f|", *it.Rating) + it.SortTitle, false
	}
	return it.SortTitle, false
}

// expect computes the ordered ids ListItems must return.
func (r *rWorld) expect(user string, f library.ItemFilter) []string {
	_, vis := r.access(user)
	kinds := f.Kinds
	if len(kinds) == 0 && f.ParentID == "" {
		kinds = []string{"movie", "series", "channel"}
	}
	var got []*rItem
	for _, id := range r.Order {
		it := r.Items[id]
		if !vis[it.Lib] {
			continue
		}
		if len(kinds) > 0 {
			ok := false
			for _, k := range kinds {
				ok = ok || k == it.Kind
			}
			if !ok {
				continue
			}
		}
		if f.LibraryID != "" && it.Lib != f.LibraryID {
			continue
		}
		if f.ParentID != "" && it.Parent != f.ParentID {
			continue
		}
		if f.GenreID != "" && !r.has(it.Genres, r.genreN, r.GenreIDs, f.GenreID) {
			continue
		}
		if f.StudioID != "" && !r.has(it.Studios, r.studioN, r.StudioIDs, f.StudioID) {
			continue
		}
		if f.PersonID != "" && !r.has(it.People, r.personN, r.PersonIDs, f.PersonID) {
			continue
		}
		if f.Year != nil && (it.Year == nil || *it.Year != *f.Year) {
			continue
		}
		if f.YearFrom != nil && (it.Year == nil || *it.Year < *f.YearFrom) {
			continue
		}
		if f.YearTo != nil && (it.Year == nil || *it.Year > *f.YearTo) {
			continue
		}
		if f.Played != nil {
			if p, _ := r.played(user, it); p != *f.Played {
				continue
			}
		}
		if f.Favourite != nil && r.UD[user][id].Fav != *f.Favourite {
			continue
		}
		got = append(got, it)
	}
	sort.Slice(got, func(i, j int) bool {
		ki, ni := r.sortKey(f.Sort, got[i])
		kj, nj := r.sortKey(f.Sort, got[j])
		if ni != nj {
			return nj // values first, NULLs last, in either direction
		}
		if ki == kj && got[i].ID == got[j].ID {
			return false
		}
		less := ki < kj || (ki == kj && got[i].ID < got[j].ID)
		if f.Desc {
			return !less
		}
		return less
	})
	out := make([]string, len(got))
	for i, it := range got {
		out[i] = it.ID
	}
	return out
}

func (r *rWorld) has(set map[string]bool, names, ids []string, id string) bool {
	for i, n := range names {
		if ids[i] == id {
			return set[n]
		}
	}
	return false
}

// walk pages through f with the given page size and returns every id in order,
// checking page shapes on the way.
func walk(t testing.TB, r *rWorld, a access.Set, f library.ItemFilter, size int) []string {
	t.Helper()
	var out []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 2000 {
			t.Fatalf("paging does not terminate")
		}
		pg, err := r.Store.ListItems(context.Background(), a, f, library.Page{Cursor: cursor, Limit: size})
		if err != nil {
			t.Fatalf("ListItems %+v size %d: %v", f, size, err)
		}
		eff := size
		if eff <= 0 {
			eff = 50
		}
		if eff > 200 {
			eff = 200
		}
		if len(pg.Items) > eff {
			t.Fatalf("page of %d exceeds limit %d", len(pg.Items), eff)
		}
		if pg.NextCursor != "" && len(pg.Items) != eff {
			t.Fatalf("short page (%d of %d) with a next cursor", len(pg.Items), eff)
		}
		out = append(out, xIDs(pg.Items)...)
		if cursor = pg.NextCursor; cursor == "" {
			return out
		}
	}
}
