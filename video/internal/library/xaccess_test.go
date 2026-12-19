package library_test

import (
	"context"
	"database/sql"
	"errors"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
	"reflect"
	"sort"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// accessMatrix lists every exported Store method that takes an Access. A new
// one must be added here, with its checks in TestAccessMatrixReads/Mutations.
var accessMatrix = map[string]string{
	"ListLibraries": "reads", "GetLibrary": "reads", "ListItems": "reads", "ListChildren": "reads",
	"ListEpisodes": "reads", "GetItem": "reads", "GetMediaFile": "reads", "GetSubtitle": "reads",
	"GetArtwork": "reads", "ListPeople": "reads", "GetPerson": "reads", "ListGenres": "reads",
	"ListStudios": "reads", "Search": "reads", "Home": "reads",
	"SetPlayed": "mutations", "SetFavourite": "mutations", "SetProgress": "mutations",
	"SetProgressWith": "mutations", "SetPlayedAt": "mutations", "SetProgressAt": "mutations",
}

func TestAccessMatrixCoversEveryAccessMethod(t *testing.T) {
	st := reflect.TypeOf(&library.Store{})
	at := reflect.TypeOf(access.Set{})
	seen := map[string]bool{}
	for i := 0; i < st.NumMethod(); i++ {
		m := st.Method(i)
		for j := 1; j < m.Type.NumIn(); j++ {
			if m.Type.In(j) == at {
				seen[m.Name] = true
				if _, ok := accessMatrix[m.Name]; !ok {
					t.Errorf("Store.%s takes an Access but is not in the access matrix: add it to accessMatrix and test it", m.Name)
				}
			}
		}
	}
	for name := range accessMatrix {
		if !seen[name] {
			t.Errorf("accessMatrix lists %s but Store has no such method taking an Access", name)
		}
	}
	// Writer methods take no Access: make sure none starts to.
	wt := reflect.TypeOf(&library.Writer{})
	for i := 0; i < wt.NumMethod(); i++ {
		for j := 1; j < wt.Method(i).Type.NumIn(); j++ {
			if wt.Method(i).Type.In(j) == at {
				t.Errorf("Writer.%s takes an Access: review the matrix", wt.Method(i).Name)
			}
		}
	}
}

func visibleIDs(p principal, kind string) []string {
	var out []string
	for _, l := range p.Vis {
		out = append(out, l.ByKind[kind]...)
	}
	return out
}

func allVisible(p principal) []string {
	var out []string
	for _, l := range p.Vis {
		out = append(out, l.All...)
	}
	return out
}

func TestAccessMatrixReads(t *testing.T) {
	ctx := context.Background()
	for pi, pname := range xPrincipalNames(t) {
		t.Run(pname, func(t *testing.T) {
			w := newWorld(t)
			w.seedUserData(t)
			p := w.principals()[pi]
			s := w.S
			secrets := p.secrets(w)
			visItems := allVisible(p)
			isVisItem := map[string]bool{}
			for _, id := range visItems {
				isVisItem[id] = true
			}
			allItems := append(append([]string{}, w.A.All...), w.B.All...)

			t.Run("ListLibraries and GetLibrary", func(t *testing.T) {
				libs, err := s.ListLibraries(ctx, p.Acc)
				xMust(t, err)
				xNoLeak(t, "ListLibraries", libs, secrets)
				var got, want []string
				for _, l := range libs {
					got = append(got, l.ID)
				}
				for _, l := range p.Vis {
					want = append(want, l.Lib.ID)
				}
				if !xSetEq(got, want) {
					t.Fatalf("libraries = %v want %v", got, want)
				}
				for _, l := range libs {
					for _, vl := range p.Vis {
						if vl.Lib.ID != l.ID {
							continue
						}
						for kind, ids := range vl.ByKind {
							if l.ItemCounts[kind] != int64(len(ids)) {
								t.Errorf("%s count of %s = %d want %d", l.Name, kind, l.ItemCounts[kind], len(ids))
							}
						}
					}
				}
				for _, l := range w.libs() {
					g, err := s.GetLibrary(ctx, p.Acc, l.Lib.ID)
					if p.sees(l) {
						xMust(t, err)
						if g.ID != l.Lib.ID {
							t.Errorf("GetLibrary id")
						}
					} else if !errors.Is(err, library.ErrNotFound) {
						t.Errorf("GetLibrary(hidden) err = %v, leak: %+v", err, g)
					}
				}
			})

			t.Run("ListItems", func(t *testing.T) {
				for _, kind := range []string{"movie", "series", "season", "episode", "video", "channel", "extra"} {
					sorts := []string{"", library.SortByAdded, library.SortByYear, library.SortByPremiered, library.SortByRating}
					if raceOn {
						sorts = sorts[:1]
					}
					for _, sortName := range sorts {
						pg, err := s.ListItems(ctx, p.Acc, library.ItemFilter{Kinds: []string{kind}, Sort: sortName}, library.Page{Limit: 200})
						xMust(t, err)
						xNoLeak(t, "ListItems "+kind, pg, secrets)
						if !xSetEq(xIDs(pg.Items), visibleIDs(p, kind)) {
							t.Errorf("ListItems kinds=%s sort=%q = %d items, want %d", kind, sortName, len(pg.Items), len(visibleIDs(p, kind)))
						}
					}
				}
				// Default (top level) listing, per library filter, and filters on shared things.
				pg, err := s.ListItems(ctx, p.Acc, library.ItemFilter{}, library.Page{})
				xMust(t, err)
				xNoLeak(t, "ListItems default", pg, secrets)
				want := append(append(visibleIDs(p, "movie"), visibleIDs(p, "series")...), visibleIDs(p, "channel")...)
				if !xSetEq(xIDs(pg.Items), want) {
					t.Errorf("top level = %d want %d", len(pg.Items), len(want))
				}
				for _, l := range w.libs() {
					pg, err := s.ListItems(ctx, p.Acc, library.ItemFilter{LibraryID: l.Lib.ID, Kinds: []string{"movie", "episode", "extra"}}, library.Page{Limit: 200})
					xMust(t, err)
					xNoLeak(t, "ListItems by library", pg, secrets)
					if !p.sees(l) && len(pg.Items) != 0 {
						t.Errorf("hidden library listed %d items", len(pg.Items))
					}
				}
				allKinds := []string{"movie", "series", "season", "episode", "video", "channel", "extra"}
				filters := map[string]library.ItemFilter{
					"shared genre":  {GenreID: w.Shared.Genre, Kinds: allKinds},
					"A genre":       {GenreID: w.A.OnlyGenre, Kinds: allKinds},
					"B genre":       {GenreID: w.B.OnlyGenre, Kinds: allKinds},
					"shared studio": {StudioID: w.Shared.Studio, Kinds: allKinds},
					"B studio":      {StudioID: w.B.OnlyStudio, Kinds: allKinds},
					"shared person": {PersonID: w.Shared.Person, Kinds: allKinds},
					"A person":      {PersonID: w.A.OnlyPerson, Kinds: allKinds},
					"B person":      {PersonID: w.B.OnlyPerson, Kinds: allKinds},
					"year":          {Year: xInt(2001), Kinds: allKinds},
					"played":        {Played: xBool(true), Kinds: allKinds},
					"unplayed":      {Played: xBool(false), Kinds: allKinds},
					"favourite":     {Favourite: xBool(true), Kinds: allKinds},
					"not favourite": {Favourite: xBool(false), Kinds: allKinds},
				}
				for name, f := range filters {
					pg, err := s.ListItems(ctx, p.Acc, f, library.Page{Limit: 200})
					xMust(t, err)
					xNoLeak(t, "ListItems "+name, pg, secrets)
					for _, it := range pg.Items {
						if !isVisItem[it.ID] {
							t.Errorf("%s: invisible item %s", name, it.ID)
						}
					}
				}
				// Exact: shared genre carried by movie, series, first video of each visible library.
				pg, err = s.ListItems(ctx, p.Acc, library.ItemFilter{GenreID: w.Shared.Genre, Kinds: allKinds}, library.Page{Limit: 200})
				xMust(t, err)
				var wantG []string
				for _, l := range p.Vis {
					wantG = append(wantG, l.Movie, l.Series, l.Videos[0])
				}
				if !xSetEq(xIDs(pg.Items), wantG) {
					t.Errorf("shared genre items = %d want %d", len(pg.Items), len(wantG))
				}
				// Parent filters.
				for _, l := range w.libs() {
					for _, parent := range []string{l.Series, l.Seasons[1], l.Channel, l.Movie, l.Tail} {
						pg, err := s.ListItems(ctx, p.Acc, library.ItemFilter{ParentID: parent}, library.Page{Limit: 200})
						if p.sees(l) {
							xMust(t, err)
						} else if !errors.Is(err, library.ErrNotFound) {
							t.Errorf("ListItems parent in hidden library err = %v, %v", err, xDump(pg))
						}
						xNoLeak(t, "ListItems parent", pg, secrets)
					}
				}
			})

			t.Run("ListChildren and ListEpisodes", func(t *testing.T) {
				for _, l := range w.libs() {
					for _, id := range l.All {
						pg, err := s.ListChildren(ctx, p.Acc, id, library.Page{Limit: 200})
						if p.sees(l) {
							xMust(t, err)
						} else if !errors.Is(err, library.ErrNotFound) {
							t.Errorf("ListChildren(hidden %s) err = %v", id, err)
						}
						xNoLeak(t, "ListChildren", pg, secrets)
					}
					for _, id := range []string{l.Series, l.Tail} {
						pg, err := s.ListEpisodes(ctx, p.Acc, id, nil, library.Page{Limit: 200})
						if p.sees(l) {
							xMust(t, err)
							if len(pg.Items) == 0 {
								t.Error("no episodes")
							}
						} else if !errors.Is(err, library.ErrNotFound) {
							t.Errorf("ListEpisodes(hidden) err = %v", err)
						}
						xNoLeak(t, "ListEpisodes", pg, secrets)
						pg, err = s.ListEpisodes(ctx, p.Acc, id, xInt(1), library.Page{})
						if !p.sees(l) && !errors.Is(err, library.ErrNotFound) {
							t.Errorf("ListEpisodes season(hidden) err = %v", err)
						}
						xNoLeak(t, "ListEpisodes season", pg, secrets)
					}
				}
			})

			t.Run("GetItem", func(t *testing.T) {
				for _, id := range allItems {
					d, err := s.GetItem(ctx, p.Acc, id)
					if isVisItem[id] {
						xMust(t, err)
						xNoLeak(t, "GetItem", d, secrets)
					} else {
						if !errors.Is(err, library.ErrNotFound) {
							t.Errorf("GetItem(hidden %s) err = %v", id, err)
						}
						xNoLeak(t, "GetItem hidden", d, []string{id})
					}
				}
				// Episode navigation never points into another library.
				for _, l := range p.Vis {
					for _, id := range l.Episodes {
						d, err := s.GetItem(ctx, p.Acc, id)
						xMust(t, err)
						for _, n := range []string{d.PreviousID, d.NextID} {
							if n != "" && !isVisItem[n] {
								t.Errorf("neighbour %s invisible", n)
							}
						}
					}
				}
			})

			t.Run("GetMediaFile and GetSubtitle", func(t *testing.T) {
				for _, l := range w.libs() {
					for _, id := range l.Files {
						fl, err := s.GetMediaFile(ctx, p.Acc, id)
						if p.sees(l) {
							xMust(t, err)
						} else if !errors.Is(err, library.ErrNotFound) {
							t.Errorf("GetMediaFile(hidden) err = %v", err)
						}
						xNoLeak(t, "GetMediaFile", fl, secrets)
					}
					for _, id := range l.Subs {
						fl, err := s.GetSubtitle(ctx, p.Acc, id)
						if p.sees(l) {
							xMust(t, err)
						} else if !errors.Is(err, library.ErrNotFound) {
							t.Errorf("GetSubtitle(hidden) err = %v", err)
						}
						xNoLeak(t, "GetSubtitle", fl, secrets)
					}
				}
			})

			t.Run("GetArtwork items", func(t *testing.T) {
				for _, l := range w.libs() {
					for _, id := range l.ItemArt {
						a, err := s.GetArtwork(ctx, p.Acc, id)
						if p.sees(l) {
							xMust(t, err)
						} else if !errors.Is(err, library.ErrNotFound) {
							t.Errorf("GetArtwork(hidden item art) err = %v", err)
						}
						xNoLeak(t, "GetArtwork", a, secrets)
					}
				}
			})

			t.Run("GetArtwork person photos", func(t *testing.T) {
				for _, l := range w.libs() {
					_, err := s.GetArtwork(ctx, p.Acc, l.OnlyPhoto)
					if !p.sees(l) && !errors.Is(err, library.ErrNotFound) {
						t.Errorf("GetArtwork(photo of a person credited only in a hidden library) err = %v, want ErrNotFound", err)
					}
					if p.sees(l) {
						xMust(t, err)
					}
				}
			})

			t.Run("people genres studios", func(t *testing.T) {
				wantPeople := []string{}
				for _, l := range p.Vis {
					wantPeople = append(wantPeople, l.OnlyPerson)
				}
				if len(p.Vis) > 0 {
					wantPeople = append(wantPeople, w.Shared.Person)
				}
				pp, err := s.ListPeople(ctx, p.Acc, "", "", library.Page{Limit: 200})
				xMust(t, err)
				xNoLeak(t, "ListPeople", pp, secrets)
				var got []string
				for _, x := range pp.People {
					got = append(got, x.ID)
				}
				if !xSetEq(got, wantPeople) {
					t.Errorf("people = %v want %v", got, wantPeople)
				}
				for _, l := range w.libs() {
					pp, err := s.ListPeople(ctx, p.Acc, l.Lib.ID, "", library.Page{})
					xMust(t, err)
					xNoLeak(t, "ListPeople lib", pp, secrets)
					if !p.sees(l) && len(pp.People) != 0 {
						t.Errorf("hidden library people listed")
					}
					pp, err = s.ListPeople(ctx, p.Acc, "", strings.ToLower(l.Tag), library.Page{})
					xMust(t, err)
					xNoLeak(t, "ListPeople q", pp, secrets)
				}
				for _, id := range []string{w.Shared.Person, w.A.OnlyPerson, w.B.OnlyPerson} {
					per, err := s.GetPerson(ctx, p.Acc, id)
					vis := false
					for _, v := range wantPeople {
						vis = vis || v == id
					}
					if vis {
						xMust(t, err)
					} else if !errors.Is(err, library.ErrNotFound) {
						t.Errorf("GetPerson(%s) err = %v %+v", id, err, per)
					}
				}
				for _, lid := range []string{"", w.A.Lib.ID, w.B.Lib.ID} {
					gs, err := s.ListGenres(ctx, p.Acc, lid)
					xMust(t, err)
					xNoLeak(t, "ListGenres", gs, secrets)
					ss, err := s.ListStudios(ctx, p.Acc, lid)
					xMust(t, err)
					xNoLeak(t, "ListStudios", ss, secrets)
					wantG, wantS := map[string]int64{}, map[string]int64{}
					for _, l := range p.Vis {
						if lid != "" && lid != l.Lib.ID {
							continue
						}
						wantG["Shared Genre"] += 3
						wantG["Only "+l.Tag+" Genre"]++
						wantS["Shared Studio"] += 2
						wantS["Only "+l.Tag+" Studio"]++
					}
					chk := func(what string, got []library.NamedCount, want map[string]int64) {
						m := map[string]int64{}
						for _, g := range got {
							m[g.Name] = g.ItemCount
						}
						if !reflect.DeepEqual(m, want) && !(len(m) == 0 && len(want) == 0) {
							t.Errorf("%s lib=%q = %v want %v", what, lid, m, want)
						}
					}
					chk("genres", gs, wantG)
					chk("studios", ss, wantS)
				}
			})

			t.Run("Search", func(t *testing.T) {
				for _, q := range []string{"common", "aardvark", "bonobo", "shared", "sam", "only", "episode", "clip", "tail", "series", "season", "trailer", "featurette", "movie", "a", "e"} {
					for _, lid := range []string{"", w.A.Lib.ID, w.B.Lib.ID} {
						res, err := s.Search(ctx, p.Acc, q, lid, 50)
						xMust(t, err)
						xNoLeak(t, "Search "+q, res, secrets)
						for _, it := range res.Items {
							if !isVisItem[it.ID] {
								t.Errorf("search %q returned invisible item", q)
							}
						}
					}
				}
				res, err := s.Search(ctx, p.Acc, "common", "", 50)
				xMust(t, err)
				var want []string
				for _, l := range p.Vis {
					want = append(want, l.Movie, l.Series, l.Tail, l.Channel)
				}
				if !xSetEq(xIDs(res.Items), want) {
					t.Errorf("search common = %d items want %d", len(res.Items), len(want))
				}
				res, err = s.Search(ctx, p.Acc, "sam", "", 50)
				xMust(t, err)
				want = nil
				for _, l := range p.Vis {
					want = append(want, l.Movie, l.Series, l.Episodes[1])
				}
				if !xSetEq(xIDs(res.Items), want) {
					t.Errorf("search sam = %d items want %d", len(res.Items), len(want))
				}
				if (len(res.People) == 1) != (len(p.Vis) > 0) || len(res.People) > 1 {
					t.Errorf("search sam people = %d", len(res.People))
				}
				// A person credited only in a hidden library is not findable.
				for _, l := range p.hidden(w) {
					res, err := s.Search(ctx, p.Acc, "only "+strings.ToLower(l.Tag), "", 50)
					xMust(t, err)
					if len(res.People) != 0 || len(res.Items) != 0 {
						t.Errorf("hidden person findable: %s", xDump(res))
					}
				}
			})

			t.Run("Home", func(t *testing.T) {
				h, err := s.Home(ctx, p.Acc)
				xMust(t, err)
				xNoLeak(t, "Home", h, secrets)
				var cw, nu, fav []string
				// B's rows are newer than A's, and a library's favourites go channel, series, movie.
				for i := len(p.Vis) - 1; i >= 0; i-- {
					l := p.Vis[i]
					cw = append(cw, l.Episodes[2])
					nu = append(nu, l.TailEpisodes[1])
					fav = append(fav, l.Channel, l.Series, l.Movie)
				}
				if p.Acc.UserID == "" || p.Name == "SystemAccess" {
					cw, nu, fav = nil, nil, nil
				}
				if !xEq(xIDs(h.ContinueWatching), cw) {
					t.Errorf("continue = %v want %v", xIDs(h.ContinueWatching), cw)
				}
				if !xEq(xIDs(h.NextUp), nu) {
					t.Errorf("next up = %v want %v", xIDs(h.NextUp), nu)
				}
				if !xEq(xIDs(h.Favourites), fav) {
					t.Errorf("favourites = %v want %v", xIDs(h.Favourites), fav)
				}
				if len(h.Latest) != len(p.Vis) {
					t.Fatalf("latest sections = %d want %d", len(h.Latest), len(p.Vis))
				}
				for i, sec := range h.Latest {
					if sec.LibraryID != p.Vis[i].Lib.ID {
						t.Errorf("section %d is %s", i, sec.LibraryName)
					}
					l := p.Vis[i]
					if !xSetEq(xIDs(sec.Items), []string{l.Movie, l.Videos[0], l.Videos[1], l.Series, l.Tail}) {
						t.Errorf("latest items of %s = %d", l.Tag, len(sec.Items))
					}
				}
			})

			t.Run("user data is the caller's own", func(t *testing.T) {
				for _, l := range p.Vis {
					d, err := s.GetItem(ctx, p.Acc, l.Movie)
					xMust(t, err)
					if d.UserData.PlayCount != p.PlayCount {
						t.Errorf("play_count = %d want %d (another user's data?)", d.UserData.PlayCount, p.PlayCount)
					}
					if p.PlayCount == 0 && (d.UserData.Played || d.UserData.Favourite) {
						t.Errorf("system access sees user data: %+v", d.UserData)
					}
					series, err := s.GetItem(ctx, p.Acc, l.Series)
					xMust(t, err)
					wantUnplayed := int64(1)
					if p.PlayCount == 0 {
						wantUnplayed = 4
					}
					if series.UserData.UnplayedCount != wantUnplayed || series.ChildCount != 4 {
						t.Errorf("series unplayed = %d child %d", series.UserData.UnplayedCount, series.ChildCount)
					}
				}
			})
		})
	}
}

func TestAccessMatrixMutations(t *testing.T) {
	ctx := context.Background()
	for pi, name := range xPrincipalNames(t) {
		t.Run(name, func(t *testing.T) {
			w := newWorld(t)
			p := w.principals()[pi]
			// A bystander with all access has a row on everything; it must never change.
			bystander := librarytest.All(w.D, w.UAll)
			for _, l := range w.libs() {
				for _, id := range l.All {
					if _, err := w.S.SetFavourite(ctx, bystander, id, true); err != nil {
						t.Fatal(err)
					}
				}
			}
			snap := func(user string) string {
				rows, err := w.D.Query(`SELECT item_id, played, play_count, favourite, position_ms, IFNULL(last_played_at,-1), updated_at FROM user_data WHERE user_id = ? ORDER BY item_id`, user)
				xMust(t, err)
				defer rows.Close()
				var b strings.Builder
				for rows.Next() {
					var id string
					var a, c, d, e, f, g int64
					xMust(t, rows.Scan(&id, &a, &c, &d, &e, &f, &g))
					b.WriteString(strings.Join([]string{id, itoa(a), itoa(c), itoa(d), itoa(e), itoa(f), itoa(g)}, ","))
					b.WriteString(";")
				}
				return b.String()
			}
			before := snap(w.UAll)
			for _, l := range w.libs() {
				for _, id := range l.All {
					ops := []string{"played", "unplayed", "fav", "unfav", "progress", "progress_end", "progress_with", "played_at", "progress_at"}
					if raceOn {
						ops = []string{"played", "fav", "progress"}
					}
					var kind string
					xMust(t, w.D.QueryRow(`SELECT kind FROM items WHERE id = ?`, id).Scan(&kind))
					container := kind == library.ItemSeries || kind == library.ItemSeason || kind == library.ItemChannel
					for _, fn := range ops {
						var err error
						switch fn {
						case "played":
							_, err = w.S.SetPlayed(ctx, p.Acc, id, true)
						case "unplayed":
							_, err = w.S.SetPlayed(ctx, p.Acc, id, false)
						case "fav":
							_, err = w.S.SetFavourite(ctx, p.Acc, id, true)
						case "unfav":
							_, err = w.S.SetFavourite(ctx, p.Acc, id, false)
						case "progress":
							_, err = w.S.SetProgress(ctx, p.Acc, id, 2_000_000, 6_000_000, true)
						case "progress_end":
							_, err = w.S.SetProgress(ctx, p.Acc, id, 5_900_000, 6_000_000, true)
						case "played_at":
							at := int64(1)
							_, _, err = w.S.SetPlayedAt(ctx, p.Acc, id, true, &at)
						case "progress_at":
							at := int64(1)
							_, err = w.S.SetProgressAt(ctx, p.Acc, id, 1_000_000, 6_000_000, true, &at)
						case "progress_with":
							ran := false
							_, err = w.S.SetProgressWith(ctx, p.Acc, id, 3_000_000, 6_000_000, false, func(*sql.Tx, library.ProgressResult) error {
								ran = true
								return nil
							})
							if ran != (err == nil) {
								t.Errorf("progress_with on %s: within ran %v, err %v", id, ran, err)
							}
						}
						isProgress := strings.HasPrefix(fn, "progress")
						switch {
						case p.Name == "SystemAccess":
							if !errors.Is(err, library.ErrInvalid) {
								t.Errorf("%s as system err = %v", fn, err)
							}
						case p.sees(l) && isProgress && container:
							// Progress applies to playable items only.
							if !errors.Is(err, library.ErrInvalid) {
								t.Errorf("%s on visible container %s err = %v", fn, id, err)
							}
						case p.sees(l):
							if err != nil {
								t.Errorf("%s visible %s: %v", fn, id, err)
							}
						default:
							if !errors.Is(err, library.ErrNotFound) {
								t.Errorf("%s hidden %s err = %v", fn, id, err)
							}
						}
					}
				}
			}
			// No row at all for the caller in a hidden library.
			for _, l := range p.hidden(w) {
				n := xCount(t, w.D, `SELECT COUNT(*) FROM user_data ud JOIN items i ON i.id = ud.item_id WHERE i.library_id = ? AND ud.user_id = ?`, l.Lib.ID, p.Acc.UserID)
				if p.Acc.UserID == w.UAll {
					continue
				}
				if n != 0 {
					t.Errorf("%d user_data rows written for %q in hidden library %s", n, p.Acc.UserID, l.Tag)
				}
			}
			if p.Acc.UserID != w.UAll {
				if after := snap(w.UAll); after != before {
					t.Errorf("another user's data changed")
				}
			}
			// Also nothing for users that do not exist in the hidden libs: row count by user.
			var users []string
			rows, _ := w.D.Query(`SELECT DISTINCT user_id FROM user_data`)
			for rows.Next() {
				var u string
				_ = rows.Scan(&u)
				users = append(users, u)
			}
			rows.Close()
			sort.Strings(users)
			for _, u := range users {
				if u != p.Acc.UserID && u != w.UAll {
					t.Errorf("rows written for unexpected user %q", u)
				}
			}
		})
	}
}

func itoa(n int64) string { return fmtInt(n) }

func fmtInt(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	if neg {
		return "-" + string(b)
	}
	return string(b)
}

func TestAccessGrantAndRevokeTakeEffectImmediately(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	svc := access.New(w.D, nil, nil)
	check := func(want bool) {
		acc := librarytest.Set(svc, w.UNone)
		t.Helper()
		_, err := w.S.GetItem(ctx, acc, w.A.Movie)
		if (err == nil) != want {
			t.Fatalf("GetItem visible=%v want %v (err %v)", err == nil, want, err)
		}
		libs, _ := w.S.ListLibraries(ctx, acc)
		if (len(libs) == 1) != want {
			t.Fatalf("libraries = %d want visible=%v", len(libs), want)
		}
		pg, _ := w.S.ListItems(ctx, acc, library.ItemFilter{}, library.Page{})
		if (len(pg.Items) > 0) != want {
			t.Fatalf("items = %d want visible=%v", len(pg.Items), want)
		}
		res, _ := w.S.Search(ctx, acc, "common", "", 10)
		if (len(res.Items) > 0) != want {
			t.Fatalf("search = %d want visible=%v", len(res.Items), want)
		}
		_, err = w.S.GetMediaFile(ctx, acc, w.A.Files[0])
		if (err == nil) != want {
			t.Fatalf("media file visible=%v", err == nil)
		}
	}
	check(false)
	sh := librarytest.Grant(t, w.D, w.UNone, w.A.Lib.ID)
	check(true)
	err := svc.Revoke(ctx, access.Actor{UserID: w.A.Lib.OwnerID}, sh.ID)
	xMust(t, err)
	_, err = w.D.Exec("DELETE FROM user_library_access WHERE user_id=?", w.UNone)
	xMust(t, err)
	check(false)
	librarytest.Grant(t, w.D, w.UNone, w.A.Lib.ID)
	check(true)
	_, err = w.S.DeleteLibraryForTest(ctx, w.A.Lib.ID)
	xMust(t, err)
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM user_library_access WHERE library_id = ?`, w.A.Lib.ID); n != 0 {
		t.Errorf("grants survive library deletion: %d", n)
	}
}

// TestAccessDisabledUser documents what the store does about users.disabled:
// nothing. The Access value is trusted; auth must refuse a disabled user
// before building one.
func TestAccessDisabledUser(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	a := librarytest.For(w.D, w.UA)
	_, err := w.D.Exec(`UPDATE users SET disabled = 1 WHERE id = ?`, w.UA)
	xMust(t, err)
	if _, err := w.S.GetItem(ctx, a, w.A.Movie); err != nil {
		t.Fatalf("store unexpectedly rejects: %v", err)
	}
	t.Log("store does not consult users.disabled or users.all_libraries: Access is trusted as passed (auth must enforce)")
	// all_libraries in the users table is likewise ignored for a plain Access.
	if _, err := w.S.GetItem(ctx, access.Set{UserID: w.UAll}, w.A.Movie); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("Access without AllLibraries should not read users.all_libraries: %v", err)
	}
	// Anonymous.
	if _, err := w.S.GetItem(ctx, access.Set{}, w.A.Movie); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("zero Access err = %v", err)
	}
	// Unknown user with AllLibraries cannot write user data (FK), and gets no ErrNotFound.
	_, err = w.S.SetFavourite(ctx, librarytest.All(w.D, "ghost"), w.A.Movie, true)
	t.Logf("SetFavourite for a user that does not exist: %v", err)
	if err == nil {
		t.Error("expected foreign key failure for unknown user")
	}
}

func xPrincipalNames(t testing.TB) []string {
	var names []string
	for _, p := range newWorld(t).principals() {
		names = append(names, p.Name)
	}
	return names
}
