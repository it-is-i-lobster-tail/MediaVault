package library

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
	"github.com/it-is-i-lobster-tail/mediavault/video/internal/library/librarydb"
)

// SearchIndexName names video's in-memory search index and its rows in
// search_changes.
const SearchIndexName = "video"

// KindPerson is the document kind of a person in the search index; items
// keep their item kind.
const KindPerson = "person"

// ErrSearchPreparing is returned by Search until the index's first build
// has finished, and while no index is running.
var ErrSearchPreparing = feed.ErrPreparing

// searchableKinds are the item kinds in the search index.
var searchableKinds = []string{ItemMovie, ItemSeries, ItemEpisode, ItemVideo, ItemChannel}

// searchSchema is the index's fields, in Document.Fields order: a title
// outweighs everything, the people credited on an item find it but rank it
// below a title match, and the overview only helps.
var searchSchema = search.Schema{Name: SearchIndexName, Fields: []search.Field{
	{Name: "title", Weight: 1.0},
	{Name: "original_title", Weight: 0.9},
	{Name: "people", Weight: 0.6},
	{Name: "overview", Weight: 0.2},
}}

// searchPage is how many rows a build reads per query: each page's queries
// finish before its documents go to the index, so a build never holds a
// cursor (and, on the one-connection memory database, the connection)
// while the index digests them.
const searchPage = 1000

// SearchIndex is the running in-memory index of a Store and the feeder
// that keeps it equal to the database.
type SearchIndex struct {
	s  *Store
	ix *search.Index
	f  *feed.Feeder
}

// StartSearch builds the store's search index in the background and keeps
// it current from search_changes; Search answers ErrSearchPreparing until
// the first build has finished. Close it at shutdown. A store runs one
// index at a time.
func (s *Store) StartSearch(opt feed.Options) (*SearchIndex, error) {
	ix, err := search.New(searchSchema)
	if err != nil {
		return nil, fmt.Errorf("library: search index: %w", err)
	}
	x := &SearchIndex{s: s, ix: ix}
	f, err := feed.Start(ix, s.db, feed.Source{All: s.searchAll, Load: s.searchLoad}, opt)
	if err != nil {
		_ = ix.Close()
		return nil, fmt.Errorf("library: search feeder: %w", err)
	}
	x.f = f
	if !s.search.CompareAndSwap(nil, x) {
		_ = f.Close()
		_ = ix.Close()
		return nil, errors.New("library: the store's search index is already running")
	}
	return x, nil
}

// Close stops the feeder, then the index. Search answers
// ErrSearchPreparing afterwards.
func (x *SearchIndex) Close() error {
	x.s.search.CompareAndSwap(x, nil)
	return errors.Join(x.f.Close(), x.ix.Close())
}

// SearchIndex is the store's running search index, nil when none runs.
func (s *Store) SearchIndex() *SearchIndex { return s.search.Load() }

// Feeder is the index's feeder, for its status and an on-demand rebuild.
func (x *SearchIndex) Feeder() *feed.Feeder { return x.f }

// CatchUp waits for the first build and then applies every change
// committed before the call. For tests, which search right after a write.
func (x *SearchIndex) CatchUp(ctx context.Context) error { return x.f.CatchUp(ctx) }

// searchAll streams every item and person document, items first, a page
// at a time.
func (s *Store) searchAll(ctx context.Context) iter.Seq2[search.Document, error] {
	return func(yield func(search.Document, error) bool) {
		kinds := idsJSON(searchableKinds)
		for after := ""; ; {
			rows, err := s.q.SearchItemsPage(ctx, librarydb.SearchItemsPageParams{After: after, Kinds: kinds, Lim: searchPage})
			if err != nil {
				yield(search.Document{}, fmt.Errorf("library: read items for search: %w", err))
				return
			}
			items := make([]searchItem, len(rows))
			for i, r := range rows {
				items[i] = searchItem(r)
			}
			docs, err := itemDocs(ctx, s.q, items)
			if err != nil {
				yield(search.Document{}, err)
				return
			}
			for _, d := range docs {
				if !yield(d, nil) {
					return
				}
			}
			if len(rows) < searchPage {
				break
			}
			after = rows[len(rows)-1].ID
		}
		for after := ""; ; {
			rows, err := s.q.SearchPeoplePage(ctx, librarydb.SearchPeoplePageParams{After: after, Lim: searchPage})
			if err != nil {
				yield(search.Document{}, fmt.Errorf("library: read people for search: %w", err))
				return
			}
			for _, r := range rows {
				if !yield(personDoc(r.ID, r.Name), nil) {
					return
				}
			}
			if len(rows) < searchPage {
				return
			}
			after = rows[len(rows)-1].ID
		}
	}
}

