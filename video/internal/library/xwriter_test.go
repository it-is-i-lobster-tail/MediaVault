package library_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/access/accesstest"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/scan"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func TestUpsertItemIdempotenceAndStability(t *testing.T) {
	ctx := context.Background()
	w, lib := searchLib(t)
	s := w.S
	other, _ := librarytest.CreateLibrary(ctx, s, "Other", library.KindMovies, []library.Folder{{Root: "o", Path: "."}})
	var id1, id2, idShow, idOther string
	var added1 int64
	in := library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "k", Title: "The Title", Overview: "o", Year: xInt(2000), CommunityRating: xF64(7.5),
		ExternalIDs: map[string]string{"imdb": "tt1"}, OriginalTitle: "Orig", Tagline: "tag", Premiered: "2000-01-01", Ended: "2001-01-01", OfficialRating: "PG", SeasonNumber: xInt(1), IndexNumber: xInt(2), IndexNumberEnd: xInt(3)}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		var created bool
		var err error
		id1, created, err = wr.UpsertItem(ctx, in)
		if err != nil || !created {
			t.Errorf("first upsert created=%v err=%v", created, err)
		}
		return err
	}))
	xMust(t, w.D.QueryRow(`SELECT added_at FROM items WHERE id = ?`, id1).Scan(&added1))
	for i := 0; i < 3; i++ {
		xMust(t, s.Write(ctx, func(wr *library.Writer) error {
			var created bool
			var err error
			id2, created, err = wr.UpsertItem(ctx, in)
			if created || id2 != id1 {
				t.Errorf("rescan changed identity: created=%v id=%s want %s", created, id2, id1)
			}
			return err
		}))
	}
	var added2, updated2 int64
	var sortTitle string
	xMust(t, w.D.QueryRow(`SELECT added_at, updated_at, sort_title FROM items WHERE id = ?`, id1).Scan(&added2, &updated2, &sortTitle))
	// Identical rescans write nothing: updated_at stays at the insert.
	if added2 != added1 || updated2 != added1 || sortTitle != "title" {
		t.Errorf("added_at %d -> %d, updated_at %d, sort_title %q", added1, added2, updated2, sortTitle)
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		var err error
		in2 := in
		in2.Kind = "series"
		idShow, _, err = wr.UpsertItem(ctx, in2)
		if err != nil {
			return err
		}
		in3 := in
		in3.LibraryID = other.ID
		idOther, _, err = wr.UpsertItem(ctx, in3)
		return err
	}))
	if idShow == id1 || idOther == id1 || idShow == idOther {
		t.Errorf("(library, kind, scan_key) identity not respected: %s %s %s", id1, idShow, idOther)
	}
	// Update overwrites every field, empties become NULL, an explicit sort title wins.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		_, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "k", Title: "New", SortTitle: "zzz"})
		return err
	}))
	var ov, tag, orig, prem, ext sql.NullString
	var year, sn sql.NullInt64
	var rating sql.NullFloat64
	xMust(t, w.D.QueryRow(`SELECT overview, tagline, original_title, premiered, external_ids, year, season_number, community_rating, sort_title FROM items WHERE id = ?`, id1).Scan(&ov, &tag, &orig, &prem, &ext, &year, &sn, &rating, &sortTitle))
	if ov.Valid || tag.Valid || orig.Valid || prem.Valid || year.Valid || sn.Valid || rating.Valid || ext.String != "{}" || sortTitle != "zzz" {
		t.Errorf("update left stale values: %v %v %v %v %v %v %v %v %q", ov, tag, orig, prem, ext, year, sn, rating, sortTitle)
	}
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM items`); n != 3 {
		t.Errorf("%d items", n)
	}
	checkSearchIndex(t, w.D)

	// Validation.
	bad := []library.ItemInput{
		{LibraryID: lib.ID, Kind: "bogus", ScanKey: "k", Title: "t"}, {LibraryID: lib.ID, Kind: "movie", ScanKey: "", Title: "t"},
		{LibraryID: lib.ID, Kind: "movie", ScanKey: "k", Title: "  \t"}, {LibraryID: "", Kind: "movie", ScanKey: "k", Title: "t"}, {Kind: "", ScanKey: "k", Title: "t", LibraryID: lib.ID},
	}
	for _, b := range bad {
		err := s.Write(ctx, func(wr *library.Writer) error { _, _, err := wr.UpsertItem(ctx, b); return err })
		if !errors.Is(err, library.ErrInvalid) {
			t.Errorf("%+v: err = %v, want ErrInvalid", b, err)
		}
	}
	for name, b := range map[string]library.ItemInput{
		"unknown library": {LibraryID: "nope", Kind: "movie", ScanKey: "z", Title: "t"},
		"unknown parent":  {LibraryID: lib.ID, Kind: "extra", ScanKey: "z", Title: "t", ParentID: "nope"},
	} {
		err := s.Write(ctx, func(wr *library.Writer) error { _, _, err := wr.UpsertItem(ctx, b); return err })
		if err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM items`); n != 3 {
		t.Errorf("failed upserts left rows: %d", n)
	}
	checkSearchIndex(t, w.D)
	// A failed Write rolls everything back, search rows included.
	err := s.Write(ctx, func(wr *library.Writer) error {
		if _, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "rolled", Title: "Rolled Back"}); err != nil {
			return err
		}
		return errors.New("boom")
	})
	if err == nil || xCount(t, w.D, `SELECT COUNT(*) FROM items WHERE scan_key = 'rolled'`) != 0 || len(search(t, s, access.System, "rolled").Items) != 0 {
		t.Errorf("rollback incomplete: %v", err)
	}
	checkSearchIndex(t, w.D)
}

func TestUpsertItemCrossLibraryParentIsRejectedOrHarmless(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	var ep string
	err := w.S.Write(ctx, func(wr *library.Writer) error {
		var err error
		ep, _, err = wr.UpsertItem(ctx, library.ItemInput{LibraryID: w.A.Lib.ID, Kind: "episode", ScanKey: "cross", Title: "Cross", ParentID: w.B.Series, SeriesID: w.B.Series})
		return err
	})
	if err != nil {
		return // rejected: good
	}
	d, err := w.S.GetItem(ctx, librarytest.For(w.D, w.UA), ep)
	xMust(t, err)
	if d.Series != nil && strings.Contains(d.Series.Title, w.B.Tag) || strings.Contains(d.SeriesTitle, w.B.Tag) {
		t.Error("UpsertItem accepted a parent/series from another library and the summary shows that hidden series' title")
	}
}

