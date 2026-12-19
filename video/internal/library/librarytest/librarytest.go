// Package librarytest seeds a small library through the library write API,
// for tests of library and of the packages above it. Libraries are made
// only through core/access (CreateLibrary), as the server makes them.
package librarytest

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/core/logging"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
)

// Clock is a deterministic clock: each call returns one millisecond later.
type Clock struct{ ms atomic.Int64 }

// NewClock starts a Clock at start.
func NewClock(start time.Time) *Clock {
	c := &Clock{}
	c.ms.Store(start.UnixMilli())
	return c
}

// Now returns the next instant.
func (c *Clock) Now() time.Time { return time.UnixMilli(c.ms.Add(1)) }

// Advance moves the clock forward by d.
func (c *Clock) Advance(d time.Duration) { c.ms.Add(d.Milliseconds()) }

// Fixture is what Seed built. Episode and video ids are in natural order.
type Fixture struct {
	Access     *access.Service
	FilmsShare access.Share
	DB         *sql.DB
	Store      *library.Store
	Clock      *Clock

	Films, TV, Tube library.Library

	// Films: The Matrix (1999; versions "" and "4K"), Alien (1979), Blade
	// Runner (1982).
	MatrixID, AlienID, BladeRunnerID string
	MatrixFileIDs                    []string // "" version, then "4K"
	MatrixPosterID                   string
	KeanuID                          string // Keanu Reeves, with a photo
	KeanuPhotoID                     string

	// TV: Breaking Bad, season 1 (3 episodes), season 2 (2 episodes).
	SeriesID   string
	SeasonIDs  []string
	EpisodeIDs []string

	// Tube: one channel with two videos.
	ChannelID string
	VideoIDs  []string

	// Users: Admin sees all libraries; Alice has Films and TV; Bob has none.
	AdminID, AliceID, BobID string
}

// Admin may see every library.
func (f *Fixture) Admin() access.Set {
	return Set(f.Access, f.AdminID)
}

// Alice may see Films and TV.
func (f *Fixture) Alice() access.Set { return Set(f.Access, f.AliceID) }

// Bob may see nothing.
func (f *Fixture) Bob() access.Set { return Set(f.Access, f.BobID) }

// Open returns an empty in-memory database and store with a Clock.
func Open(t testing.TB) (*sql.DB, *library.Store, *Clock) {
	t.Helper()
	d, err := db.OpenMemory(context.Background())
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { d.Close() })
	clock := NewClock(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	s := NewStore(d, clock.Now)
	StartSearch(t, s)
	CatchUpSearch(t, s) // the first build, of nothing, is done before any search
	return d, s, clock
}

var (
	storesMu sync.Mutex
	stores   = map[*library.Store]*sql.DB{}
)

// NewStore is library.New for tests, remembering the database so
// CreateLibrary can go through core/access.
func NewStore(d *sql.DB, now func() time.Time) *library.Store {
	s := library.New(d, now)
	storesMu.Lock()
	stores[s] = d
	storesMu.Unlock()
	return s
}

// CreateLibrary creates a video library with its folders the way the
// admin route does: through core/access (accesstest.CreateLibrary, owned
// by accesstest.OwnerID), the folders attached in its transaction. s must
// come from NewStore or Open. Errors are core/access's or the store's,
// unchanged.
func CreateLibrary(ctx context.Context, s *library.Store, name, kind string, folders []library.Folder) (library.Library, error) {
	storesMu.Lock()
	d, ok := stores[s]
	storesMu.Unlock()
	if !ok {
		panic("librarytest.CreateLibrary: the store was not made by librarytest.NewStore or Open")
	}
	l, err := accesstest.CreateLibrary(ctx, d, name, kind, StepFor(s, folders))
	if err != nil {
		return library.Library{}, err
	}
	return s.GetLibrary(ctx, access.System, l.ID)
}

