package library

import (
	"context"
	"fmt"
	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

type personCursor struct {
	Sort  string `json:"s"`
	ID    string `json:"i"`
	Shape string `json:"h"` // shapeHash of the query that made it
}

// ListPeople lists people credited on visible items (optionally in one
// library), by name, optionally only those whose name contains q.
func (s *Store) ListPeople(ctx context.Context, a access.Set, libraryID, q string, p Page) (PeoplePage, error) {
	q = strings.TrimSpace(q)
	shape := shapeHash("people", libraryID, q)
	var c personCursor
	if p.Cursor != "" {
		if err := decodeCursor(p.Cursor, &c); err != nil {
			return PeoplePage{}, err
		}
		if c.ID == "" {
			return PeoplePage{}, invalid("malformed cursor")
		}
		if c.Shape != shape {
			return PeoplePage{}, invalid("cursor does not match the query")
		}
	}
	limit := p.limit()
	rows, err := s.q.ListPeople(ctx, librarydb.ListPeopleParams{
		LibraryID: libraryID, System: boolInt(a.Unrestricted()), Libs: idsJSON(a.View.Libraries), Titles: idsJSON(a.View.Titles),
		Q: q, AfterID: c.ID, AfterSort: c.Sort, Lim: int64(limit + 1),
	})
	if err != nil {
		return PeoplePage{}, fmt.Errorf("library: list people: %w", err)
	}
	out := PeoplePage{People: []Person{}}
	for i, r := range rows {
		if i == limit {
			last := out.People[limit-1]
			out.NextCursor = encodeCursor(personCursor{Sort: last.SortName, ID: last.ID, Shape: shape})
			break
		}
		out.People = append(out.People, Person{
			ID: r.ID, Name: r.Name, SortName: r.SortName,
			Photo: photoRef(r.PhotoID, r.PhotoEtag, r.PhotoWidth, r.PhotoHeight),
		})
	}
	return out, nil
}

// GetPerson returns a person credited on at least one visible item, or
// ErrNotFound. Their items are listed with ListItems(ItemFilter{PersonID}).
func (s *Store) GetPerson(ctx context.Context, a access.Set, id string) (Person, error) {
	people, err := s.loadPeople(ctx, a, "", []string{id})
	if err != nil {
		return Person{}, err
	}
	if len(people) == 0 {
		return Person{}, ErrNotFound
	}
	return people[0], nil
}

// loadPeople returns the visible people among ids, in the order of ids.
func (s *Store) loadPeople(ctx context.Context, a access.Set, libraryID string, ids []string) ([]Person, error) {
	out := []Person{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.q.ListPeopleByIDs(ctx, librarydb.ListPeopleByIDsParams{
		Ids: idsJSON(ids), LibraryID: libraryID, System: boolInt(a.Unrestricted()), Libs: idsJSON(a.View.Libraries), Titles: idsJSON(a.View.Titles),
	})
	if err != nil {
		return nil, fmt.Errorf("library: load people: %w", err)
	}
	byID := make(map[string]Person, len(rows))
	for _, r := range rows {
		byID[r.ID] = Person{ID: r.ID, Name: r.Name, SortName: r.SortName, Photo: photoRef(r.PhotoID, r.PhotoEtag, r.PhotoWidth, r.PhotoHeight)}
	}
	for _, id := range ids {
		if p, ok := byID[id]; ok {
			out = append(out, p)
			delete(byID, id)
		}
	}
	return out, nil
}

// ListGenres lists genres carried by visible items (optionally in one
// library) with their item counts, by name.
func (s *Store) ListGenres(ctx context.Context, a access.Set, libraryID string) ([]NamedCount, error) {
	rows, err := s.q.ListGenres(ctx, librarydb.ListGenresParams{LibraryID: libraryID, System: boolInt(a.Unrestricted()), Libs: idsJSON(a.View.Libraries), Titles: idsJSON(a.View.Titles)})
	if err != nil {
		return nil, fmt.Errorf("library: list genres: %w", err)
	}
	out := make([]NamedCount, len(rows))
	for i, r := range rows {
		out[i] = NamedCount{ID: r.ID, Name: r.Name, ItemCount: r.N}
	}
	return out, nil
}

// ListStudios lists studios carried by visible items (optionally in one
// library) with their item counts, by name.
func (s *Store) ListStudios(ctx context.Context, a access.Set, libraryID string) ([]NamedCount, error) {
	rows, err := s.q.ListStudios(ctx, librarydb.ListStudiosParams{LibraryID: libraryID, System: boolInt(a.Unrestricted()), Libs: idsJSON(a.View.Libraries), Titles: idsJSON(a.View.Titles)})
	if err != nil {
		return nil, fmt.Errorf("library: list studios: %w", err)
	}
	out := make([]NamedCount, len(rows))
	for i, r := range rows {
		out[i] = NamedCount{ID: r.ID, Name: r.Name, ItemCount: r.N}
	}
	return out, nil
}