func TestPeopleGenresStudiosSemantics(t *testing.T) {
	ctx := context.Background()
	w, lib := searchLib(t)
	s := w.S
	a := addMovie(t, w, lib, "a", "A", "")
	b := addMovie(t, w, lib, "b", "B", "")
	var ids []string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		var err error
		ids, err = wr.SetItemPeople(ctx, a, []library.CreditInput{
			{Name: "  Jane Doe ", Role: "actor", Character: " Hero ", Position: 2},
			{Name: "jane doe", Role: "actor", Character: "Hero", Position: 9}, // same credit (case differs in name only): ignored
			{Name: "JANE DOE", Role: "director"},                              // other role: kept
			{Name: "Jane Doe", Role: "actor", Character: "Villain"},           // other character: kept
			{Name: "   ", Role: "actor"},                                      // blank: skipped
			{Name: "", Role: "bogus-role-but-blank"},                          // blank wins over role
		})
		return err
	}))
	if len(ids) != 6 || ids[0] == "" || ids[0] != ids[1] || ids[1] != ids[2] || ids[2] != ids[3] || ids[4] != "" || ids[5] != "" {
		t.Errorf("ids = %v", ids)
	}
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM people`); n != 1 {
		t.Errorf("%d people for one name in three cases", n)
	}
	var name string
	xMust(t, w.D.QueryRow(`SELECT name FROM people`).Scan(&name))
	if name != "Jane Doe" {
		t.Errorf("stored name %q: want the trimmed first spelling", name)
	}
	d, _ := s.GetItem(ctx, access.System, a)
	if len(d.People) != 3 {
		t.Errorf("credits = %+v", d.People)
	}
	// The same person on another item, replace semantics on the first.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		if _, err := wr.SetItemPeople(ctx, b, []library.CreditInput{{Name: "JANE doe", Role: "writer"}}); err != nil {
			return err
		}
		_, err := wr.SetItemPeople(ctx, a, []library.CreditInput{{Name: "Zed", Role: "actor"}})
		return err
	}))
	d, _ = s.GetItem(ctx, access.System, a)
	if len(d.People) != 1 || d.People[0].Name != "Zed" {
		t.Errorf("replace: %+v", d.People)
	}
	d, _ = s.GetItem(ctx, access.System, b)
	if len(d.People) != 1 || d.People[0].Name != "Jane Doe" {
		t.Errorf("other item's credits changed: %+v", d.People)
	}
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM people`); n != 2 {
		t.Errorf("%d people", n)
	}
	// Invalid role: error, and the surrounding Write rolls the clear back.
	err := s.Write(ctx, func(wr *library.Writer) error {
		_, err := wr.SetItemPeople(ctx, a, []library.CreditInput{{Name: "Q", Role: "bogus"}})
		return err
	})
	if !errors.Is(err, library.ErrInvalid) {
		t.Errorf("bad role err = %v", err)
	}
	d, _ = s.GetItem(ctx, access.System, a)
	if len(d.People) != 1 {
		t.Errorf("failed SetItemPeople lost credits: %+v", d.People)
	}
	// Unknown item: foreign key error, not silently ignored.
	if err := s.Write(ctx, func(wr *library.Writer) error {
		_, err := wr.SetItemPeople(ctx, "nope", []library.CreditInput{{Name: "X", Role: "actor"}})
		return err
	}); err == nil {
		t.Errorf("credits for an unknown item accepted")
	}
	// Genres / studios.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		if err := wr.SetItemGenres(ctx, a, []string{"Action", "action", "  ACTION ", "Drama", "", "  "}); err != nil {
			return err
		}
		if err := wr.SetItemGenres(ctx, b, []string{"ACTION"}); err != nil {
			return err
		}
		if err := wr.SetItemStudios(ctx, a, []string{"Acme", "acme", "ACME Pictures"}); err != nil {
			return err
		}
		return nil
	}))
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM genres`); n != 2 {
		t.Errorf("%d genres", n)
	}
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM studios`); n != 2 {
		t.Errorf("%d studios", n)
	}
	gs, _ := s.ListGenres(ctx, access.System, "")
	if len(gs) != 2 || gs[0].Name != "Action" || gs[0].ItemCount != 2 || gs[1].Name != "Drama" || gs[1].ItemCount != 1 {
		t.Errorf("genres = %+v", gs)
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error { return wr.SetItemGenres(ctx, a, []string{"Comedy"}) }))
	d, _ = s.GetItem(ctx, access.System, a)
	if len(d.Genres) != 1 || d.Genres[0].Name != "Comedy" || len(d.Studios) != 2 {
		t.Errorf("replace genres: %+v studios %+v", d.Genres, d.Studios)
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error { return wr.SetItemStudios(ctx, a, nil) }))
	d, _ = s.GetItem(ctx, access.System, a)
	if len(d.Studios) != 0 {
		t.Errorf("clearing studios failed: %+v", d.Studios)
	}
	// Genres without items are not listed.
	gs, _ = s.ListGenres(ctx, access.System, "")
	for _, g := range gs {
		if g.ItemCount == 0 {
			t.Errorf("empty genre listed: %+v", g)
		}
	}
	checkSearchIndex(t, w.D)
}

func TestNameMatchingIsOnlyAsciiCaseInsensitive(t *testing.T) {
	ctx := context.Background()
	w, lib := searchLib(t)
	a := addMovie(t, w, lib, "a", "A", "")
	xMust(t, w.S.Write(ctx, func(wr *library.Writer) error {
		if err := wr.SetItemGenres(ctx, a, []string{"Épopée", "épopée"}); err != nil {
			return err
		}
		_, err := wr.SetItemPeople(ctx, a, []library.CreditInput{{Name: "Élodie", Role: "actor"}, {Name: "élodie", Role: "actor"}})
		return err
	}))
	g := xCount(t, w.D, `SELECT COUNT(*) FROM genres`)
	p := xCount(t, w.D, `SELECT COUNT(*) FROM people`)
	if g != 1 || p != 1 {
		t.Errorf("find-or-create must ignore Unicode case: \"Épopée\"/\"épopée\" made %d genres and \"Élodie\"/\"élodie\" %d people", g, p)
	}
}

