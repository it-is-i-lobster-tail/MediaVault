package library_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/db"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

// tableDump renders every table (FTS shadow tables included) as text.
func tableDump(t *testing.T, d *sql.DB) map[string]string {
	t.Helper()
	list := `SELECT name FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name <> 'search_index'`
	if db.DialectOf(d) == db.Postgres {
		list = `SELECT table_name FROM information_schema.tables WHERE table_schema = current_schema() AND table_name <> 'search_index'`
	}
	rows, err := d.Query(list)
	xMust(t, err)
	var names []string
	for rows.Next() {
		var n string
		xMust(t, rows.Scan(&n))
		names = append(names, n)
	}
	rows.Close()
	out := map[string]string{}
	for _, n := range names {
		r, err := d.Query(`SELECT * FROM "` + n + `" ORDER BY 1`)
		xMust(t, err)
		cols, _ := r.Columns()
		var b strings.Builder
		for r.Next() {
			vals := make([]any, len(cols))
			ptrs := make([]any, len(cols))
			for i := range vals {
				ptrs[i] = &vals[i]
			}
			xMust(t, r.Scan(ptrs...))
			fmt.Fprintf(&b, "%v\n", vals)
		}
		r.Close()
		out[n] = b.String()
	}
	return out
}

// TestUnchangedRescanWritesNothing applies the same scan result twice, the
// way the scanner does, and requires the second pass to change no row of any
// table and to report zero Writer changes.
func TestUnchangedRescanWritesNothing(t *testing.T) {
	ctx := context.Background()
	d, s, _ := librarytest.Open(t)
	movies, err := s.CreateLibrary(ctx, "Films", library.KindMovies, []library.Folder{{Root: "f", Path: "."}})
	xMust(t, err)
	shows, err := s.CreateLibrary(ctx, "TV", library.KindShows, []library.Folder{{Root: "t", Path: "."}})
	xMust(t, err)

	apply := func(first bool) int64 {
		var changes int64
		xMust(t, s.Write(ctx, func(w *library.Writer) error {
			file := func(lib library.Library, rel, item, version string, part int, subs []library.SubtitleInput) error {
				id, err := w.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: rel, FileKey: "k:" + rel, Size: 10, Mtime: 1})
				if err != nil {
					return err
				}
				if first { // the scanner probes only new or changed files
					if err := w.SetProbeResult(ctx, id, library.ProbeData{Container: "mkv", DurationMs: xI64(1000), Probe: []byte(`{"container":"mkv"}`)}); err != nil {
						return err
					}
				}
				if err := w.AttachMediaFile(ctx, id, item, version, part); err != nil {
					return err
				}
				return w.SetSubtitles(ctx, id, subs)
			}
			movie, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: movies.ID, Kind: library.ItemMovie, ScanKey: "heat", Title: "Heat",
				Year: xInt(1995), CommunityRating: xF64(8.3), Overview: "LA.", ExternalIDs: map[string]string{"tmdb": "949", "imdb": "tt0113277"}})
			if err != nil {
				return err
			}
			if err := file(movies, "Heat.mkv", movie, "", 0, []library.SubtitleInput{{RelPath: "Heat.en.srt", Format: "srt", Language: "en"}, {RelPath: "Heat.de.srt", Format: "srt", Language: "de", Forced: true}}); err != nil {
				return err
			}
			if err := file(movies, "Heat - 4K.mkv", movie, "4K", 0, nil); err != nil {
				return err
			}
			extra, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: movies.ID, Kind: library.ItemExtra, ScanKey: "heat/x:trailer", ParentID: movie, Title: "Trailer", ExtraKind: "trailer"})
			if err != nil {
				return err
			}
			if err := file(movies, "Heat-trailer.mkv", extra, "", 0, nil); err != nil {
				return err
			}
			pids, err := w.SetItemPeople(ctx, movie, []library.CreditInput{{Name: "Al Pacino", Role: "actor", Character: "Vincent"}, {Name: "Michael Mann", Role: "director"}, {Name: "al pacino", Role: "actor", Character: "Vincent", Position: 3}})
			if err != nil {
				return err
			}
			if err := w.SetItemGenres(ctx, movie, []string{"Crime", "Drama", "crime"}); err != nil {
				return err
			}
			if err := w.SetItemStudios(ctx, movie, []string{"Warner"}); err != nil {
				return err
			}
			if _, err := w.UpsertItemArtwork(ctx, movie, "poster", library.ArtworkInput{Source: "local:poster.jpg", ETag: "e1", Width: 1000, Height: 1500}); err != nil {
				return err
			}
			if _, err := w.UpsertPersonArtwork(ctx, pids[0], library.ArtworkInput{Source: "embedded", ETag: "p1", Width: 10, Height: 10}); err != nil {
				return err
			}

			series, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: shows.ID, Kind: library.ItemSeries, ScanKey: "s:show", Title: "Show", Premiered: "2010-01-01"})
			if err != nil {
				return err
			}
			if err := w.SetItemGenres(ctx, series, []string{"Épopée"}); err != nil {
				return err
			}
			season, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: shows.ID, Kind: library.ItemSeason, ScanKey: "s:show/season:1", ParentID: series, SeriesID: series, Title: "Season 1", IndexNumber: xInt(1)})
			if err != nil {
				return err
			}
			for e := 1; e <= 2; e++ {
				ep, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: shows.ID, Kind: library.ItemEpisode, ScanKey: fmt.Sprintf("s:show/e%d", e), ParentID: season, SeriesID: series,
					Title: fmt.Sprintf("Episode %d", e), SeasonNumber: xInt(1), IndexNumber: xInt(e)})
				if err != nil {
					return err
				}
				if err := file(shows, fmt.Sprintf("Show S01E0%d.mkv", e), ep, "", 0, nil); err != nil {
					return err
				}
				if _, err := w.SetItemPeople(ctx, ep, []library.CreditInput{{Name: "Élodie Guest", Role: "guest"}}); err != nil {
					return err
				}
				if _, err := w.UpsertItemArtwork(ctx, ep, "thumb", library.ArtworkInput{Source: "frame", ETag: fmt.Sprint("t", e), Width: 320, Height: 180}); err != nil {
					return err
				}
			}
			for _, lib := range []library.Library{movies, shows} {
				if _, err := w.MarkFilesMissing(ctx, nil); err != nil {
					return err
				}
				if _, err := w.DeleteFilesMissingBefore(ctx, lib.ID, 0); err != nil {
					return err
				}
				if _, err := w.PruneItems(ctx, lib.ID); err != nil {
					return err
				}
				if err := w.RecomputeLibrary(ctx, lib.ID); err != nil {
					return err
				}
			}
			changes = w.Changes()
			return nil
		}))
		return changes
	}

	if n := apply(true); n == 0 {
		t.Fatalf("first pass reported no changes")
	}
	checkSearchIndex(t, d)
	before := tableDump(t, d)
	if n := apply(false); n != 0 {
		t.Errorf("unchanged rescan reported %d changes", n)
	}
	after := tableDump(t, d)
	for table, rows := range before {
		if after[table] != rows {
			t.Errorf("unchanged rescan rewrote table %s:\n before %s\n after  %s", table, rows, after[table])
		}
	}
	checkSearchIndex(t, d)
}