// UpdateLibrary renames a library made by CreateLibrary and replaces its
// folders as the admin route does: through core/access, the folders in
// its transaction. It returns the ids of the artwork rows that went.
func UpdateLibrary(ctx context.Context, s *library.Store, id, name string, folders []library.Folder) (library.Library, []string, error) {
	storesMu.Lock()
	d, ok := stores[s]
	storesMu.Unlock()
	if !ok {
		panic("librarytest.UpdateLibrary: the store was not made by librarytest.NewStore or Open")
	}
	var removed []string
	_, err := accesstest.UpdateLibrary(ctx, d, id, access.LibraryPatch{
		Name: &name,
		Step: func(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
			var err error
			if removed, err = s.ReplaceFoldersIn(ctx, tx, id, folders); err != nil {
				return nil, err
			}
			return func(context.Context) { s.LibrariesChanged() }, nil
		},
	})
	if err != nil {
		return library.Library{}, nil, err
	}
	l, err := s.GetLibrary(ctx, access.System, id)
	return l, removed, err
}

// StepFor is the in-transaction step that attaches folders to a new
// library, telling s's hooks once the create has committed.
func StepFor(s *library.Store, folders []library.Folder) access.LibraryStep {
	return func(ctx context.Context, tx *sql.Tx, id string) (func(context.Context), error) {
		if err := s.CreateLibraryIn(ctx, tx, id, folders); err != nil {
			return nil, err
		}
		return func(context.Context) { s.LibrariesChanged() }, nil
	}
}

// StartSearch starts s's search index and closes it when the test ends
// (before a database closed by an earlier cleanup). Searches answer
// library.ErrSearchPreparing until its first build is done
// (CatchUpSearch waits for it).
func StartSearch(t testing.TB, s *library.Store) {
	t.Helper()
	x, err := s.StartSearch(feed.Options{Logger: logging.Discard()})
	if err != nil {
		t.Fatalf("start search: %v", err)
	}
	t.Cleanup(func() { _ = x.Close() })
}