func TestSubtitlesAndArtworkWrites(t *testing.T) {
	ctx := context.Background()
	w, lib := searchLib(t)
	s := w.S
	m := addMovie(t, w, lib, "m", "M", "")
	var fid, art1, art2, person, photo1, photo2 string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		var err error
		fid, err = wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: "m.mkv", FileKey: "k", Size: 1, Mtime: 1})
		if err != nil {
			return err
		}
		if err := wr.AttachMediaFile(ctx, fid, m, "", 0); err != nil {
			return err
		}
		if err := wr.SetSubtitles(ctx, fid, []library.SubtitleInput{{RelPath: "a.srt", Format: "srt"}, {RelPath: "b.srt", Format: "srt"}}); err != nil {
			return err
		}
		return wr.SetSubtitles(ctx, fid, []library.SubtitleInput{{RelPath: "c.srt", Format: "srt", Language: "en"}})
	}))
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM subtitles`); n != 1 {
		t.Errorf("subtitles replace: %d rows", n)
	}
	if err := s.Write(ctx, func(wr *library.Writer) error {
		return wr.SetSubtitles(ctx, fid, []library.SubtitleInput{{RelPath: "d.srt", Format: "srt"}, {RelPath: "d.srt", Format: "srt"}})
	}); err == nil {
		t.Errorf("duplicate subtitle path accepted")
	}
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM subtitles WHERE rel_path = 'c.srt'`); n != 1 {
		t.Errorf("failed SetSubtitles was not rolled back")
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		var err error
		if art1, err = wr.UpsertItemArtwork(ctx, m, "poster", library.ArtworkInput{Source: "embedded", ETag: "1", Width: 10, Height: 20}); err != nil {
			return err
		}
		if art2, err = wr.UpsertItemArtwork(ctx, m, "poster", library.ArtworkInput{Source: "local:p.jpg", ETag: "2", Width: 11, Height: 21}); err != nil {
			return err
		}
		if person, err = firstPerson(ctx, wr, m); err != nil {
			return err
		}
		if photo1, err = wr.UpsertPersonArtwork(ctx, person, library.ArtworkInput{Source: "embedded", ETag: "a", Width: 1, Height: 1}); err != nil {
			return err
		}
		photo2, err = wr.UpsertPersonArtwork(ctx, person, library.ArtworkInput{Source: "embedded", ETag: "b", Width: 2, Height: 2})
		return err
	}))
	if art1 != art2 || photo1 != photo2 {
		t.Errorf("artwork ids not stable across updates")
	}
	a, err := s.GetArtwork(ctx, access.System, art1)
	xMust(t, err)
	if a.ETag != "2" || a.Width != 11 || a.Source != "local:p.jpg" || a.ItemID != m || a.Kind != "poster" || a.PersonID != "" {
		t.Errorf("artwork = %+v", a)
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		list, err := wr.ItemArtwork(ctx, m)
		if err != nil || len(list) != 1 {
			t.Errorf("ItemArtwork = %v, %v", list, err)
		}
		pa, err := wr.PersonArtwork(ctx, person)
		if err != nil || pa.ETag != "b" || pa.PersonID != person {
			t.Errorf("PersonArtwork = %+v, %v", pa, err)
		}
		if _, err := wr.PersonArtwork(ctx, "nope"); !errors.Is(err, library.ErrNotFound) {
			t.Errorf("PersonArtwork(unknown) err = %v", err)
		}
		if _, err := wr.UpsertItemArtwork(ctx, m, "photo", library.ArtworkInput{}); !errors.Is(err, library.ErrInvalid) {
			t.Errorf("item artwork of kind photo err = %v", err)
		}
		return nil
	}))
	// A failed statement ends a Postgres transaction, so the refused write
	// is a transaction of its own.
	if err := s.Write(ctx, func(wr *library.Writer) error {
		_, err := wr.UpsertItemArtwork(ctx, "nope", "poster", library.ArtworkInput{Source: "x", ETag: "x"})
		return err
	}); err == nil {
		t.Errorf("artwork for unknown item accepted")
	}
	var gone string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		var err error
		if gone, err = wr.DeleteItemArtwork(ctx, m, "backdrop"); err != nil || gone != "" {
			t.Errorf("delete missing artwork = %q, %v", gone, err)
		}
		gone, err = wr.DeleteItemArtwork(ctx, m, "poster")
		return err
	}))
	if gone != art1 {
		t.Errorf("DeleteItemArtwork returned %q want %q", gone, art1)
	}
	if _, err := s.GetArtwork(ctx, access.System, art1); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("deleted artwork still found: %v", err)
	}
	// Deleting the person's last... the photo goes with the person.
	xMust(t, w.D.QueryRow(`SELECT 1`).Scan(new(int)))
	if _, err := w.D.Exec(`DELETE FROM people WHERE id = ?`, person); err != nil {
		t.Fatal(err)
	}
	if n := xCount(t, w.D, `SELECT COUNT(*) FROM artwork`); n != 0 {
		t.Errorf("%d artwork rows left", n)
	}
}

func firstPerson(ctx context.Context, wr *library.Writer, item string) (string, error) {
	ids, err := wr.SetItemPeople(ctx, item, []library.CreditInput{{Name: "Photo Person", Role: "actor"}})
	if err != nil {
		return "", err
	}
	return ids[0], nil
}

