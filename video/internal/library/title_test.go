package library_test

import (
	"context"
	"errors"
	"testing"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarytest"
)

func TestTitleInheritanceAndSeasonMove(t *testing.T) {
	ctx := context.Background()
	f := librarytest.Seed(t)
	f.Access.RegisterTitles([]string{"shows"}, f.Store.TitleLibrary)
	_, err := f.Access.Share(ctx, access.Actor{UserID: f.AdminID}, access.ShareInput{Kind: access.KindTitle, ResourceID: f.SeriesID, GranteeID: f.BobID, Action: access.View})
	xMust(t, err)
	var other, extra, orphan string
	xMust(t, f.Store.Write(ctx, func(w *library.Writer) error {
		var err error
		other, _, err = w.UpsertItem(ctx, library.ItemInput{LibraryID: f.TV.ID, Kind: "series", Title: "Other", ScanKey: "other"})
		if err != nil {
			return err
		}
		orphan, _, err = w.UpsertItem(ctx, library.ItemInput{LibraryID: f.TV.ID, Kind: "extra", Title: "Orphan", ScanKey: "orphan", SeriesID: f.SeriesID})
		if err != nil {
			return err
		}
		extra, _, err = w.UpsertItem(ctx, library.ItemInput{LibraryID: f.TV.ID, Kind: "extra", Title: "Extra", ScanKey: "extra", ParentID: f.SeasonIDs[0]})
		return err
	}))
	check := func(id, title string) {
		d, err := f.Store.GetItem(ctx, f.Admin(), id)
		xMust(t, err)
		if d.TitleID != title {
			t.Errorf("%s title %s want %s", d.Kind, d.TitleID, title)
		}
	}
	for id, title := range map[string]string{f.MatrixID: f.MatrixID, f.ChannelID: f.ChannelID, f.VideoIDs[0]: f.ChannelID, f.SeriesID: f.SeriesID, f.SeasonIDs[0]: f.SeriesID, f.EpisodeIDs[0]: f.SeriesID, extra: f.SeriesID, orphan: ""} {
		check(id, title)
	}
	a := f.Bob()
	if _, err := f.Store.GetItem(ctx, a, orphan); !errors.Is(err, library.ErrNotFound) {
		t.Errorf("parentless extra visible through series: %v", err)
	}
	_, err = f.Store.GetItem(ctx, a, f.EpisodeIDs[0])
	xMust(t, err)
	xMust(t, f.Store.Write(ctx, func(w *library.Writer) error {
		_, _, err := w.UpsertItem(ctx, library.ItemInput{LibraryID: f.TV.ID, Kind: "season", ScanKey: "Breaking Bad/Season 1", Title: "Season 1", ParentID: other, SeriesID: other})
		return err
	}))
	for _, id := range []string{f.SeasonIDs[0], f.EpisodeIDs[0], extra} {
		check(id, other)
		if _, err := f.Store.GetItem(ctx, a, id); !errors.Is(err, library.ErrNotFound) {
			t.Errorf("moved item: %v", err)
		}
	}
}
