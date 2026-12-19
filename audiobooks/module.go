// Package audiobook is the audiobook backend: books, tracks, progress,
// bookmarks and the scan-manifest import for audiobook library roots.
package audiobook

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
)

// Module implements audiocore.Module and its audiobook providers.
type Module struct {
	app *audiocore.App
	log *audiocore.ChangeLog
	ix  *search.Index // book search, fed by the host (search.go)
}

func New() *Module {
	m := &Module{}
	m.log = &audiocore.ChangeLog{Table: "book_changes", Kinds: feedKinds, Snapshot: snapshotIDs, Resolve: m.resolve}
	return m
}

func (m *Module) Name() string { return "audiobook" }

func (m *Module) Open(app *audiocore.App) error {
	m.app = app
	app.RegisterCatalog(audiocore.KindAudiobook, "SELECT library_id FROM books WHERE id=?", map[string]string{"book": "SELECT id FROM books WHERE library_id=?"}, "DELETE FROM book_scans WHERE library_id=?")
	return m.openSearch()
}

func (m *Module) Register(r *audiocore.Router) {
	r.Handle("GET", "/books", audiocore.Listener, m.books)
	r.Handle("GET", "/books/{id}", audiocore.Listener, m.book)
	r.Handle("GET", "/tracks/{id}/audio", audiocore.Listener, m.audio)
	r.Handle("GET", "/tracks/{id}/delivery", audiocore.Listener, audiocore.NotBuilt)
	r.Handle("GET", "/me/progress/{id}", audiocore.Listener, m.progress)
	r.Handle("PUT", "/me/progress/{id}", audiocore.Listener, m.app.Idempotent(m.putProgress))
}

func (m *Module) MediaKind() string { return audiocore.KindAudiobook }
func (m *Module) ImportLibrary(ctx context.Context, lib string) error {
	return m.Import(ctx, lib)
}

func (m *Module) MediaKinds() []string { return []string{audiocore.KindAudiobook} }

// ResolveMedia resolves an audiobook track ID for an authorized principal.
func (m *Module) ResolveMedia(ctx context.Context, p audiocore.Principal, ref audiocore.MediaRef) (audiocore.MediaFile, error) {
	var title, lib, path, codec, digest string
	var size, mtime, duration int64
	var available bool
	e := m.app.Read().QueryRowContext(ctx, `SELECT b.id,b.library_id,t.path,t.codec,t.digest,t.size,t.mtime_ns,t.duration_ms,t.available FROM tracks t JOIN books b ON b.id=t.book_id
 WHERE t.id=?`, ref.ID).Scan(&title, &lib, &path, &codec, &digest, &size, &mtime, &duration, &available)
	if e != nil {
		return audiocore.MediaFile{}, e
	}
	if !p.CanView(lib, title) {
		return audiocore.MediaFile{}, sql.ErrNoRows
	}
	root := m.app.LibraryRoot(lib, audiocore.KindAudiobook)
	if !available || root == "" {
		return audiocore.MediaFile{}, audiocore.Problem{Status: 409, Code: "media_unavailable"}
	}
	f := audiocore.NewMediaFile(root, path)
	f.Digest, f.Size, f.MTimeNS, f.Codec, f.DurationMS, f.LibraryID, f.Kind = digest, size, mtime, codec, duration, lib, audiocore.KindAudiobook
	f.TitleID = title
	return f, nil
}

func (m *Module) BookmarkSelectors() []string { return nil }
func (m *Module) DeleteBookmark(ctx context.Context, tx *sql.Tx, p audiocore.Principal, id string) (bool, error) {
	var lib, book string
	e := tx.QueryRowContext(ctx, `SELECT b.library_id,b.id FROM bookmarks n JOIN books b ON b.id=n.book_id WHERE `+p.VisibleSQL("b.library_id", "b.id")+` AND n.account_id=? AND n.id=?`, p.VisibleArgs(p.AccountID, id)...).Scan(&lib, &book)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	if e != nil {
		return false, e
	}
	if _, e = tx.ExecContext(ctx, "DELETE FROM bookmarks WHERE account_id=? AND id=?", p.AccountID, id); e != nil {
		return false, e
	}
	return true, m.log.LogChange(ctx, tx, lib, book, p.AccountID, "book_bookmark", id)
}
func (m *Module) CountBookmarks(ctx context.Context, q audiocore.RowQuery, account string) (n int, e error) {
	e = q.QueryRowContext(ctx, "SELECT count(*) FROM bookmarks WHERE account_id=?", account).Scan(&n)
	return
}

func (m *Module) DownloadKinds() []string { return []string{"book"} }

// ExpandDownload lists a granted book's available tracks in play order.
func (m *Module) ExpandDownload(ctx context.Context, p audiocore.Principal, kind, id string) ([]audiocore.MediaRef, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT t.id FROM tracks t JOIN books b ON b.id=t.book_id WHERE `+p.VisibleSQL("b.library_id", "b.id")+` AND b.id=? AND t.available=1 ORDER BY t.ordinal,t.id`, p.VisibleArgs(id)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []audiocore.MediaRef
	for rows.Next() {
		r := audiocore.MediaRef{Kind: audiocore.KindAudiobook}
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
	audiocore.Module
	audiocore.DownloadExpander
	audiocore.ScanImporter
	audiocore.MediaResolver
	audiocore.Searcher
	audiocore.HomeProvider
	audiocore.ContinueProvider
	audiocore.BookmarkProvider
	audiocore.ChangeFeed
	audiocore.ArtworkProvider
	audiocore.ScanReporter
} = (*Module)(nil)

// ScanStatus adds the accepted audiobook manifest's file report codes and
// overflow to core's scan record.
func (m *Module) ScanStatus(ctx context.Context, lib, kind string) (audiocore.ScanStatus, bool, error) {
	var s audiocore.ScanStatus
	var codes string
	e := m.app.Read().QueryRowContext(ctx, "SELECT overflow,error_codes FROM book_scans WHERE library_id=?", lib).Scan(&s.Overflow, &codes)
	if errors.Is(e, sql.ErrNoRows) || kind != audiocore.KindAudiobook {
		return audiocore.ScanStatus{}, false, nil
	}
	if e == nil {
		e = json.Unmarshal([]byte(codes), &s.ErrorCodes)
	}
	return s, e == nil, e
}

// MediaCounts reports per-library book counts for GET /v1/admin/system.
func (m *Module) MediaCounts(ctx context.Context, rd *sql.DB, p audiocore.Principal) ([]audiocore.MediaCount, error) {
	return audiocore.CountRows(ctx, rd, "books", "SELECT library_id,count(*) FROM books WHERE "+p.VisibleSQL("library_id", "NULL")+" GROUP BY library_id", p.VisibleArgs()...)
}