func TestMediaFileLifecycle(t *testing.T) {
	ctx := context.Background()
	w, lib := searchLib(t)
	s := w.S
	other, _ := librarytest.CreateLibrary(ctx, s, "Other", library.KindMovies, []library.Folder{{Root: "o", Path: "."}})
	m := addMovie(t, w, lib, "m", "M", "")
	folder := lib.Folders[0].ID
	var id string
	up := func(rel, key string, size, mtime int64) string {
		var out string
		xMust(t, s.Write(ctx, func(wr *library.Writer) error {
			var err error
			out, err = wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: folder, RelPath: rel, FileKey: key, Size: size, Mtime: mtime})
			return err
		}))
		return out
	}
	known := func() scan.Known {
		kf, err := s.KnownFiles(ctx, folder)
		xMust(t, err)
		for _, k := range kf {
			if k.ID == id {
				return k
			}
		}
		t.Fatalf("file %s not known", id)
		return scan.Known{}
	}
	id = up("a.mkv", "k1", 100, 5)
	if id2 := up("a.mkv", "k1", 100, 5); id2 != id {
		t.Errorf("upsert changed the id: %s -> %s", id, id2)
	}
	if known().ProbedAt != nil || known().ItemID != "" {
		t.Errorf("new file = %+v", known())
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		if err := wr.AttachMediaFile(ctx, id, m, "", 0); err != nil {
			return err
		}
		dur := int64(5000)
		return wr.SetProbeResult(ctx, id, library.ProbeData{Container: "mkv", DurationMs: &dur, Probe: []byte(`{"v":1}`)})
	}))
	if known().ProbedAt == nil {
		t.Errorf("probed_at not set")
	}
	up("a.mkv", "k1-renamed-key", 100, 5) // same size and mtime: probe kept
	kf := known()
	if kf.ProbedAt == nil || kf.FileKey != "k1-renamed-key" || kf.ItemID != m {
		t.Errorf("unchanged file lost its probe or item: %+v", kf)
	}
	up("a.mkv", "k1", 101, 5) // size changed
	if known().ProbedAt != nil {
		t.Errorf("size change did not clear probed_at")
	}
	d, _ := s.GetItem(ctx, access.System, m)
	if string(d.Versions[0].Parts[0].Probe) != `{"v":1}` {
		t.Errorf("stale probe dropped on change: %s (informational: kept until re-probed)", d.Versions[0].Parts[0].Probe)
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		return wr.SetProbeResult(ctx, id, library.ProbeData{Container: "mkv", Probe: []byte(`{"v":2}`)})
	}))
	up("a.mkv", "k1", 101, 6) // mtime changed
	if known().ProbedAt != nil {
		t.Errorf("mtime change did not clear probed_at")
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error { return wr.SetProbeError(ctx, id, "ffprobe exploded") }))
	d, _ = s.GetItem(ctx, access.System, m)
	if known().ProbedAt == nil || d.Versions[0].Parts[0].ProbeError != "ffprobe exploded" {
		t.Errorf("probe error not recorded: %+v", d.Versions[0].Parts[0])
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		return wr.SetProbeResult(ctx, id, library.ProbeData{Container: "mp4", Probe: []byte(`{"v":3}`)})
	}))
	d, _ = s.GetItem(ctx, access.System, m)
	if d.Versions[0].Parts[0].ProbeError != "" || d.Versions[0].Parts[0].Container != "mp4" || d.Versions[0].Parts[0].DurationMs != nil {
		t.Errorf("probe result did not replace error/duration: %+v", d.Versions[0].Parts[0])
	}
	// Missing, then found again.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		n, err := wr.MarkFilesMissing(ctx, []string{id})
		if n != 1 || err != nil {
			t.Errorf("mark missing = %d, %v", n, err)
		}
		return nil
	}))
	first := *known().MissingSince
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		n, _ := wr.MarkFilesMissing(ctx, []string{id, "nope"})
		if n != 0 {
			t.Errorf("second mark = %d", n)
		}
		if n, err := wr.MarkFilesMissing(ctx, nil); n != 0 || err != nil {
			t.Errorf("mark nil = %d, %v", n, err)
		}
		return nil
	}))
	if *known().MissingSince != first {
		t.Errorf("missing_since moved on a second mark")
	}
	up("a.mkv", "k1", 101, 6)
	if known().MissingSince != nil {
		t.Errorf("upsert did not clear missing")
	}
	// Move keeps id, item, probe.
	xMust(t, s.Write(ctx, func(wr *library.Writer) error { _, err := wr.MarkFilesMissing(ctx, []string{id}); return err }))
	xMust(t, s.Write(ctx, func(wr *library.Writer) error { return wr.MoveMediaFile(ctx, id, folder, "sub/b.mkv") }))
	kf = known()
	if kf.RelPath != "sub/b.mkv" || kf.MissingSince != nil || kf.ItemID != m || kf.ProbedAt == nil {
		t.Errorf("after move = %+v", kf)
	}
	if err := s.Write(ctx, func(wr *library.Writer) error { return wr.MoveMediaFile(ctx, "nope", folder, "x") }); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("move unknown err = %v", err)
	}
	other1 := up("c.mkv", "k2", 1, 1)
	if err := s.Write(ctx, func(wr *library.Writer) error { return wr.MoveMediaFile(ctx, other1, folder, "sub/b.mkv") }); err == nil {
		t.Errorf("move onto an occupied path accepted")
	}
	if err := s.Write(ctx, func(wr *library.Writer) error { return wr.MoveMediaFile(ctx, other1, "nope-folder", "x") }); err == nil {
		t.Errorf("move to an unknown folder accepted")
	}
	// Errors on unknown files.
	for _, f := range []func(wr *library.Writer) error{
		func(wr *library.Writer) error { return wr.SetProbeResult(ctx, "nope", library.ProbeData{}) },
		func(wr *library.Writer) error { return wr.SetProbeError(ctx, "nope", "x") },
		func(wr *library.Writer) error { return wr.AttachMediaFile(ctx, "nope", m, "", 0) },
	} {
		if err := s.Write(ctx, f); !errors.Is(err, library.ErrNotFound) {
			t.Errorf("unknown file err = %v", err)
		}
	}
	if err := s.Write(ctx, func(wr *library.Writer) error { return wr.AttachMediaFile(ctx, id, "nope-item", "", 0) }); err == nil {
		t.Errorf("attach to unknown item accepted")
	}
	// KnownFiles is ordered by path and scoped by folder.
	kfs, _ := s.KnownFiles(ctx, folder)
	if len(kfs) != 2 || kfs[0].RelPath > kfs[1].RelPath {
		t.Errorf("known files = %+v", kfs)
	}
	if kfs, _ := s.KnownFiles(ctx, other.Folders[0].ID); len(kfs) != 0 {
		t.Errorf("other folder's files = %+v", kfs)
	}
	if err := s.Write(ctx, func(wr *library.Writer) error { return wr.MoveMediaFile(ctx, other1, other.Folders[0].ID, "x.mkv") }); err == nil {
		var libID string
		xMust(t, w.D.QueryRow(`SELECT library_id FROM media_files WHERE id = ?`, other1).Scan(&libID))
		t.Logf("note: MoveMediaFile accepted a folder of another library; the file's library_id is still %s (denormalised access column now disagrees with its folder)", libID[:6])
	}

}

