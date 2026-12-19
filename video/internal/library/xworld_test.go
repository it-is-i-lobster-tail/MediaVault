package library_test

// Shared helpers and the "two libraries" world used by the access matrix and
// several other test files. Helper names carry an x prefix so they cannot
// clash with other test files in the package.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func xInt(n int) *int         { return &n }
func xI64(n int64) *int64     { return &n }
func xF64(f float64) *float64 { return &f }
func xBool(b bool) *bool      { return &b }
func xMust(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

func xIDs(items []library.ItemSummary) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}

func xSorted(in []string) []string {
	out := append([]string{}, in...)
	sort.Strings(out)
	return out
}

func xEq(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func xSetEq(a, b []string) bool { return xEq(xSorted(a), xSorted(b)) }

func xDump(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%+v", v)
	}
	return string(b)
}

// xOpenFile opens a file-backed (WAL) database and store.
func xOpenFile(t testing.TB) (*sql.DB, *library.Store, *librarytest.Clock) {
	t.Helper()
	d, err := db.Open(context.Background(), filepath.Join(t.TempDir(), "mediavault.db"))
	if err != nil {
		t.Fatalf("open file db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	clock := librarytest.NewClock(testEpoch)
	s := librarytest.NewStore(d, clock.Now)
	librarytest.StartSearch(t, s)
	stores.Store(d, s)
	t.Cleanup(func() { stores.Delete(d) })
	return d, s, clock
}

func xCount(t testing.TB, d *sql.DB, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := d.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("count %q: %v", query, err)
	}
	return n
}

// ------------------------------------------------------------------ world

// libW is one library of the access world and the ids built in it.
type libW struct {
	Lib library.Library
	Tag string // Aardvark | Bonobo: a word that must never reach an outsider

	Movie, MovieExtra, Series, SeriesExtra, Tail, Channel string
	Seasons                                               []string // of Series: 0 (specials), 1, 2
	TailSeason                                            string
	Episodes                                              []string // of Series: S0E1, S1E1, S1E2, S2E1
	TailEpisodes                                          []string
	Videos                                                []string
	ByKind                                                map[string][]string
	All                                                   []string
	Files                                                 []string
	Subs                                                  []string
	ItemArt                                               []string
	OnlyPerson, OnlyPhoto                                 string
	OnlyGenre, OnlyStudio                                 string
}

const (
	tagA = "Aardvark"
	tagB = "Bonobo"
)

// world is two populated libraries and five users.
type world struct {
	D      *sql.DB
	S      *library.Store
	Clock  *librarytest.Clock
	A, B   *libW
	Shared struct{ Genre, Studio, Person, Photo string }

	UA, UB, UNone, UAll, UAdmin string
}

func (w *world) libs() []*libW { return []*libW{w.A, w.B} }

// Principal is a caller and what it should see.
type principal struct {
	Name string
	Acc  access.Set
	Vis  []*libW
	// PlayCount is the play_count the world gave this user's data ("" users
	// and SystemAccess have none).
	PlayCount int64
}

func (w *world) principals() []principal {
	return []principal{
		{"user with A only", librarytest.For(w.D, w.UA), []*libW{w.A}, 1},
		{"user with B only", librarytest.For(w.D, w.UB), []*libW{w.B}, 2},
		{"user with no grants", access.Set{UserID: w.UNone}, nil, 3},
		{"user with all_libraries", librarytest.All(w.D, w.UAll), []*libW{w.A, w.B}, 4},
		{"admin without grants", access.Set{UserID: w.UAdmin}, nil, 5},
		{"SystemAccess", access.System, []*libW{w.A, w.B}, 0},
	}
}

func (p principal) sees(l *libW) bool {
	for _, v := range p.Vis {
		if v == l {
			return true
		}
	}
	return false
}

// hidden lists libraries the principal must not see.
func (p principal) hidden(w *world) []*libW {
	var out []*libW
	for _, l := range w.libs() {
		if !p.sees(l) {
			out = append(out, l)
		}
	}
	return out
}

// secrets are strings that must not appear anywhere in anything returned to p.
func (p principal) secrets(w *world) []string {
	var out []string
	for _, l := range p.hidden(w) {
		out = append(out, l.Tag, l.Lib.ID)
		out = append(out, l.All...)
		out = append(out, l.Files...)
		out = append(out, l.Subs...)
		out = append(out, l.ItemArt...)
		out = append(out, l.OnlyPerson, l.OnlyGenre, l.OnlyStudio)
		for _, f := range l.Lib.Folders {
			out = append(out, f.ID)
		}
	}
	return out
}

// xNoLeak fails if any secret appears in v.
func xNoLeak(t testing.TB, what string, v any, secrets []string) {
	t.Helper()
	s := xDump(v)
	for _, sec := range secrets {
		if sec != "" && strings.Contains(s, sec) {
			t.Errorf("LEAK in %s: output contains %q", what, sec)
		}
	}
}

var testEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

const xUserDataBase = int64(1_800_000_000_000)

// setUD writes a user_data row directly (progress reporting is phase 2, so
// there is no store method for positions).
func (w *world) setUD(t testing.TB, user, item string, played bool, playCount int64, pos int64, fav bool, last int64) {
	t.Helper()
	var lp any
	if last != 0 {
		lp = last
	}
	// Replaces the whole row (favourited_at back to NULL), on SQLite and
	// Postgres alike.
	_, err := w.D.Exec(`INSERT INTO user_data (user_id, item_id, played, play_count, favourite, position_ms, last_played_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (user_id, item_id) DO UPDATE SET played = excluded.played, play_count = excluded.play_count,
    favourite = excluded.favourite, favourited_at = NULL, position_ms = excluded.position_ms,
    last_played_at = excluded.last_played_at, updated_at = excluded.updated_at`, user, item, b2i(played), playCount, b2i(fav), pos, lp, last)
	if err != nil {
		t.Fatalf("setUD: %v", err)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func newWorld(t testing.TB) *world {
	t.Helper()
	d, s, clock := librarytest.Open(t)
	return buildWorld(t, d, s, clock)
}

func buildWorld(t testing.TB, d *sql.DB, s *library.Store, clock *librarytest.Clock) *world {
	t.Helper()
	w := &world{D: d, S: s, Clock: clock, UA: "u-a", UB: "u-b", UNone: "u-none", UAll: "u-all", UAdmin: "u-admin"}
	for _, u := range []struct {
		id  string
		all bool
	}{{w.UA, false}, {w.UB, false}, {w.UNone, false}, {w.UAll, true}, {w.UAdmin, false}} {
		librarytest.CreateUser(t, d, u.id, u.id, u.all)
	}
	if _, err := d.Exec(`UPDATE users SET is_admin = 1 WHERE id = ?`, w.UAdmin); err != nil {
		t.Fatal(err)
	}
	w.A = w.buildLib(t, tagA, "root-a", 2000)
	w.B = w.buildLib(t, tagB, "root-b", 2001)
	librarytest.Grant(t, d, w.UA, w.A.Lib.ID)
	librarytest.Grant(t, d, w.UB, w.B.Lib.ID)

	librarytest.CatchUpSearch(t, s)
	stores.Store(d, s)
	t.Cleanup(func() { stores.Delete(d) })
	return w
}

func (w *world) buildLib(t testing.TB, tag, root string, year int) *libW {
	t.Helper()
	ctx := context.Background()
	s := w.S
	lib, err := librarytest.CreateLibrary(ctx, s, tag+" Lib", library.KindShows, []library.Folder{{Root: root, Path: "."}})
	xMust(t, err)
	l := &libW{Lib: lib, Tag: tag, ByKind: map[string][]string{}}
	nf := 0
	addFile := func(wr *library.Writer, rel string) string {
		nf++
		id, err := wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: rel, FileKey: "k:" + tag + rel, Size: 10, Mtime: 1})
		if err != nil {
			t.Fatal(err)
		}
		xMust(t, wr.SetProbeResult(ctx, id, library.ProbeData{Container: "mkv", DurationMs: xI64(1000), Probe: []byte(`{"tag":"` + tag + `"}`)}))
		l.Files = append(l.Files, id)
		return id
	}
	item := func(wr *library.Writer, in library.ItemInput) string {
		in.LibraryID = lib.ID
		id, _, err := wr.UpsertItem(ctx, in)
		if err != nil {
			t.Fatalf("upsert %s: %v", in.ScanKey, err)
		}
		l.ByKind[in.Kind] = append(l.ByKind[in.Kind], id)
		l.All = append(l.All, id)
		return id
	}
	leaf := func(wr *library.Writer, in library.ItemInput) string {
		id := item(wr, in)
		xMust(t, wr.AttachMediaFile(ctx, addFile(wr, in.ScanKey+".mkv"), id, "", 0))
		return id
	}
	shared := func(wr *library.Writer) {}
	_ = shared
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		l.Movie = leaf(wr, library.ItemInput{Kind: library.ItemMovie, ScanKey: "movie", Title: "Common Movie " + tag, Year: xInt(year), Overview: "overview " + tag})
		// A second version with a subtitle, to have more file and subtitle ids.
		f2 := addFile(wr, "movie-4k.mkv")
		xMust(t, wr.AttachMediaFile(ctx, f2, l.Movie, "4K", 0))
		sub := func(f string, rel string) {
			xMust(t, wr.SetSubtitles(ctx, f, []library.SubtitleInput{{RelPath: rel, Format: "srt", Language: "en"}}))
		}
		sub(l.Files[0], "movie.en.srt")
		sub(f2, "movie-4k.en.srt")
		l.MovieExtra = leaf(wr, library.ItemInput{Kind: library.ItemExtra, ScanKey: "movie/extras/trailer", ParentID: l.Movie, Title: "Common Trailer " + tag, ExtraKind: "trailer"})

		l.Series = item(wr, library.ItemInput{Kind: library.ItemSeries, ScanKey: "series", Title: "Common Series " + tag, Year: xInt(year)})
		l.SeriesExtra = leaf(wr, library.ItemInput{Kind: library.ItemExtra, ScanKey: "series/extras/feat", ParentID: l.Series, SeriesID: l.Series, Title: "Series Featurette " + tag, ExtraKind: "featurette"})
		for _, sn := range []int{0, 1, 2} {
			sid := item(wr, library.ItemInput{Kind: library.ItemSeason, ScanKey: fmt.Sprintf("series/s%d", sn), ParentID: l.Series, SeriesID: l.Series, Title: fmt.Sprintf("Season %d", sn), IndexNumber: xInt(sn)})
			l.Seasons = append(l.Seasons, sid)
			eps := map[int][]int{0: {1}, 1: {1, 2}, 2: {1}}[sn]
			for _, e := range eps {
				eid := leaf(wr, library.ItemInput{Kind: library.ItemEpisode, ScanKey: fmt.Sprintf("series/s%de%d", sn, e), ParentID: sid, SeriesID: l.Series,
					Title: fmt.Sprintf("Episode S%dE%d %s", sn, e, tag), SeasonNumber: xInt(sn), IndexNumber: xInt(e)})
				l.Episodes = append(l.Episodes, eid)
			}
		}
		l.Tail = item(wr, library.ItemInput{Kind: library.ItemSeries, ScanKey: "tail", Title: "Common Tail " + tag})
		l.TailSeason = item(wr, library.ItemInput{Kind: library.ItemSeason, ScanKey: "tail/s1", ParentID: l.Tail, SeriesID: l.Tail, Title: "Season 1", IndexNumber: xInt(1)})
		for e := 1; e <= 2; e++ {
			l.TailEpisodes = append(l.TailEpisodes, leaf(wr, library.ItemInput{Kind: library.ItemEpisode, ScanKey: fmt.Sprintf("tail/s1e%d", e), ParentID: l.TailSeason, SeriesID: l.Tail,
				Title: fmt.Sprintf("Tail Episode %d %s", e, tag), SeasonNumber: xInt(1), IndexNumber: xInt(e)}))
		}
		l.Channel = item(wr, library.ItemInput{Kind: library.ItemChannel, ScanKey: "channel", Title: "Common Channel " + tag})
		for v := 1; v <= 2; v++ {
			l.Videos = append(l.Videos, leaf(wr, library.ItemInput{Kind: library.ItemVideo, ScanKey: fmt.Sprintf("channel/v%d", v), ParentID: l.Channel,
				Title: fmt.Sprintf("Clip %d %s", v, tag), Premiered: fmt.Sprintf("2024-0%d-01", v)}))
		}

		// Subtitles for an episode too (a subtitle id outside the movie).
		for _, id := range l.Files {
			_ = id
		}

		// People, genres, studios: one shared, one exclusive of each.
		sharedPerson := "Shared Sam"
		onlyPerson := "Only " + tag + "son"
		ids, err := wr.SetItemPeople(ctx, l.Movie, []library.CreditInput{
			{Name: sharedPerson, Role: "actor", Character: "Hero", Position: 0},
			{Name: onlyPerson, Role: "director"},
		})
		if err != nil {
			return err
		}
		w.Shared.Person, l.OnlyPerson = ids[0], ids[1]
		if _, err := wr.SetItemPeople(ctx, l.Series, []library.CreditInput{{Name: sharedPerson, Role: "creator"}}); err != nil {
			return err
		}
		if _, err := wr.SetItemPeople(ctx, l.Episodes[1], []library.CreditInput{{Name: sharedPerson, Role: "guest", Character: "Cameo"}, {Name: onlyPerson, Role: "writer"}}); err != nil {
			return err
		}
		xMust(t, wr.SetItemGenres(ctx, l.Movie, []string{"Shared Genre", "Only " + tag + " Genre"}))
		xMust(t, wr.SetItemGenres(ctx, l.Series, []string{"Shared Genre"}))
		xMust(t, wr.SetItemGenres(ctx, l.Videos[0], []string{"shared genre"}))
		xMust(t, wr.SetItemStudios(ctx, l.Movie, []string{"Shared Studio", "Only " + tag + " Studio"}))
		xMust(t, wr.SetItemStudios(ctx, l.Channel, []string{"Shared Studio"}))

		// Artwork: item posters, one person photo each.
		for _, it := range []struct{ id, kind string }{{l.Movie, "poster"}, {l.Series, "poster"}, {l.Series, "backdrop"}, {l.Episodes[1], "thumb"}, {l.Channel, "logo"}} {
			aid, err := wr.UpsertItemArtwork(ctx, it.id, it.kind, library.ArtworkInput{Source: "embedded", ETag: "e-" + tag, Width: 100, Height: 150})
			if err != nil {
				return err
			}
			l.ItemArt = append(l.ItemArt, aid)
		}
		if l.OnlyPhoto, err = wr.UpsertPersonArtwork(ctx, l.OnlyPerson, library.ArtworkInput{Source: "embedded", ETag: "p-" + tag, Width: 10, Height: 10}); err != nil {
			return err
		}
		if w.Shared.Photo, err = wr.UpsertPersonArtwork(ctx, w.Shared.Person, library.ArtworkInput{Source: "embedded", ETag: "ps", Width: 10, Height: 10}); err != nil {
			return err
		}
		return wr.RecomputeLibrary(ctx, lib.ID)
	}))
	for _, g := range []string{"Only " + tag + " Genre"} {
		xMust(t, w.D.QueryRow(`SELECT id FROM genres WHERE name = ?`, g).Scan(&l.OnlyGenre))
	}
	xMust(t, w.D.QueryRow(`SELECT id FROM studios WHERE name = ?`, "Only "+tag+" Studio").Scan(&l.OnlyStudio))
	xMust(t, w.D.QueryRow(`SELECT id FROM genres WHERE name = 'Shared Genre'`).Scan(&w.Shared.Genre))
	xMust(t, w.D.QueryRow(`SELECT id FROM studios WHERE name = 'Shared Studio'`).Scan(&w.Shared.Studio))
	// Subtitle ids.
	rows, err := w.D.Query(`SELECT s.id FROM subtitles s JOIN media_files m ON m.id = s.media_file_id WHERE m.library_id = ? ORDER BY s.id`, lib.ID)
	xMust(t, err)
	for rows.Next() {
		var id string
		xMust(t, rows.Scan(&id))
		l.Subs = append(l.Subs, id)
	}
	rows.Close()
	return l
}

