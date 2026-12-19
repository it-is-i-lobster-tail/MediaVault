package audiobook

import (
	"context"
	"database/sql"
	"iter"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
)

// Book search is the in-memory index "audiobooks" (scope ScopeAudiobooks):
// one document of kind "book" per available book, scoped by its library,
// so a search under the caller's grants is the access check. The import is
// the only writer of books; it records a search change for every book it
// adds or changes, in the transaction that writes it (see searchChanged).

const bookKind = "book"

// bookSchema weighs a title word above an author's, a series' and a
// narrator's, in that order.
var bookSchema = search.Schema{Name: audiocore.ScopeAudiobooks, Fields: []search.Field{
	{Name: "title", Weight: 1}, {Name: "author", Weight: 0.8}, {Name: "series", Weight: 0.7}, {Name: "narrator", Weight: 0.5},
}}

// bookDocCols are the columns readBookDoc scans, in schema order.
const bookDocCols = `id,library_id,title,author,series,narrator`

// allBatch is how many books one query of a build reads, so a build never
// holds one read open across the whole table.
const allBatch = 1000

// openSearch makes the index and hands it to the host, which feeds it.
func (m *Module) openSearch() error {
	ix, e := search.New(bookSchema)
	if e != nil {
		return e
	}
	m.ix = ix
	return m.app.RegisterSearchIndex(audiocore.ScopeAudiobooks, audiocore.SearchIndex{
		Index:  ix,
		Source: feed.Source{All: m.allSearchDocs, Load: m.loadSearchDocs},
	})
}

// searchChanged records, inside an import's transaction, that book may have
// changed for the index (added, edited, made available or unavailable).
func searchChanged(ctx context.Context, tx *sql.Tx, book string) error {
	return db.RecordSearchChange(ctx, tx, audiocore.ScopeAudiobooks, bookKind, book)
}

func readBookDoc(rows *sql.Rows) (search.Document, error) {
	d := search.Document{Kind: bookKind, Fields: make([]string, 4)}
	e := rows.Scan(&d.ID, &d.Scope, &d.Fields[0], &d.Fields[1], &d.Fields[2], &d.Fields[3])
	return d, e
}

// allSearchDocs streams every available book in id order, a batch per
// query.
func (m *Module) allSearchDocs(ctx context.Context) iter.Seq2[search.Document, error] {
	return func(yield func(search.Document, error) bool) {
		after := ""
		for {
			rows, e := m.app.Read().QueryContext(ctx, `SELECT `+bookDocCols+` FROM books WHERE available=1 AND id>? ORDER BY id LIMIT ?`, after, allBatch)
			if e != nil {
				yield(search.Document{}, e)
				return
			}
			n := 0
			for rows.Next() {
				d, e := readBookDoc(rows)
				if e != nil {
					rows.Close()
					yield(search.Document{}, e)
					return
				}
				n++
				after = d.ID
				if !yield(d, nil) {
					rows.Close()
					return
				}
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				yield(search.Document{}, e)
				return
			}
			if n < allBatch {
				return
			}
		}
	}
}

// loadSearchDocs returns the current documents of keys: an unavailable or
// vanished book has none, so the feeder deletes it.
func (m *Module) loadSearchDocs(ctx context.Context, tx *sql.Tx, keys []feed.Key) ([]search.Document, error) {
	var ids []string
	for _, k := range keys {
		if k.Kind == bookKind {
			ids = append(ids, k.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	in, args := inList(ids)
	rows, e := tx.QueryContext(ctx, `SELECT `+bookDocCols+` FROM books WHERE available=1 AND id IN (`+in+`)`, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []search.Document
	for rows.Next() {
		d, e := readBookDoc(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// grantedLibraries lists the libraries p may read, or only lib among them
// when lib is not empty.
func (m *Module) grantedLibraries(ctx context.Context, p audiocore.Principal, lib string) ([]string, error) {
	return queryIDs(ctx, m.app.Read(), `SELECT library_id FROM grants WHERE account_id=? AND (?='' OR library_id=?) ORDER BY library_id`, p.AccountID, lib, lib)
}

// searchReady is ErrSearchPreparing until the index's first build has
// finished. Search itself is gated by the host; the books list asks the
// host's status, the only readiness the host shares.
func (m *Module) searchReady() error {
	for _, s := range m.app.SearchStatus() {
		if s.Scope == audiocore.ScopeAudiobooks {
			if s.Ready {
				return nil
			}
			break
		}
	}
	return audiocore.ErrSearchPreparing
}

// SearchScope is the audiobooks product's search.
func (m *Module) SearchScope() string { return audiocore.ScopeAudiobooks }

// SearchKinds are the kinds a book search returns.
func (m *Module) SearchKinds() []string { return []string{bookKind} }

// Search matches granted, available books by title, author, series or
// narrator through the index, then loads them under the caller's grants
// (a hit the database no longer shows is dropped) and keeps the index's
// order and scores.
func (m *Module) Search(ctx context.Context, p audiocore.Principal, sq audiocore.SearchQuery) ([]audiocore.SearchHit, error) {
	out := []audiocore.SearchHit{}
	if strings.TrimSpace(sq.Text) == "" || sq.Limit < 1 || !sq.Wants(bookKind) {
		return out, nil
	}
	libs, e := m.grantedLibraries(ctx, p, "")
	if e != nil || len(libs) == 0 {
		return out, e
	}
	hits := m.ix.Search(search.Query{Text: sq.Text, Kinds: []string{bookKind}, Scopes: search.Scopes{IDs: libs}, Limit: sq.Limit})
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	items, e := m.bookItems(ctx, m.app.Read(), p, ids, false)
	if e != nil {
		return nil, e
	}
	for _, h := range hits {
		if it, ok := items[h.ID]; ok {
			b := it.(map[string]any)["book"].(BookView)
			out = append(out, audiocore.SearchHit{Kind: bookKind, ID: h.ID, LibraryID: b.LibraryID, Title: b.Title, Subtitle: b.Author, Score: h.Score, Item: it})
		}
	}
	return out, nil
}

// matchingBooks is the id set of GET /v1/books?q=: the best
// search.MaxLimit matches among the libraries libs, sorted by id, those at
// or before cursor left out. The index answers no more than that per
// query and cannot be paged, so the contract caps the filter there.
func (m *Module) matchingBooks(q string, libs []string, cursor string) []string {
	hits := m.ix.Search(search.Query{Text: q, Kinds: []string{bookKind}, Scopes: search.Scopes{IDs: libs}, Limit: search.MaxLimit})
	ids := make([]string, 0, len(hits))
	for _, h := range hits {
		if h.ID > cursor {
			ids = append(ids, h.ID)
		}
	}
	slices.Sort(ids)
	return ids
}