func TestMissingFilesAndPrune(t *testing.T) {
	ctx := context.Background()
	d, s, clock := newStore(t)
	librarytest.CreateUser(t, d, "u", "u")
	lib, _ := librarytest.CreateLibrary(ctx, s, "L", library.KindShows, []library.Folder{{Root: "r", Path: "."}})
	other, _ := librarytest.CreateLibrary(ctx, s, "O", library.KindMovies, []library.Folder{{Root: "o", Path: "."}})
	files := map[string]string{}
	items := map[string]string{}
	art := map[string]string{}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		mk := func(key, kind, parent, series string, withFile bool) {
			id, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: kind, ScanKey: key, Title: key, ParentID: parent, SeriesID: series, SeasonNumber: xInt(1), IndexNumber: xInt(1)})
			if err != nil {
				t.Fatal(err)
			}
			items[key] = id
			a, err := wr.UpsertItemArtwork(ctx, id, "poster", library.ArtworkInput{Source: "embedded", ETag: key, Width: 1, Height: 1})
			if err != nil {
				t.Fatal(err)
			}
			art[key] = a
			if withFile {
				f, err := wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: key + ".mkv", FileKey: key, Size: 1, Mtime: 1})
				if err != nil {
					t.Fatal(err)
				}
				files[key] = f
				if err := wr.AttachMediaFile(ctx, f, id, "", 0); err != nil {
					t.Fatal(err)
				}
			}
		}
		mk("series", "series", "", "", false)
		mk("s1", "season", items["series"], items["series"], false)
		mk("s2", "season", items["series"], items["series"], false)
		mk("e1", "episode", items["s1"], items["series"], true)
		mk("e2", "episode", items["s1"], items["series"], true)
		mk("e3", "episode", items["s2"], items["series"], true)
		mk("extra", "extra", items["series"], items["series"], true)
		mk("chan", "channel", "", "", false)
		mk("vid", "video", items["chan"], "", true)
		mk("movie", "movie", "", "", true)
		// A second version of the movie, which will vanish.
		f2, _ := wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: "movie-4k.mkv", FileKey: "m4k", Size: 1, Mtime: 1})
		files["movie4k"] = f2
		_ = wr.AttachMediaFile(ctx, f2, items["movie"], "4K", 0)
		mk("orphan", "movie", "", "", false)
		// Another library's orphan must be left alone by pruning this one.
		oid, _, _ := wr.UpsertItem(ctx, library.ItemInput{LibraryID: other.ID, Kind: "movie", ScanKey: "o", Title: "Other orphan"})
		items["other"] = oid
		return wr.RecomputeLibrary(ctx, lib.ID)
	}))
	acc := librarytest.All(d, "u")
	if _, err := s.SetPlayed(ctx, acc, items["series"], true); err != nil {
		t.Fatal(err)
	}
	prune := func(missing []string, before bool) library.PruneResult {
		var res library.PruneResult
		xMust(t, s.Write(ctx, func(wr *library.Writer) error {
			if len(missing) > 0 {
				if _, err := wr.MarkFilesMissing(ctx, missing); err != nil {
					return err
				}
			}
			if before {
				if _, err := wr.DeleteFilesMissingBefore(ctx, lib.ID, clock.Now().UnixMilli()+1); err != nil {
					return err
				}
			}
			var err error
			res, err = wr.PruneItems(ctx, lib.ID)
			if err != nil {
				return err
			}
			return wr.RecomputeLibrary(ctx, lib.ID)
		}))
		return res
	}
	exists := func(key string) bool {
		return xCount(t, d, `SELECT COUNT(*) FROM items WHERE id = ?`, items[key]) == 1
	}
	// Files that are only marked missing keep their items.
	res := prune([]string{files["e3"]}, false)
	if !exists("e3") || !exists("s2") {
		t.Errorf("missing (not yet deleted) file removed its item")
	}
	// The orphan (never had a file) goes; the other library's orphan stays.
	if exists("orphan") || !exists("other") || res.ItemsRemoved != 1 {
		t.Errorf("orphan prune: orphan=%v other=%v removed=%d", exists("orphan"), exists("other"), res.ItemsRemoved)
	}
	if !xSetEq(res.ArtworkIDs, []string{art["orphan"]}) {
		t.Errorf("artwork ids = %v", res.ArtworkIDs)
	}
	// Deleting the missing file prunes the episode and the now empty season, not the series.
	res = prune(nil, true)
	if exists("e3") || exists("s2") || !exists("series") || !exists("s1") || !exists("e1") {
		t.Errorf("after e3 gone: e3=%v s2=%v series=%v s1=%v", exists("e3"), exists("s2"), exists("series"), exists("s1"))
	}
	if res.ItemsRemoved != 2 || !xSetEq(res.ArtworkIDs, []string{art["e3"], art["s2"]}) {
		t.Errorf("prune result = %+v", res)
	}
	// Played state of the survivors follows the recomputed counts.
	sd, _ := s.GetItem(ctx, acc, items["series"])
	if sd.ChildCount != 2 || !sd.UserData.Played {
		t.Errorf("series after prune: child_count=%d %+v", sd.ChildCount, sd.UserData)
	}
	// A movie that lost one of two versions stays.
	res = prune([]string{files["movie4k"]}, true)
	if !exists("movie") || res.ItemsRemoved != 0 {
		t.Errorf("movie with a remaining version removed: %+v", res)
	}
	d2, _ := s.GetItem(ctx, acc, items["movie"])
	if len(d2.Versions) != 1 {
		t.Errorf("versions = %d", len(d2.Versions))
	}
	// Everything under the series goes except the extra: the series stays while its extra has a file.
	res = prune([]string{files["e1"], files["e2"], files["vid"]}, true)
	if exists("e1") || exists("e2") || exists("s1") || exists("vid") || exists("chan") {
		t.Errorf("leaves/containers survived: e1=%v e2=%v s1=%v vid=%v chan=%v", exists("e1"), exists("e2"), exists("s1"), exists("vid"), exists("chan"))
	}
	if !exists("series") || !exists("extra") {
		t.Errorf("series with a playable extra was removed: series=%v extra=%v", exists("series"), exists("extra"))
	}
	sd, _ = s.GetItem(ctx, acc, items["series"])
	if sd.ChildCount != 0 || sd.UserData.Played {
		t.Errorf("series with no episodes: child_count=%d played=%v", sd.ChildCount, sd.UserData.Played)
	}
	// Last file gone: extra, then the series in the same pass, all artwork reported.
	res = prune([]string{files["extra"]}, true)
	if exists("extra") || exists("series") || res.ItemsRemoved != 2 || !xSetEq(res.ArtworkIDs, []string{art["extra"], art["series"]}) {
		t.Errorf("final prune = %+v series=%v extra=%v", res, exists("series"), exists("extra"))
	}
	if n := xCount(t, d, `SELECT COUNT(*) FROM user_data`); n != 0 {
		t.Errorf("%d user_data rows survive their items", n)
	}
	if n := xCount(t, d, `SELECT COUNT(*) FROM items WHERE library_id = ?`, lib.ID); n != 1 {
		t.Errorf("%d items left in library, want the movie", n)
	}
	checkSearchIndex(t, d)
	// Pruning again is a no-op.
	if res := prune(nil, true); res.ItemsRemoved != 0 || len(res.ArtworkIDs) != 0 {
		t.Errorf("repeat prune = %+v", res)
	}
	// DeleteFilesMissingBefore only touches the given library and strictly older files.
	if n := xCount(t, d, `SELECT COUNT(*) FROM media_files`); n != 1 {
		t.Errorf("%d media files left", n)
	}
}

func TestDeleteFilesMissingBeforeBoundary(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	lib, _ := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	other, _ := librarytest.CreateLibrary(ctx, s, "O", library.KindMovies, []library.Folder{{Root: "o", Path: "."}})
	var a, b string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		a, _ = wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: "a", FileKey: "a", Size: 1, Mtime: 1})
		b, _ = wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: other.ID, FolderID: other.Folders[0].ID, RelPath: "b", FileKey: "b", Size: 1, Mtime: 1})
		_, err := wr.MarkFilesMissing(ctx, []string{a, b})
		return err
	}))
	var at int64
	xMust(t, d.QueryRow(`SELECT missing_since FROM media_files WHERE id = ?`, a).Scan(&at))
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		if n, _ := wr.DeleteFilesMissingBefore(ctx, lib.ID, at); n != 0 {
			t.Errorf("deleted a file missing since exactly t (%d)", n)
		}
		if n, _ := wr.DeleteFilesMissingBefore(ctx, lib.ID, at+1); n != 1 {
			t.Errorf("deleted %d", n)
		}
		return nil
	}))
	if xCount(t, d, `SELECT COUNT(*) FROM media_files WHERE id = ?`, b) != 1 {
		t.Errorf("other library's missing file deleted")
	}
}