// seedUserData gives every user the same shape of data on both libraries,
// with a play_count that identifies the user.
func (w *world) seedUserData(t testing.TB) {
	t.Helper()
	for i, u := range []string{w.UA, w.UB, w.UNone, w.UAll, w.UAdmin} {
		pc := int64(i + 1)
		for k, l := range w.libs() {
			base := xUserDataBase + int64(k)*1000
			w.setUD(t, u, l.Movie, true, pc, 0, true, base+1)
			w.setUD(t, u, l.Series, false, 0, 0, true, base+2) // favourite container (updated_at orders favourites)
			w.setUD(t, u, l.Channel, false, 0, 0, true, base+3)
			// Series: S0E1, S1E1, S2E1 played; S1E2 in progress.
			w.setUD(t, u, l.Episodes[0], true, pc, 0, false, base+10)
			w.setUD(t, u, l.Episodes[1], true, pc, 0, false, base+11)
			w.setUD(t, u, l.Episodes[2], false, 0, 5000, false, base+12)
			w.setUD(t, u, l.Episodes[3], true, pc, 0, false, base+13)
			// Tail: first episode played, second not: next up.
			w.setUD(t, u, l.TailEpisodes[0], true, pc, 0, false, base+20)
			w.setUD(t, u, l.Videos[0], true, pc, 0, false, base+30)
		}
	}
}

func newStore(t testing.TB) (*sql.DB, *library.Store, *librarytest.Clock) {
	t.Helper()
	d, s, clock := librarytest.Open(t)
	stores.Store(d, s)
	t.Cleanup(func() { stores.Delete(d) })
	return d, s, clock
}