// searchLoad returns the current documents of keys; a key whose item or
// person is gone (or whose item kind is not searched) has none, which the
// feeder takes as a deletion.
func (s *Store) searchLoad(ctx context.Context, tx *sql.Tx, keys []feed.Key) ([]search.Document, error) {
	q := s.q.WithTx(tx)
	var itemIDs, personIDs []string
	for _, k := range keys {
		if k.Kind == KindPerson {
			personIDs = append(personIDs, k.ID)
		} else {
			itemIDs = append(itemIDs, k.ID)
		}
	}
	var docs []search.Document
	if len(itemIDs) > 0 {
		rows, err := q.SearchItemsByIDs(ctx, librarydb.SearchItemsByIDsParams{Ids: idsJSON(itemIDs), Kinds: idsJSON(searchableKinds)})
		if err != nil {
			return nil, fmt.Errorf("library: read items for search: %w", err)
		}
		items := make([]searchItem, len(rows))
		for i, r := range rows {
			items[i] = searchItem(r)
		}
		if docs, err = itemDocs(ctx, q, items); err != nil {
			return nil, err
		}
	}
	if len(personIDs) > 0 {
		rows, err := q.SearchPeopleByIDs(ctx, idsJSON(personIDs))
		if err != nil {
			return nil, fmt.Errorf("library: read people for search: %w", err)
		}
		for _, r := range rows {
			docs = append(docs, personDoc(r.ID, r.Name))
		}
	}
	return docs, nil
}

// searchItem is the item columns a document is made of.
type searchItem struct {
	ID            string
	LibraryID     string
	Kind          string
	Title         string
	OriginalTitle sql.NullString
	Overview      sql.NullString
	AddedAt       int64
}

// itemDocs makes the documents of items, reading the names credited on
// them in one query. Newer items win ties: a title shared by a remake and
// its original lists the one added last first, as the home screen does.
func itemDocs(ctx context.Context, q *librarydb.Queries, items []searchItem) ([]search.Document, error) {
	if len(items) == 0 {
		return nil, nil
	}
	ids := make([]string, len(items))
	for i, it := range items {
		ids[i] = it.ID
	}
	rows, err := q.SearchItemPeople(ctx, idsJSON(ids))
	if err != nil {
		return nil, fmt.Errorf("library: read item people for search: %w", err)
	}
	names := make(map[string][]string, len(items))
	for _, r := range rows {
		names[r.ItemID] = append(names[r.ItemID], r.Name)
	}
	docs := make([]search.Document, len(items))
	for i, it := range items {
		docs[i] = search.Document{
			Kind: it.Kind, ID: it.ID, Scope: it.LibraryID, Tie: it.AddedAt,
			Fields: []string{it.Title, it.OriginalTitle.String, strings.Join(names[it.ID], " "), it.Overview.String},
		}
	}
	return docs, nil
}

// personDoc is a person's document. It has no scope: whether a person may
// be shown depends on the items crediting them, which the database checks
// when Search loads the hits (loadPeople), so a credit added or removed
// never has to rewrite the person's document.
func personDoc(id, name string) search.Document {
	return search.Document{Kind: KindPerson, ID: id, Fields: []string{name}}
}

// recordSearchChange records that a document changed, in w's transaction.
func (w *Writer) recordSearchChange(ctx context.Context, kind, id string) error {
	return db.RecordSearchChange(ctx, w.tx, SearchIndexName, kind, id)
}

// reindexItem records a change of an item's document, if its kind is
// searched.
func (w *Writer) reindexItem(ctx context.Context, id string) error {
	kind, err := w.q.ItemKind(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("library: index item: %w", ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("library: read item kind: %w", err)
	}
	if !slices.Contains(searchableKinds, kind) {
		return nil
	}
	return w.recordSearchChange(ctx, kind, id)
}

// unindexItems records the removal of the searched items among rows,
// before a delete takes them (ON DELETE CASCADE removes descendants with
// no statement of their own, so the rows are listed first).
func (w *Writer) unindexItems(ctx context.Context, rows []librarydb.ItemKindsByIDsRow) error {
	for _, r := range rows {
		if !slices.Contains(searchableKinds, r.Kind) {
			continue
		}
		if err := w.recordSearchChange(ctx, r.Kind, r.ID); err != nil {
			return err
		}
	}
	return nil
}

// unindexOrphanPeople records the removal of every person no credit
// names, before collectGarbage deletes them.
func (w *Writer) unindexOrphanPeople(ctx context.Context) error {
	ids, err := w.q.OrphanPersonIDs(ctx)
	if err != nil {
		return fmt.Errorf("library: list orphan people: %w", err)
	}
	for _, id := range ids {
		if err := w.recordSearchChange(ctx, KindPerson, id); err != nil {
			return err
		}
	}
	return nil
}