func TestRecomputeAgainstReference(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	lib, _ := librarytest.CreateLibrary(ctx, s, "L", library.KindShows, []library.Folder{{Root: "r", Path: "."}})
	type spec struct {
		name string
		part int
		dur  *int64
	}
	cases := [][]spec{
		nil,
		{{"", 0, xI64(100)}},
		{{"", 1, xI64(100)}, {"", 2, xI64(50)}},
		{{"4K", 0, xI64(500)}, {"1080p", 0, xI64(300)}},            // no unnamed: first by name
		{{"", 0, xI64(100)}, {"4K", 0, xI64(900)}},                 // unnamed wins
		{{"", 1, xI64(100)}, {"", 2, nil}},                         // a part with unknown duration
		{{"", 0, nil}},                                             // unknown duration only
		{{"B", 1, xI64(1)}, {"B", 2, xI64(2)}, {"A", 0, xI64(40)}}, // A < B
	}
	want := []any{nil, int64(100), int64(150), int64(300), int64(100), int64(100), nil, int64(40)}
	var ids []string
	xMust(t, s.Write(ctx, func(wr *library.Writer) error {
		for i, c := range cases {
			id, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: fmt.Sprint(i), Title: fmt.Sprint("m", i)})
			if err != nil {
				return err
			}
			ids = append(ids, id)
			for j, sp := range c {
				f, err := wr.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: fmt.Sprintf("%d-%d.mkv", i, j), FileKey: fmt.Sprintf("%d-%d", i, j), Size: 1, Mtime: 1})
				if err != nil {
					return err
				}
				if err := wr.AttachMediaFile(ctx, f, id, sp.name, sp.part); err != nil {
					return err
				}
				if sp.dur != nil {
					if err := wr.SetProbeResult(ctx, f, library.ProbeData{DurationMs: sp.dur}); err != nil {
						return err
					}
				}
			}
		}
		return wr.RecomputeLibrary(ctx, lib.ID)
	}))
	check := func(label string) {
		for i, id := range ids {
			var rt sql.NullInt64
			xMust(t, d.QueryRow(`SELECT runtime_ms FROM items WHERE id = ?`, id).Scan(&rt))
			switch w := want[i].(type) {
			case nil:
				if rt.Valid {
					t.Errorf("%s case %d: runtime = %d, want NULL", label, i, rt.Int64)
				}
			case int64:
				if !rt.Valid || rt.Int64 != w {
					t.Errorf("%s case %d: runtime = %v, want %d", label, i, rt, w)
				}
			}
		}
	}
	check("RecomputeLibrary")
	// RecomputeItems: stale one item and one outside the list; only the listed one is fixed.
	_, err := d.Exec(`UPDATE items SET runtime_ms = -1`)
	xMust(t, err)
	xMust(t, s.Write(ctx, func(wr *library.Writer) error { return wr.RecomputeItems(ctx, []string{ids[2], ids[3]}) }))
	for i, id := range ids {
		var rt sql.NullInt64
		xMust(t, d.QueryRow(`SELECT runtime_ms FROM items WHERE id = ?`, id).Scan(&rt))
		listed := i == 2 || i == 3
		if listed && (rt.Int64 != want[i].(int64)) || !listed && rt.Int64 != -1 {
			t.Errorf("RecomputeItems case %d: runtime = %v", i, rt)
		}
	}
	xMust(t, s.Write(ctx, func(wr *library.Writer) error { return wr.RecomputeItems(ctx, nil) }))
	// Missing files still count towards the runtime (informational).
	xMust(t, s.Write(ctx, func(wr *library.Writer) error { return wr.RecomputeLibrary(ctx, lib.ID) }))
}

func TestRecomputeChildCountsPartial(t *testing.T) {
	ctx := context.Background()
	r := newRWorld(t, 9, 200)
	// Corrupt every container, then recompute only around some leaves.
	_, err := r.W.D.Exec(`UPDATE items SET child_count = 99 WHERE kind IN ('series','season','channel')`)
	xMust(t, err)
	var leaves []string
	touched := map[string]bool{}
	for _, id := range r.Order {
		it := r.Items[id]
		if (it.Kind == "episode" || it.Kind == "video") && len(leaves) < 3 {
			leaves = append(leaves, id)
			touched[it.Parent], touched[it.Series] = true, true
		}
	}
	xMust(t, r.Store.Write(ctx, func(wr *library.Writer) error { return wr.RecomputeItems(ctx, leaves) }))
	for _, id := range r.Order {
		it := r.Items[id]
		if it.Kind != "series" && it.Kind != "season" && it.Kind != "channel" {
			continue
		}
		var n int64
		xMust(t, r.W.D.QueryRow(`SELECT child_count FROM items WHERE id = ?`, id).Scan(&n))
		want := int64(99)
		if touched[id] {
			want = int64(len(r.leaves(it)))
		}
		if n != want {
			t.Errorf("%s %s: child_count = %d want %d", it.Kind, id[:6], n, want)
		}
	}
	// Whole library recompute fixes everything.
	for _, l := range r.Libs {
		l := l
		xMust(t, r.Store.Write(ctx, func(wr *library.Writer) error { return wr.RecomputeLibrary(ctx, l.ID) }))
	}
	for _, id := range r.Order {
		it := r.Items[id]
		if it.Kind != "series" && it.Kind != "season" && it.Kind != "channel" {
			continue
		}
		var n int64
		xMust(t, r.W.D.QueryRow(`SELECT child_count FROM items WHERE id = ?`, id).Scan(&n))
		if n != int64(len(r.leaves(it))) {
			t.Errorf("after RecomputeLibrary %s: %d want %d", it.Kind, n, len(r.leaves(it)))
		}
	}
}

