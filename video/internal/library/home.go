package library

import (
	"context"
	"fmt"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

const (
	homeRowLimit    = 20
	homeLatestLimit = 16
)

// Home returns the home screen for a: continue watching, next up,
// favourites, and the newest additions of each visible library.
func (s *Store) Home(ctx context.Context, a access.Set) (Home, error) {
	h := Home{Latest: []LatestSection{}}
	cw, err := s.q.ContinueWatchingIDs(ctx, librarydb.ContinueWatchingIDsParams{UserID: a.UserID, System: boolInt(a.Unrestricted()), Libs: idsJSON(a.View.Libraries), Titles: idsJSON(a.View.Titles), Lim: homeRowLimit})
	if err != nil {
		return h, fmt.Errorf("library: continue watching: %w", err)
	}
	next, err := s.q.NextUpIDs(ctx, librarydb.NextUpIDsParams{UserID: a.UserID, System: boolInt(a.Unrestricted()), Libs: idsJSON(a.View.Libraries), Titles: idsJSON(a.View.Titles), Lim: homeRowLimit})
	if err != nil {
		return h, fmt.Errorf("library: next up: %w", err)
	}
	fav, err := s.q.FavouriteIDs(ctx, librarydb.FavouriteIDsParams{UserID: a.UserID, System: boolInt(a.Unrestricted()), Libs: idsJSON(a.View.Libraries), Titles: idsJSON(a.View.Titles), Lim: homeRowLimit})
	if err != nil {
		return h, fmt.Errorf("library: favourites: %w", err)
	}
	libs, err := s.q.ListVisibleLibraries(ctx, librarydb.ListVisibleLibrariesParams{System: boolInt(a.Unrestricted()), Libs: idsJSON(a.View.Libraries)})
	if err != nil {
		return h, fmt.Errorf("library: list libraries: %w", err)
	}
	latest := make([][]string, len(libs))
	for i, l := range libs {
		if latest[i], err = s.q.LatestIDs(ctx, librarydb.LatestIDsParams{LibraryID: l.ID, Lim: homeLatestLimit}); err != nil {
			return h, fmt.Errorf("library: latest: %w", err)
		}
	}

	// One summary load for every row.
	all := append(append(append([]string{}, cw...), next...), fav...)
	for _, ids := range latest {
		all = append(all, ids...)
	}
	sums, err := s.loadSummaries(ctx, a, all)
	if err != nil {
		return h, err
	}
	byID := make(map[string]ItemSummary, len(sums))
	for _, it := range sums {
		byID[it.ID] = it
	}
	pick := func(ids []string) []ItemSummary {
		out := []ItemSummary{}
		for _, id := range ids {
			if it, ok := byID[id]; ok {
				out = append(out, it)
			}
		}
		return out
	}
	h.ContinueWatching, h.NextUp, h.Favourites = pick(cw), pick(next), pick(fav)
	for i, l := range libs {
		items := pick(latest[i])
		if len(items) == 0 {
			continue
		}
		h.Latest = append(h.Latest, LatestSection{LibraryID: l.ID, LibraryName: l.Name, LibraryKind: l.Kind, Items: items})
	}
	return h, nil
}
