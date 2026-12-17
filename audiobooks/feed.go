package audiobook

import (
	"context"
	"database/sql"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// The audiobook change feed (audiocore.ChangeLog over book_changes): catalog
// changes of books ("book", logged by imports) and each account's progress
// ("book_progress", id = book id) and bookmarks ("book_bookmark", id =
// bookmark id). A library snapshot pages books, then the account's progress
// and bookmarks in that library. A book that is no longer available, or no
// longer granted, is emitted as a removal.

var feedKinds = []string{"book", "book_progress", "book_bookmark"}

func snapshotIDs(ctx context.Context, q audiocore.RowQueries, p audiocore.Principal, lib, kind, mode, after string, limit int) ([]string, error) {
	var query string
	args := []any{lib, after, limit}
	switch kind {
	case "book":
		avail := " AND available=1"
		if mode == "del" {
			avail = ""
		}
		query = "SELECT id FROM books WHERE library_id=?1" + avail + " AND id>?2 ORDER BY id LIMIT ?3"
	case "book_progress":
		query = "SELECT p.book_id FROM progress p JOIN books b ON b.id=p.book_id WHERE b.library_id=?1 AND p.account_id=?4 AND p.book_id>?2 ORDER BY p.book_id LIMIT ?3"
		args = append(args, p.AccountID)
	case "book_bookmark":
		query = "SELECT n.id FROM bookmarks n JOIN books b ON b.id=n.book_id WHERE b.library_id=?1 AND n.account_id=?4 AND n.id>?2 ORDER BY n.id LIMIT ?3"
		args = append(args, p.AccountID)
	}
	return queryIDs(ctx, q, query, args...)
}

func queryIDs(ctx context.Context, q audiocore.RowQueries, query string, args ...any) ([]string, error) {
	rows, e := q.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

func inList(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), args
}

// ProgressState is the sync object of kind book_progress.
type ProgressState struct {
	BookID string `json:"book_id"`
	Position
	UpdatedAt string `json:"updated_at"`
}

// resolve implements audiocore.ChangeLog.Resolve.
func (m *Module) resolve(ctx context.Context, q audiocore.RowQueries, p audiocore.Principal, kind string, ids []string) (map[string]any, error) {
	switch kind {
	case "book":
		return m.bookItems(ctx, q, p, ids, true)
	case "book_progress":
		in, args := inList(ids)
		rows, e := q.QueryContext(ctx, `SELECT p.book_id,p.track_id,p.position_ms,p.media_revision,p.completed,p.revision,p.updated FROM progress p JOIN books b ON b.id=p.book_id
 JOIN grants g ON g.library_id=b.library_id AND g.account_id=p.account_id WHERE p.account_id=? AND p.book_id IN (`+in+`)`, append([]any{p.AccountID}, args...)...)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		out := map[string]any{}
		for rows.Next() {
			var v ProgressState
			var at int64
			if e = rows.Scan(&v.BookID, &v.TrackID, &v.MS, &v.MediaRevision, &v.Completed, &v.Revision, &at); e != nil {
				return nil, e
			}
			v.UpdatedAt = audiocore.Timestamp(at)
			out[v.BookID] = audiocore.Wrap("book_progress", "book_progress", v)
		}
		return out, rows.Err()
	case "book_bookmark":
		in, args := inList(ids)
		rows, e := q.QueryContext(ctx, `SELECT n.id,n.book_id,n.label,n.track_id,n.position_ms,n.media_revision FROM bookmarks n JOIN books b ON b.id=n.book_id
 JOIN grants g ON g.library_id=b.library_id AND g.account_id=n.account_id WHERE n.account_id=? AND n.id IN (`+in+`)`, append([]any{p.AccountID}, args...)...)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		out := map[string]any{}
		for rows.Next() {
			var v bookmark
			if e = rows.Scan(&v.ID, &v.BookID, &v.Label, &v.TrackID, &v.MS, &v.MediaRevision); e != nil {
				return nil, e
			}
			out[v.ID] = audiocore.Wrap("book_bookmark", "book_bookmark", v)
		}
		return out, rows.Err()
	}
	return map[string]any{}, nil
}

// ChangesSince implements audiocore.ChangeFeed.
func (m *Module) ChangesSince(ctx context.Context, p audiocore.Principal, cursor string, limit int) ([]audiocore.Change, string, bool, error) {
	return m.log.ChangesSince(ctx, m.app, p, cursor, limit)
}

// logState records a change of the account's own state about book.
func (m *Module) logState(ctx context.Context, tx *sql.Tx, account, kind, book, id string) error {
	var lib string
	if e := tx.QueryRowContext(ctx, "SELECT library_id FROM books WHERE id=?", book).Scan(&lib); e != nil {
		return e
	}
	return m.log.LogChange(ctx, tx, lib, account, kind, id)
}

// SearchScope is the audiobooks product's search.
func (m *Module) SearchScope() string { return audiocore.ScopeAudiobooks }

// SearchKinds are the kinds a book search returns.
func (m *Module) SearchKinds() []string { return []string{"book"} }

// Search matches granted, available books by title, author, narrator or
// series prefix (the query is one phrase). Scores are provisional until
// the module searches an in-memory index: they only restate the
// database's rank order, from 1 down.
func (m *Module) Search(ctx context.Context, p audiocore.Principal, sq audiocore.SearchQuery) ([]audiocore.SearchHit, error) {
	out := []audiocore.SearchHit{}
	q, limit := sq.Text, sq.Limit
	if strings.TrimSpace(q) == "" || len(q) > 200 || limit < 1 || !sq.Wants("book") {
		return out, nil
	}
	cond, rank, args, rankArgs := m.app.SearchMatch("book_search", "s", q)
	args = append(append(append(args, p.AccountID), rankArgs...), limit)
	ids, e := queryIDs(ctx, m.app.Read(), `SELECT b.id FROM book_search s JOIN books b ON b.id=s.id JOIN grants g ON g.library_id=b.library_id
 WHERE `+cond+` AND g.account_id=? AND b.available=1 ORDER BY `+rank+`,b.id LIMIT ?`, args...)
	if e != nil {
		return nil, e
	}
	items, e := m.bookItems(ctx, m.app.Read(), p, ids, false)
	if e != nil {
		return nil, e
	}
	for _, id := range ids {
		if it, ok := items[id]; ok {
			b := it.(map[string]any)["book"].(BookView)
			out = append(out, audiocore.SearchHit{Kind: "book", ID: id, LibraryID: b.LibraryID, Title: b.Title, Subtitle: b.Author, Item: it})
		}
	}
	for i := range out {
		out[i].Score = float64(len(out)-i) / float64(len(out))
	}
	return out, nil
}

// Home lists unfinished books (continue listening, with the track to
// resume), finished books (recently played) and recently added books.
func (m *Module) Home(ctx context.Context, p audiocore.Principal, limit int) ([]audiocore.HomeItem, error) {
	db := m.app.Read()
	type prog struct {
		book, track string
		pos, at     int64
		done        bool
	}
	rows, e := db.QueryContext(ctx, `SELECT * FROM (SELECT p.book_id,p.track_id,p.position_ms,p.updated,p.completed FROM progress p JOIN books b ON b.id=p.book_id
 JOIN grants g ON g.library_id=b.library_id AND g.account_id=p.account_id WHERE p.account_id=?1 AND p.completed=0 AND b.available=1 ORDER BY p.updated DESC LIMIT ?2)
 UNION ALL SELECT * FROM (SELECT p.book_id,p.track_id,p.position_ms,p.updated,p.completed FROM progress p JOIN books b ON b.id=p.book_id
 JOIN grants g ON g.library_id=b.library_id AND g.account_id=p.account_id WHERE p.account_id=?1 AND p.completed=1 AND b.available=1 ORDER BY p.updated DESC LIMIT ?2)`, p.AccountID, limit)
	if e != nil {
		return nil, e
	}
	var progs []prog
	var ids []string
	for rows.Next() {
		var x prog
		if e = rows.Scan(&x.book, &x.track, &x.pos, &x.at, &x.done); e != nil {
			rows.Close()
			return nil, e
		}
		progs = append(progs, x)
		ids = append(ids, x.book)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return nil, e
	}
	added, e := queryIDs(ctx, db, `SELECT b.id FROM books b JOIN grants g ON g.library_id=b.library_id WHERE g.account_id=? AND b.available=1 ORDER BY b.added_ns DESC,b.id LIMIT ?`, p.AccountID, limit)
	if e != nil {
		return nil, e
	}
	items, e := m.bookItems(ctx, db, p, append(ids, added...), false)
	if e != nil {
		return nil, e
	}
	out := []audiocore.HomeItem{}
	for _, x := range progs {
		it, ok := items[x.book]
		if !ok {
			continue
		}
		b := it.(map[string]any)["book"].(BookView)
		h := audiocore.HomeItem{Kind: "book", Section: "continue", ID: x.book, Title: b.Title, PositionMS: x.pos, UpdatedNS: x.at, Available: true, Item: it, TrackID: x.track}
		if x.done {
			h.Section, h.PositionMS, h.TrackID = "played", 0, ""
		}
		out = append(out, h)
	}
	for _, id := range added {
		if it, ok := items[id]; ok {
			b := it.(map[string]any)["book"].(BookView)
			out = append(out, audiocore.HomeItem{Kind: "book", Section: "added", ID: id, Title: b.Title, UpdatedNS: b.addedNS, Available: true, Item: it})
		}
	}
	return out, nil
}

// ArtworkVisible reports whether hash is the cover of an available book in a
// library granted to p.
func (m *Module) ArtworkVisible(ctx context.Context, p audiocore.Principal, hash string) (bool, error) {
	var one int
	e := m.app.Read().QueryRowContext(ctx, `SELECT 1 FROM books b JOIN grants g ON g.library_id=b.library_id WHERE b.artwork=? AND b.available=1 AND g.account_id=? LIMIT 1`, hash, p.AccountID).Scan(&one)
	if e == sql.ErrNoRows {
		return false, nil
	}
	return e == nil, e
}

// bookItems returns BookItem wrappers of the granted, available books among
// ids; withTracks adds the available tracks in play order.
func (m *Module) bookItems(ctx context.Context, q audiocore.RowQueries, p audiocore.Principal, ids []string, withTracks bool) (map[string]any, error) {
	out := map[string]any{}
	if len(ids) == 0 {
		return out, nil
	}
	in, args := inList(ids)
	rows, e := q.QueryContext(ctx, `SELECT `+bookCols+`,b.added_ns FROM books b JOIN grants g ON g.library_id=b.library_id WHERE g.account_id=? AND b.available=1 AND b.id IN (`+in+`)`, append([]any{p.AccountID}, args...)...)
	if e != nil {
		return nil, e
	}
	books := map[string]*BookView{}
	var order []string
	for rows.Next() {
		v, e := readBook(rows, true)
		if e != nil {
			rows.Close()
			return nil, e
		}
		books[v.ID] = &v
		order = append(order, v.ID)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return nil, e
	}
	if withTracks && len(order) > 0 {
		in, args := inList(order)
		rows, e := q.QueryContext(ctx, `SELECT book_id,id,codec,duration_ms,digest,available,chapters FROM tracks WHERE available=1 AND book_id IN (`+in+`) ORDER BY book_id,ordinal,id`, args...)
		if e != nil {
			return nil, e
		}
		for rows.Next() {
			var book string
			var t TrackView
			if e = rows.Scan(&book, &t.ID, &t.Codec, &t.Duration, &t.Revision, &t.Available, &t.Chapters); e != nil {
				rows.Close()
				return nil, e
			}
			books[book].Tracks = append(books[book].Tracks, t)
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return nil, e
		}
		for _, id := range order {
			sequence(books[id].Tracks)
		}
	}
	for _, id := range order {
		out[id] = audiocore.Wrap("book", "book", *books[id])
	}
	return out, nil
}

// sequence numbers the available tracks (already in play order) and gives
// each its offset in the book; unavailable tracks get neither.
func sequence(tracks []TrackView) {
	var start int64
	n := 0
	for i := range tracks {
		if !tracks[i].Available {
			continue
		}
		idx, at := n, start
		tracks[i].Index, tracks[i].StartMS = &idx, &at
		n++
		start += tracks[i].Duration
	}
}