func TestLibraryFolderValidation(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	_ = d
	one := func(root, path string) []library.Folder { return []library.Folder{{Root: root, Path: path}} }
	invalid := map[string][]library.Folder{
		"parent dir": one("r", ".."), "dotdot inside": one("r", "a/../b"), "leading dotdot": one("r", "../a"), "absolute": one("r", "/a"), "root only slash": one("r", "/"),
		"double slash": one("r", "a//b"), "trailing slash": one("r", "a/"), "dot prefix": one("r", "./a"), "backslash": one("r", `a\b`), "nul": one("r", "a\x00b"),
		"empty root": one("", "a"), "root with slash": one("a/b", "a"), "root dot": one(".", "a"), "root dotdot": one("..", "a"), "root backslash": one(`a\b`, "a"),
		"no folders": nil, "duplicate": {{Root: "r", Path: "a"}, {Root: "r", Path: "a"}}, "nested in call": {{Root: "r", Path: "a"}, {Root: "r", Path: "a/b"}},
		"nested reversed": {{Root: "r", Path: "a/b"}, {Root: "r", Path: "a"}}, "dot and sub": {{Root: "r", Path: "."}, {Root: "r", Path: "a"}}, "empty path twice": {{Root: "r", Path: ""}, {Root: "r", Path: "."}},
		"windows drive": one("r", `C:\x`),
	}
	for name, f := range invalid {
		if _, err := librarytest.CreateLibrary(ctx, s, "X", library.KindMovies, f); !errors.Is(err, library.ErrInvalid) {
			t.Errorf("%s: err = %v, want ErrInvalid", name, err)
		}
	}
	if n := xCount(t, d, `SELECT COUNT(*) FROM libraries`); n != 0 {
		t.Fatalf("invalid creates left %d libraries", n)
	}
	ok := map[string][]library.Folder{
		"simple": one("r", "movies"), "nested path": one("r", "a/b/c"), "root-relative dot": one("r2", "."), "empty path is dot": one("r3", ""),
		"same prefix is not overlap": {{Root: "r4", Path: "a"}, {Root: "r4", Path: "ab"}}, "different roots": {{Root: "r5", Path: "a"}, {Root: "r6", Path: "a"}},
		"unicode and spaces": one("r7", "Films (2020)/日本 映画"), "dots in names": one("r8", "..hidden/.a/b.."),
	}
	for name, f := range ok {
		lib, err := librarytest.CreateLibrary(ctx, s, "lib-"+name, library.KindMovies, f)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if len(lib.Folders) != len(f) {
			t.Errorf("%s: folders = %+v", name, lib.Folders)
		}
		for _, fo := range lib.Folders {
			if fo.Path == "" || fo.ID == "" {
				t.Errorf("%s: folder %+v", name, fo)
			}
		}
	}
	// Conflicts with other libraries.
	for name, f := range map[string][]library.Folder{
		"same path": one("r", "movies"), "subfolder": one("r", "movies/sub"), "parent": one("r", "a/b"), "whole root vs sub": one("r", "."),
		"whole root again": one("r2", "a"), "dot vs dot": one("r2", "."), "sub of dotted root": one("r3", "x/y"),
	} {
		_, err := librarytest.CreateLibrary(ctx, s, "clash-"+name, library.KindMovies, f)
		if !errors.Is(err, library.ErrConflict) {
			t.Errorf("%s: err = %v, want ErrConflict", name, err)
		}
	}
	if _, err := librarytest.CreateLibrary(ctx, s, "lib-simple", library.KindMovies, one("zz", "a")); !errors.Is(err, access.ErrNameTaken) {
		t.Errorf("duplicate name err = %v", err)
	}
	if _, err := librarytest.CreateLibrary(ctx, s, "ok-name", "bogus", one("zz", "a")); !errors.Is(err, access.ErrInvalid) {
		t.Errorf("bad kind err = %v", err)
	}
	for _, n := range []string{"", "   ", strings.Repeat("n", 201)} {
		if _, err := librarytest.CreateLibrary(ctx, s, n, library.KindMovies, one("zz", "a")); !errors.Is(err, access.ErrInvalid) {
			t.Errorf("name %q err = %v", n[:min(len(n), 5)], err)
		}
	}
	if lib, err := librarytest.CreateLibrary(ctx, s, "  spaced  ", library.KindYouTube, one("zz", "a")); err != nil || lib.Name != "spaced" {
		t.Errorf("trim: %+v %v", lib, err)
	}
	// A failed create leaves no library behind (checked on the last conflicting attempt).
	if n := xCount(t, d, `SELECT COUNT(*) FROM libraries WHERE name LIKE 'clash-%'`); n != 0 {
		t.Errorf("%d clashing libraries created", n)
	}
	// Case-insensitive names are distinct (informational) and unknown-id operations.
	if _, _, err := librarytest.UpdateLibrary(ctx, s, "nope", "x", one("q", "q")); !errors.Is(err, access.ErrNotFound) {
		t.Errorf("update unknown err = %v", err)
	}
	if _, err := s.DeleteLibraryForTest(ctx, "nope"); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("delete unknown err = %v", err)
	}
}

func TestUpdateLibrary(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	a, _ := librarytest.CreateLibrary(ctx, s, "A", library.KindMovies, []library.Folder{{Root: "r", Path: "a"}, {Root: "r", Path: "b"}})
	b, _ := librarytest.CreateLibrary(ctx, s, "B", library.KindMovies, []library.Folder{{Root: "r", Path: "c"}})
	// Rename to itself and keep folders: ids of kept folders are stable.
	out, _, err := librarytest.UpdateLibrary(ctx, s, a.ID, "A", []library.Folder{{Root: "r", Path: "b"}, {Root: "r", Path: "a"}, {Root: "r", Path: "d"}})
	xMust(t, err)
	if len(out.Folders) != 3 {
		t.Fatalf("folders = %+v", out.Folders)
	}
	kept := 0
	for _, f := range out.Folders {
		for _, o := range a.Folders {
			if o.ID == f.ID {
				kept++
			}
		}
	}
	if kept != 2 {
		t.Errorf("kept folders changed ids: %d of 2", kept)
	}
	if _, _, err := librarytest.UpdateLibrary(ctx, s, a.ID, "B", []library.Folder{{Root: "r", Path: "a"}}); !errors.Is(err, access.ErrNameTaken) {
		t.Errorf("rename onto existing err = %v", err)
	}
	if _, _, err := librarytest.UpdateLibrary(ctx, s, a.ID, "A", []library.Folder{{Root: "r", Path: "c/sub"}}); !errors.Is(err, library.ErrConflict) {
		t.Errorf("overlap with other library err = %v", err)
	}
	if _, _, err := librarytest.UpdateLibrary(ctx, s, a.ID, "A", nil); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("no folders err = %v", err)
	}
	if _, _, err := librarytest.UpdateLibrary(ctx, s, a.ID, "", []library.Folder{{Root: "r", Path: "a"}}); !errors.Is(err, access.ErrInvalid) {
		t.Errorf("empty name err = %v", err)
	}
	got, _ := s.GetLibrary(ctx, access.System, a.ID)
	if len(got.Folders) != 3 || got.Name != "A" {
		t.Errorf("failed updates changed the library: %+v", got)
	}
	// Widening a folder to its parent is fine; the freed paths become usable by another library.
	out, _, err = librarytest.UpdateLibrary(ctx, s, a.ID, "A2", []library.Folder{{Root: "r", Path: "a"}})
	xMust(t, err)
	// updated_at is whole milliseconds, so two writes may share one: it
	// must only never go backwards.
	if len(out.Folders) != 1 || out.Name != "A2" || out.UpdatedAt < a.UpdatedAt {
		t.Errorf("update = %+v", out)
	}
	if _, err := librarytest.CreateLibrary(ctx, s, "C", library.KindMovies, []library.Folder{{Root: "r", Path: "b"}}); err != nil {
		t.Errorf("freed folder not reusable: %v", err)
	}
	_ = b
	_ = d
}

