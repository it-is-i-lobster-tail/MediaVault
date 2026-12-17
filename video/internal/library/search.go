package library

import (
	"context"
	"fmt"
	"slices"

	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
)

// Search finds visible items and people matching q, best first. libraryID
// ("" for all) narrows both: people to those credited in that library.
// limit applies to items and people separately (default 20, max 50).
//
// Matching and ranking are the in-memory index's (package shared/search):
// every word must match, the last as a prefix, words of five or more
// letters with one typo; titles outweigh people, people the overview. Text
// has no CJK word segmentation, so a run of CJK characters is one word.
//
// Visibility is checked twice: the index keeps only items of the caller's
// libraries (its scope rule), and every hit is then loaded from the
// database under a, which drops what the caller may not see or what is
// gone. A person has no library of their own and is shown only when
// credited on an item the caller can see (in libraryID, when given): that
// is the database's check alone. Returns ErrSearchPreparing until the
// index's first build has finished.
func (s *Store) Search(ctx context.Context, a Access, q, libraryID string, limit int) (SearchResult, error) {
	res := SearchResult{Items: []ItemSummary{}, People: []Person{}}
	x := s.search.Load()
	if x == nil {
		return res, ErrSearchPreparing
	}
	if err := x.f.Check(); err != nil {
		return res, err
	}
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, 50)
	scopes, err := s.searchScopes(ctx, a, libraryID)
	if err != nil {
		return res, err
	}
	query := search.Query{Text: q, Kinds: searchableKinds, Scopes: scopes}
	if res.Items, err = searchVisible(x.ix, query, limit, func(ids []string) ([]ItemSummary, error) {
		return s.loadSummaries(ctx, a, ids)
	}); err != nil {
		return res, err
	}
	query.Kinds = []string{KindPerson}
	if res.People, err = searchVisible(x.ix, query, limit, func(ids []string) ([]Person, error) {
		return s.loadPeople(ctx, a, libraryID, ids)
	}); err != nil {
		return res, err
	}
	return res, nil
}

// searchScopes is the index's allow rule for a: every library, or the
// ones a grants, narrowed to libraryID when given. A library a cannot see
// leaves no item scope at all (people, who have none, still pass to the
// database's check, which then finds no visible credit).
func (s *Store) searchScopes(ctx context.Context, a Access, libraryID string) (search.Scopes, error) {
	if a.AllLibraries {
		if libraryID != "" {
			return search.Scopes{IDs: []string{libraryID}}, nil
		}
		return search.Scopes{All: true}, nil
	}
	ids, err := s.q.UserLibraryIDs(ctx, a.UserID)
	if err != nil {
		return search.Scopes{}, fmt.Errorf("library: read library access: %w", err)
	}
	if libraryID != "" {
		if !slices.Contains(ids, libraryID) {
			return search.Scopes{}, nil
		}
		ids = []string{libraryID}
	}
	return search.Scopes{IDs: ids}, nil
}

// searchVisible asks ix for q's hits and loads them, asking again for more
// (up to search.MaxLimit) while the database dropped hits and the index
// had more, so limit counts results the caller may see, as when the
// visibility test was part of the query.
func searchVisible[T any](ix *search.Index, q search.Query, limit int, load func(ids []string) ([]T, error)) ([]T, error) {
	want := limit
	for {
		q.Limit = want
		hits := ix.Search(q)
		ids := make([]string, len(hits))
		for i, h := range hits {
			ids[i] = h.ID
		}
		out, err := load(ids)
		if err != nil {
			return nil, err
		}
		if len(out) >= limit || len(hits) < want || want >= search.MaxLimit {
			return out[:min(len(out), limit)], nil
		}
		want = min(want*4, search.MaxLimit)
	}
}
