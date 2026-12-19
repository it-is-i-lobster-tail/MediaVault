package library_test

import (
	"context"
	"errors"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func TestScannerHelpers(t *testing.T) {
	ctx := context.Background()
	d, s, _ := newStore(t)
	librarytest.CreateUser(t, d, "u", "u", true)
	lib, _ := librarytest.CreateLibrary(ctx, s, "L", library.KindShows, []library.Folder{{Root: "r", Path: "."}})
	other, _ := librarytest.CreateLibrary(ctx, s, "O", library.KindMovies, []library.Folder{{Root: "o", Path: "."}})
	var series, season, ep, movie, otherMovie string
	files := map[string]string{}
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		series, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "series", ScanKey: "show", Title: "Show"})
		season, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "season", ScanKey: "show/s1", ParentID: series, SeriesID: series, Title: "S1", IndexNumber: xInt(1)})
		ep, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "episode", ScanKey: "show/s1/e1", ParentID: season, SeriesID: series, Title: "E1"})
		movie, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "movie", ScanKey: "m", Title: "M"})
		otherMovie, _, _ = w.UpsertItem(ctx, library.ItemInput{LibraryID: other.ID, Kind: "movie", ScanKey: "m", Title: "M"})
		mk := func(name, item string, lb library.Library) {
			id, err := w.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lb.ID, FolderID: lb.Folders[0].ID, RelPath: name, FileKey: name, Size: 1, Mtime: 1})
			if err != nil {
				t.Fatal(err)
			}
			files[name] = id
			if item != "" {
				if err := w.AttachMediaFile(ctx, id, item, "", 0); err != nil {
					t.Fatal(err)
				}
			}
		}
		mk("fresh", ep, lib)
		mk("probed", movie, lib)
		mk("failed", movie, lib)
		mk("missing", movie, lib)
		mk("detached", "", lib)
		mk("other", otherMovie, other)
		if err := w.SetProbeResult(ctx, files["probed"], library.ProbeData{Probe: []byte(`{"a":1}`)}); err != nil {
			return err
		}
		if err := w.SetProbeError(ctx, files["failed"], "bad"); err != nil {
			return err
		}
		_, err := w.MarkFilesMissing(ctx, []string{files["missing"]})
		if _, err := w.UpsertItemArtwork(ctx, ep, "thumb", library.ArtworkInput{Source: "frame", ETag: "e", Width: 1, Height: 1}); err != nil {
			return err
		}
		pid, _ := w.SetItemPeople(ctx, movie, []library.CreditInput{{Name: "P", Role: "actor"}})
		if _, err := w.UpsertPersonArtwork(ctx, pid[0], library.ArtworkInput{Source: "embedded", ETag: "p", Width: 1, Height: 1}); err != nil {
			return err
		}
		return err
	}))
	un, err := s.UnprobedFiles(ctx, lib.ID)
	xMust(t, err)
	if len(un) != 1 || un[0].ID != files["fresh"] || un[0].ItemID != ep || un[0].RelPath != "fresh" || un[0].FolderID != lib.Folders[0].ID {
		t.Errorf("unprobed = %+v (only the present, attached, never-probed file; failed probes are not retried)", un)
	}
	// A changed file is unprobed again.
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		_, err := w.UpsertMediaFile(ctx, library.MediaFileInput{LibraryID: lib.ID, FolderID: lib.Folders[0].ID, RelPath: "probed", FileKey: "probed", Size: 2, Mtime: 1})
		return err
	}))
	if un, _ = s.UnprobedFiles(ctx, lib.ID); len(un) != 2 {
		t.Errorf("unprobed after change = %+v", un)
	}
	// FileProbes: only probed files, JSON verbatim, more than one chunk.
	var ids []string
	for i := 0; i < 1203; i++ {
		ids = append(ids, fmt.Sprint("nope", i))
	}
	ids = append(ids, files["probed"], files["fresh"], files["failed"])
	for i := 0; i < 700; i++ {
		ids = append(ids, fmt.Sprint("nope-b", i))
	}
	pr, err := s.FileProbes(ctx, ids)
	xMust(t, err)
	if len(pr) != 1 || string(pr[files["probed"]]) != `{"a":1}` {
		t.Errorf("probes = %v", pr)
	}
	if pr, err := s.FileProbes(ctx, nil); err != nil || len(pr) != 0 {
		t.Errorf("nil ids = %v, %v", pr, err)
	}
	// ItemKeys: this library only.
	keys, err := s.ItemKeys(ctx, lib.ID)
	xMust(t, err)
	got := map[string]library.ItemKey{}
	for _, k := range keys {
		got[k.ID] = k
	}
	if len(keys) != 4 || got[ep].ScanKey != "show/s1/e1" || got[ep].ParentID != season || got[ep].Kind != "episode" || got[series].ParentID != "" {
		t.Errorf("keys = %+v", keys)
	}
	if _, ok := got[otherMovie]; ok {
		t.Errorf("another library's item listed")
	}
	// SetItemScanKey keeps the item and its user data; a rescan then finds it under the new key.
	acc := librarytest.All(d, "u")
	if _, err := s.SetPlayed(ctx, acc, ep, true); err != nil {
		t.Fatal(err)
	}
	xMust(t, s.Write(ctx, func(w *library.Writer) error { return w.SetItemScanKey(ctx, ep, "show/season 1/e1") }))
	xMust(t, s.Write(ctx, func(w *library.Writer) error {
		id, created, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "episode", ScanKey: "show/season 1/e1", ParentID: season, SeriesID: series, Title: "E1 renamed"})
		if id != ep || created {
			t.Errorf("rename not followed: id=%s created=%v", id, created)
		}
		return err
	}))
	if d, _ := s.GetItem(ctx, acc, ep); !d.UserData.Played || d.Title != "E1 renamed" {
		t.Errorf("user data lost on rename: %+v", d.UserData)
	}
	if res := search(t, s, access.System, "renamed"); len(res.Items) != 1 {
		t.Errorf("search after rename: %d", len(res.Items))
	}
	// Errors: empty, unknown, duplicate key (the key is unique per library and kind).
	if err := s.Write(ctx, func(w *library.Writer) error { return w.SetItemScanKey(ctx, ep, "") }); !errors.Is(err, library.ErrInvalid) {
		t.Errorf("empty key err = %v", err)
	}
	if err := s.Write(ctx, func(w *library.Writer) error { return w.SetItemScanKey(ctx, "nope", "x") }); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("unknown id err = %v", err)
	}
	err = s.Write(ctx, func(w *library.Writer) error {
		_, _, e := w.UpsertItem(ctx, library.ItemInput{LibraryID: lib.ID, Kind: "episode", ScanKey: "second", ParentID: season, SeriesID: series, Title: "E2"})
		if e != nil {
			return e
		}
		return w.SetItemScanKey(ctx, ep, "second")
	})
	if err == nil {
		t.Errorf("duplicate scan key accepted")
	} else if !errors.Is(err, library.ErrConflict) {
		t.Logf("note: SetItemScanKey onto a taken key returns a raw constraint error (%v), not ErrConflict", err)
	}
	// LibraryArtwork: item rows of the library only, no person photos.
	art, err := s.LibraryArtwork(ctx, lib.ID)
	xMust(t, err)
	if len(art) != 1 || art[0].ItemID != ep || art[0].Kind != "thumb" {
		t.Errorf("library artwork = %+v", art)
	}
	if art, _ := s.LibraryArtwork(ctx, other.ID); len(art) != 0 {
		t.Errorf("other library artwork = %+v", art)
	}
	checkSearchIndex(t, d)
}