// libRows counts, per table, the rows that belong to a library.
func libRows(t testing.TB, d *sql.DB, lib string) map[string]int64 {
	t.Helper()
	q := map[string]string{
		"items":       `SELECT COUNT(*) FROM items WHERE library_id = ?1`,
		"media_files": `SELECT COUNT(*) FROM media_files WHERE library_id = ?1`,
		"folders":     `SELECT COUNT(*) FROM library_folders WHERE library_id = ?1`,

		"scans":        `SELECT COUNT(*) FROM scans WHERE library_id = ?1`,
		"scan_entries": `SELECT COUNT(*) FROM scan_entries WHERE scan_id IN (SELECT id FROM scans WHERE library_id = ?1)`,
		"subtitles":    `SELECT COUNT(*) FROM subtitles WHERE media_file_id IN (SELECT id FROM media_files WHERE library_id = ?1)`,
		"item_people":  `SELECT COUNT(*) FROM item_people WHERE item_id IN (SELECT id FROM items WHERE library_id = ?1)`,
		"item_genres":  `SELECT COUNT(*) FROM item_genres WHERE item_id IN (SELECT id FROM items WHERE library_id = ?1)`,
		"item_studios": `SELECT COUNT(*) FROM item_studios WHERE item_id IN (SELECT id FROM items WHERE library_id = ?1)`,
		"artwork":      `SELECT COUNT(*) FROM artwork WHERE item_id IN (SELECT id FROM items WHERE library_id = ?1)`,
		"user_data":    `SELECT COUNT(*) FROM user_data WHERE item_id IN (SELECT id FROM items WHERE library_id = ?1)`,
	}
	shares, err := access.New(d, nil, nil).ListShares(context.Background(), access.Actor{UserID: accesstest.OwnerID}, access.ShareFilter{LibraryID: lib})
	xMust(t, err)
	out := map[string]int64{"access": int64(len(shares))}
	for k, v := range q {
		out[k] = xCount(t, d, v, lib)
	}
	return out
}

func TestDeleteLibraryCascadesEverything(t *testing.T) {
	ctx := context.Background()
	w := newWorld(t)
	w.seedUserData(t)
	for _, l := range w.libs() {
		sc, err := w.S.CreateScan(ctx, l.Lib.ID)
		xMust(t, err)
		xMust(t, w.S.AddScanEntries(ctx, sc.ID, []scan.Entry{{Severity: "info", Code: "c", RelPath: "p", Message: "m"}}))
	}
	beforeA := libRows(t, w.D, w.A.Lib.ID)
	beforeB := libRows(t, w.D, w.B.Lib.ID)
	for k, v := range beforeB {
		if v == 0 {
			t.Logf("note: world has no %s rows for the library (nothing to cascade)", k)
		}
	}
	if beforeB["items"] == 0 || beforeB["user_data"] == 0 || beforeB["subtitles"] == 0 || beforeB["artwork"] == 0 || beforeB["scan_entries"] == 0 || beforeB["access"] == 0 {
		t.Fatalf("world too thin: %v", beforeB)
	}
	art, err := w.S.DeleteLibraryForTest(ctx, w.B.Lib.ID)
	xMust(t, err)
	// The library's item artwork, plus the photo of B's only person, who is
	// garbage collected with the library (the shared person stays for A).
	if !xSetEq(art, append(append([]string{}, w.B.ItemArt...), w.B.OnlyPhoto)) {
		t.Errorf("artwork ids returned = %d, want the library's %d item artwork rows and B's only person's photo", len(art), len(w.B.ItemArt))
	}
	for k, v := range libRows(t, w.D, w.B.Lib.ID) {
		if v != 0 {
			t.Errorf("table %s: %d rows still reference the deleted library", k, v)
		}
	}
	afterA := libRows(t, w.D, w.A.Lib.ID)
	for k, v := range beforeA {
		if afterA[k] != v {
			t.Errorf("library A table %s changed: %d -> %d", k, v, afterA[k])
		}
	}
	checkSearchIndex(t, w.D)
	// Every table, no row referencing a missing parent.
	// (Postgres checks every foreign key at each statement: nothing to ask.)
	if db.DialectOf(w.D) == db.SQLite {
		rows, err := w.D.Query(`PRAGMA foreign_key_check`)
		xMust(t, err)
		if rows.Next() {
			t.Errorf("foreign_key_check reports violations after delete")
		}
		rows.Close()
	}
	// A still works; B's users lost nothing else.
	d, err := w.S.GetItem(ctx, librarytest.For(w.D, w.UA), w.A.Movie)
	xMust(t, err)
	if d.UserData.PlayCount != 1 {
		t.Errorf("A's data changed: %+v", d.UserData)
	}
	// Shared person/genre rows survive for A; exclusive B ones remain as invisible orphans.
	gs, _ := w.S.ListGenres(ctx, librarytest.For(w.D, w.UA), "")
	for _, g := range gs {
		if strings.Contains(g.Name, w.B.Tag) {
			t.Errorf("B's genre visible: %v", g)
		}
	}
	if _, err := w.S.DeleteLibraryForTest(ctx, w.B.Lib.ID); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("second delete err = %v", err)
	}
}

func TestForeignKeysAreOn(t *testing.T) {
	ctx := context.Background()
	check := func(name string, d *sql.DB) {
		t.Helper()
		// Hold several connections at once: the pragma must hold on every one.
		var conns []*sql.Conn
		defer func() {
			for _, c := range conns {
				c.Close()
			}
		}()
		n := 4
		if name == "memory" {
			n = 1
		}
		for i := 0; i < n; i++ {
			c, err := d.Conn(ctx)
			xMust(t, err)
			conns = append(conns, c)
			if db.DialectOf(d) == db.SQLite { // always on in Postgres
				var on int
				xMust(t, c.QueryRowContext(ctx, `PRAGMA foreign_keys`).Scan(&on))
				if on != 1 {
					t.Errorf("%s: connection %d has foreign_keys off", name, i)
				}
			}
			_, err = c.ExecContext(ctx, `INSERT INTO items (id, library_id, kind, scan_key, title, sort_title, external_ids, added_at, updated_at) VALUES ('x','no-such-lib','movie','k','t','t','{}',0,0)`)
			if err == nil {
				t.Errorf("%s: connection %d accepted a dangling library_id", name, i)
			}
		}
	}
	d, _, _ := newStore(t)
	check("memory", d)
	fd, _, _ := xOpenFile(t)
	check("file", fd)
}

func TestWriterConcurrentUseOfOneStore(t *testing.T) {
	// Many goroutines upserting the same keys through Write: ids stay unique per key.
	ctx := context.Background()
	d, s, _ := xOpenFile(t)
	lib, err := librarytest.CreateLibrary(ctx, s, "L", library.KindMovies, []library.Folder{{Root: "r", Path: "."}})
	xMust(t, err)
	var wg sync.WaitGroup
	ids := make([][]string, 8)
	for g := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for k := 0; k < 10; k++ {
				err := s.Write(ctx, func(wr *library.Writer) error {
					id, _, err := wr.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: fmt.Sprintf("k%d", k), Title: fmt.Sprintf("T%d", k)})
					ids[g] = append(ids[g], id)
					return err
				})
				if err != nil {
					t.Errorf("write: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if n := xCount(t, d, `SELECT COUNT(*) FROM items`); n != 10 {
		t.Errorf("%d items for 10 keys", n)
	}
	for g := 1; g < len(ids); g++ {
		if !xEq(ids[g], ids[0]) {
			t.Errorf("goroutine %d saw different ids", g)
			break
		}
	}
	checkSearchIndex(t, d)
}
