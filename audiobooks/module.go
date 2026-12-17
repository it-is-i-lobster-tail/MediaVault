// Package audiobook is the audiobook backend: books, tracks, progress,
// bookmarks and the scan-manifest import for audiobook library roots.
package audiobook

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
)

// Module implements core.Module and its audiobook providers.
type Module struct {
	app *core.App
	log *core.ChangeLog
}

func New() *Module {
	m := &Module{}
	m.log = &core.ChangeLog{Table: "book_changes", Kinds: feedKinds, Snapshot: snapshotIDs, Resolve: m.resolve}
	return m
}

func (m *Module) Name() string { return "audiobook" }

func (m *Module) Open(app *core.App) error { m.app = app; return nil }

func (m *Module) Register(r *core.Router) {
	r.Handle("GET", "/books", core.Listener, m.books)
	r.Handle("GET", "/books/{id}", core.Listener, m.book)
	r.Handle("GET", "/tracks/{id}/audio", core.Listener, m.audio)
	r.Handle("GET", "/me/progress/{id}", core.Listener, m.progress)
	r.Handle("PUT", "/me/progress/{id}", core.Listener, m.app.Idempotent(m.putProgress))
}

func (m *Module) MediaKind() string { return core.KindAudiobook }
func (m *Module) ImportLibrary(ctx context.Context, lib string) error {
	return m.Import(ctx, lib)
}

func (m *Module) MediaKinds() []string { return []string{core.KindAudiobook} }

// ResolveMedia resolves an audiobook track ID for an authorized principal.
func (m *Module) ResolveMedia(ctx context.Context, p core.Principal, ref core.MediaRef) (core.MediaFile, error) {
	var lib, path, codec, digest string
	var size, mtime, duration int64
	var available bool
	e := m.app.Read().QueryRowContext(ctx, `SELECT b.library_id,t.path,t.codec,t.digest,t.size,t.mtime_ns,t.duration_ms,t.available FROM tracks t JOIN books b ON b.id=t.book_id
 JOIN grants g ON g.library_id=b.library_id WHERE t.id=? AND g.account_id=?`, ref.ID, p.AccountID).Scan(&lib, &path, &codec, &digest, &size, &mtime, &duration, &available)
	if e != nil {
		return core.MediaFile{}, e
	}
	root := m.app.C.Libraries[lib]
	if !available || root == "" {
		return core.MediaFile{}, core.Problem{Status: 409, Code: "media_unavailable"}
	}
	f := core.NewMediaFile(root, path)
	f.Digest, f.Size, f.MTimeNS, f.Codec, f.DurationMS, f.LibraryID, f.Kind = digest, size, mtime, codec, duration, lib, core.KindAudiobook
	return f, nil
}

func (m *Module) BookmarkSelectors() []string { return nil }
func (m *Module) DeleteBookmark(ctx context.Context, tx *sql.Tx, p core.Principal, id string) (bool, error) {
	var lib string
	e := tx.QueryRowContext(ctx, `SELECT b.library_id FROM bookmarks n JOIN books b ON b.id=n.book_id JOIN grants g ON g.library_id=b.library_id AND g.account_id=n.account_id
 WHERE n.account_id=? AND n.id=?`, p.AccountID, id).Scan(&lib)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if _, e = tx.ExecContext(ctx, "DELETE FROM bookmarks WHERE account_id=? AND id=?", p.AccountID, id); e != nil {
		return false, e
	}
	return true, m.log.LogChange(ctx, tx, lib, p.AccountID, "book_bookmark", id)
}
func (m *Module) CountBookmarks(ctx context.Context, q core.RowQuery, account string) (n int, e error) {
	e = q.QueryRowContext(ctx, "SELECT count(*) FROM bookmarks WHERE account_id=?", account).Scan(&n)
	return
}

func (m *Module) DownloadKinds() []string { return []string{"book"} }

// ExpandDownload lists a granted book's available tracks in play order.
func (m *Module) ExpandDownload(ctx context.Context, p core.Principal, kind, id string) ([]core.MediaRef, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT t.id FROM tracks t JOIN books b ON b.id=t.book_id JOIN grants g ON g.library_id=b.library_id
 WHERE b.id=? AND g.account_id=? AND t.available=1 ORDER BY t.ordinal,t.id`, id, p.AccountID)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []core.MediaRef
	for rows.Next() {
		r := core.MediaRef{Kind: core.KindAudiobook}
		if e = rows.Scan(&r.ID); e != nil {
			return nil, e
		}
		out = append(out, r)
	}
	if e = rows.Err(); e != nil {
		return nil, e
	}
	if len(out) == 0 {
		return nil, sql.ErrNoRows
	}
	return out, nil
}

var _ interface {
	core.Module
	core.DownloadExpander
	core.ScanImporter
	core.MediaResolver
	core.Searcher
	core.HomeProvider
	core.ContinueProvider
	core.BookmarkProvider
	core.ChangeFeed
	core.ArtworkProvider
	core.ScanReporter
} = (*Module)(nil)

// ScanStatus adds the accepted audiobook manifest's file report codes and
// overflow to core's scan record.
func (m *Module) ScanStatus(ctx context.Context, lib, kind string) (core.ScanStatus, bool, error) {
	var s core.ScanStatus
	var codes string
	e := m.app.Read().QueryRowContext(ctx, "SELECT overflow,error_codes FROM book_scans WHERE library_id=?", lib).Scan(&s.Overflow, &codes)
	if errors.Is(e, sql.ErrNoRows) || kind != core.KindAudiobook {
		return core.ScanStatus{}, false, nil
	}
	if e == nil {
		e = json.Unmarshal([]byte(codes), &s.ErrorCodes)
	}
	return s, e == nil, e
}

// MediaCounts reports per-library book counts for GET /v1/admin/system.
func (m *Module) MediaCounts(ctx context.Context, rd *sql.DB) ([]core.MediaCount, error) {
	return core.CountRows(ctx, rd, "books", "SELECT library_id,count(*) FROM books GROUP BY library_id")
}
