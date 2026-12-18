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

func (m *Module) Open(app *audiocore.App) error { m.app = app; return m.openSearch() }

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
	var lib, path, codec, digest string
	var size, mtime, duration int64
	var available bool
	e := m.app.Read().QueryRowContext(ctx, `SELECT b.library_id,t.path,t.codec,t.digest,t.size,t.mtime_ns,t.duration_ms,t.available FROM tracks t JOIN books b ON b.id=t.book_id
 JOIN grants g ON g.library_id=b.library_id WHERE t.id=? AND g.account_id=?`, ref.ID, p.AccountID).Scan(&lib, &path, &codec, &digest, &size, &mtime, &duration, &available)
	if e != nil {
		return audiocore.MediaFile{}, e
	}
	root := m.app.C.Libraries[lib]
	if !available || root == "" {
		return audiocore.MediaFile{}, audiocore.Problem{Status: 409, Code: "media_unavailable"}
	}
	f := audiocore.NewMediaFile(root, path)
	f.Digest, f.Size, f.MTimeNS, f.Codec, f.DurationMS, f.LibraryID, f.Kind = digest, size, mtime, codec, duration, lib, audiocore.KindAudiobook
	return f, nil
}

func (m *Module) BookmarkSelectors() []string { return nil }
func (m *Module) DeleteBookmark(ctx context.Context, tx *sql.Tx, p audiocore.Principal, id string) (bool, error) {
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
func (m *Module) CountBookmarks(ctx context.Context, q audiocore.RowQuery, account string) (n int, e error) {
	e = q.QueryRowContext(ctx, "SELECT count(*) FROM bookmarks WHERE account_id=?", account).Scan(&n)
	return
}

func (m *Module) DownloadKinds() []string { return []string{"book"} }

// ExpandDownload lists a granted book's available tracks in play order.
func (m *Module) ExpandDownload(ctx context.Context, p audiocore.Principal, kind, id string) ([]audiocore.MediaRef, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT t.id FROM tracks t JOIN books b ON b.id=t.book_id JOIN grants g ON g.library_id=b.library_id
 WHERE b.id=? AND g.account_id=? AND t.available=1 ORDER BY t.ordinal,t.id`, id, p.AccountID)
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
func (m *Module) MediaCounts(ctx context.Context, rd *sql.DB) ([]audiocore.MediaCount, error) {
	return audiocore.CountRows(ctx, rd, "books", "SELECT library_id,count(*) FROM books GROUP BY library_id")
}