// CatchUpSearch waits until s's search index holds every change committed
// so far: the index follows the database moments after a commit, and a
// test searching right after a write must not race it.
func CatchUpSearch(t testing.TB, s *library.Store) {
	t.Helper()
	x := s.SearchIndex()
	if x == nil {
		t.Fatal("the store's search index is not running")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := x.CatchUp(ctx); err != nil {
		t.Fatalf("search catch-up: %v", err)
	}
}

// CreateUser inserts a minimal users row (the accounts tables belong to
// auth; this writes only the required columns).
func CreateUser(t testing.TB, d *sql.DB, id, name string, allLibraries bool) {
	t.Helper()
	all := 0
	if allLibraries {
		all = 1
	}
	err := db.Tx(context.Background(), d, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO users (id, display_name, all_libraries, created_at, updated_at) VALUES (?, ?, ?, 0, 0)`, id, name, all)
		return err
	})
	if err != nil {
		t.Fatalf("create user: %v", err)
	}
}

// Grant gives a user access to a library.
func Grant(t testing.TB, d *sql.DB, userID, libraryID string) access.Share {
	sh, e := access.New(d, nil, nil).Share(context.Background(), access.Actor{UserID: accesstest.OwnerID}, access.ShareInput{Kind: access.KindLibrary, ResourceID: libraryID, GranteeID: userID, Action: access.Download})
	if e != nil {
		t.Fatal(e)
	}
	t.Helper()
	err := db.Tx(context.Background(), d, func(tx *sql.Tx) error {
		_, err := tx.Exec(`INSERT INTO user_library_access (user_id, library_id) VALUES (?, ?)`, userID, libraryID)
		return err
	})
	if err != nil {
		t.Fatalf("grant: %v", err)
	}
	return sh
}

func ip(n int) *int { return &n }

func i64(n int64) *int64 { return &n }

// Seed builds the fixture library.
func Seed(t testing.TB) *Fixture {
	t.Helper()
	ctx := context.Background()
	d, s, clock := Open(t)
	f := &Fixture{Access: access.New(d, accesstest.Keys{}, clock.Now), DB: d, Store: s, Clock: clock, AdminID: accesstest.OwnerID, AliceID: "u-alice", BobID: "u-bob"}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	var err error
	f.Films, err = CreateLibrary(ctx, s, "Films", library.KindMovies, []library.Folder{{Root: "films", Path: "."}})
	must(err)
	f.TV, err = CreateLibrary(ctx, s, "TV", library.KindShows, []library.Folder{{Root: "tv", Path: "shows"}})
	must(err)
	f.Tube, err = CreateLibrary(ctx, s, "Tube", library.KindYouTube, []library.Folder{{Root: "tv", Path: "youtube"}})
	must(err)

	if err := db.Tx(ctx, d, func(tx *sql.Tx) error {
		_, err := tx.Exec("UPDATE users SET all_libraries=1 WHERE id=?", f.AdminID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	CreateUser(t, d, f.AliceID, "Alice", false)
	CreateUser(t, d, f.BobID, "Bob", false)
	f.FilmsShare = Grant(t, d, f.AliceID, f.Films.ID)
	Grant(t, d, f.AliceID, f.TV.ID)

	// One file per call keeps file ids, items and attachments together.
	addFile := func(w *library.Writer, lib library.Library, rel string, dur int64) string {
		t.Helper()
		id, err := w.UpsertMediaFile(ctx, library.MediaFileInput{
			LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: rel, FileKey: "key:" + rel, Size: 1000, Mtime: 1,
		})
		must(err)
		probe := fmt.Sprintf(`{"container":"mkv","duration_ms":%d}`, dur)
		must(w.SetProbeResult(ctx, id, library.ProbeData{Container: "mkv", DurationMs: i64(dur), BitRate: i64(8_000_000), Probe: []byte(probe)}))
		return id
	}

	must(s.Write(ctx, func(w *library.Writer) error {
		rating := 8.7
		id, _, err := w.UpsertItem(ctx, library.ItemInput{
			LibraryID: f.Films.ID, Kind: library.ItemMovie, ScanKey: "The Matrix (1999)", Title: "The Matrix",
			Overview: "A hacker learns the truth.", Tagline: "Free your mind", Year: ip(1999), Premiered: "1999-03-31",
			CommunityRating: &rating, OfficialRating: "R", ExternalIDs: map[string]string{"imdb": "tt0133093"},
		})
		if err != nil {
			return err
		}
		f.MatrixID = id
		people, err := w.SetItemPeople(ctx, id, []library.CreditInput{
			{Name: "Keanu Reeves", Role: "actor", Character: "Neo", Position: 0},
			{Name: "Carrie-Anne Moss", Role: "actor", Character: "Trinity", Position: 1},
			{Name: "Lana Wachowski", Role: "director"},
		})
		if err != nil {
			return err
		}
		f.KeanuID = people[0]
		if err := w.SetItemGenres(ctx, id, []string{"Action", "Science Fiction"}); err != nil {
			return err
		}
		if err := w.SetItemStudios(ctx, id, []string{"Warner Bros."}); err != nil {
			return err
		}
		a := addFile(w, f.Films, "The Matrix (1999)/The Matrix (1999).mkv", 8_160_000)
		b := addFile(w, f.Films, "The Matrix (1999)/The Matrix (1999) - 4K.mkv", 8_170_000)
		f.MatrixFileIDs = []string{a, b}
		if err := w.AttachMediaFile(ctx, a, id, "", 0); err != nil {
			return err
		}
		if err := w.AttachMediaFile(ctx, b, id, "4K", 0); err != nil {
			return err
		}
		if err := w.SetSubtitles(ctx, a, []library.SubtitleInput{{RelPath: "The Matrix (1999)/The Matrix (1999).en.srt", Format: "srt", Language: "en"}}); err != nil {
			return err
		}
		if f.MatrixPosterID, err = w.UpsertItemArtwork(ctx, id, "poster", library.ArtworkInput{Source: "local:poster.jpg", ETag: "abc", Width: 1000, Height: 1500}); err != nil {
			return err
		}
		if f.KeanuPhotoID, err = w.UpsertPersonArtwork(ctx, f.KeanuID, library.ArtworkInput{Source: "local:.actors/Keanu.jpg", ETag: "def", Width: 400, Height: 600}); err != nil {
			return err
		}

		for _, m := range []struct {
			key, title string
			year       int
			dst        *string
		}{{"Alien (1979)", "Alien", 1979, &f.AlienID}, {"Blade Runner (1982)", "Blade Runner", 1982, &f.BladeRunnerID}} {
			id, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: f.Films.ID, Kind: library.ItemMovie, ScanKey: m.key, Title: m.title, Year: ip(m.year)})
			if err != nil {
				return err
			}
			*m.dst = id
			if err := w.AttachMediaFile(ctx, addFile(w, f.Films, m.key+"/"+m.key+".mkv", 7_000_000), id, "", 0); err != nil {
				return err
			}
			if err := w.SetItemGenres(ctx, id, []string{"science fiction"}); err != nil { // same genre, other case
				return err
			}
		}
		return w.RecomputeLibrary(ctx, f.Films.ID)
	}))

	must(s.Write(ctx, func(w *library.Writer) error {
		series, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: f.TV.ID, Kind: library.ItemSeries, ScanKey: "Breaking Bad", Title: "Breaking Bad", Year: ip(2008)})
		if err != nil {
			return err
		}
		f.SeriesID = series
		for _, sn := range []int{1, 2} {
			eps := map[int]int{1: 3, 2: 2}[sn]
			sid, _, err := w.UpsertItem(ctx, library.ItemInput{
				LibraryID: f.TV.ID, Kind: library.ItemSeason, ScanKey: fmt.Sprintf("Breaking Bad/Season %d", sn),
				ParentID: series, SeriesID: series, Title: fmt.Sprintf("Season %d", sn), IndexNumber: ip(sn), SeasonNumber: ip(sn),
			})
			if err != nil {
				return err
			}
			f.SeasonIDs = append(f.SeasonIDs, sid)
			for e := 1; e <= eps; e++ {
				key := fmt.Sprintf("Breaking Bad/Season %d/S%02dE%02d", sn, sn, e)
				eid, _, err := w.UpsertItem(ctx, library.ItemInput{
					LibraryID: f.TV.ID, Kind: library.ItemEpisode, ScanKey: key, ParentID: sid, SeriesID: series,
					Title: fmt.Sprintf("Episode %d.%d", sn, e), SeasonNumber: ip(sn), IndexNumber: ip(e),
				})
				if err != nil {
					return err
				}
				f.EpisodeIDs = append(f.EpisodeIDs, eid)
				if err := w.AttachMediaFile(ctx, addFile(w, f.TV, key+".mkv", 2_700_000), eid, "", 0); err != nil {
					return err
				}
			}
		}
		return w.RecomputeLibrary(ctx, f.TV.ID)
	}))

	must(s.Write(ctx, func(w *library.Writer) error {
		ch, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: f.Tube.ID, Kind: library.ItemChannel, ScanKey: "Tech Channel", Title: "Tech Channel"})
		if err != nil {
			return err
		}
		f.ChannelID = ch
		for i, date := range []string{"2024-01-01", "2024-02-01"} {
			key := fmt.Sprintf("Tech Channel/video%d", i+1)
			vid, _, err := w.UpsertItem(ctx, library.ItemInput{
				LibraryID: f.Tube.ID, Kind: library.ItemVideo, ScanKey: key, ParentID: ch,
				Title: fmt.Sprintf("Video %d", i+1), Premiered: date,
			})
			if err != nil {
				return err
			}
			f.VideoIDs = append(f.VideoIDs, vid)
			if err := w.AttachMediaFile(ctx, addFile(w, f.Tube, key+".mp4", 600_000), vid, "", 0); err != nil {
				return err
			}
		}
		return w.RecomputeLibrary(ctx, f.Tube.ID)
	}))
	CatchUpSearch(t, s)
	return f
}

func Set(s *access.Service, id string) access.Set {
	a, err := s.For(context.Background(), id, 0)
	if err != nil {
		panic(err)
	}
	return a
}
func For(d *sql.DB, id string) access.Set { return Set(access.New(d, nil, nil), id) }

// All builds a snapshot for store tests that exercise user data across every library.
func All(d *sql.DB, id string) access.Set {
	rows, err := d.Query("SELECT id FROM libraries ORDER BY id")
	if err != nil {
		panic(err)
	}
	defer rows.Close()
	var sc access.Scope
	for rows.Next() {
		var l string
		if err := rows.Scan(&l); err != nil {
			panic(err)
		}
		sc.Libraries = append(sc.Libraries, l)
	}
	if err := rows.Err(); err != nil {
		panic(err)
	}
	return access.Set{UserID: id, View: sc, Download: sc}
}
