package audiobook

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

type principal = audiocore.Principal

var invalid = audiocore.ErrInvalid

// BookView is the contract's Book (BookDetail when Tracks is set).
// DurationMS and TrackCount cover the available tracks: the book a client
// plays as one sequence.
type BookView struct {
	ID         string      `json:"id"`
	LibraryID  string      `json:"library_id"`
	Title      string      `json:"title"`
	Author     string      `json:"author"`
	Narrator   string      `json:"narrator"`
	Series     string      `json:"series"`
	Available  bool        `json:"available"`
	Artwork    *string     `json:"artwork_hash"`
	DurationMS int64       `json:"duration_ms"`
	TrackCount int         `json:"track_count"`
	Tracks     []TrackView `json:"tracks,omitempty"`
	addedNS    int64
}

// TrackView is the contract's BookTrack. Index (0-based play position) and
// StartMS (offset of the track's start in the book) are set on available
// tracks only; chapter times stay relative to the track.
type TrackView struct {
	ID        string          `json:"id"`
	Index     *int            `json:"index,omitempty"`
	StartMS   *int64          `json:"start_ms,omitempty"`
	Codec     string          `json:"codec"`
	Duration  int64           `json:"duration_ms"`
	Revision  string          `json:"media_revision"`
	Available bool            `json:"available"`
	Chapters  json.RawMessage `json:"chapters"`
}

const bookCols = `b.id,b.library_id,b.title,b.author,b.narrator,b.series,b.available,b.artwork,
 (SELECT count(*) FROM tracks t WHERE t.book_id=b.id AND t.available=1),(SELECT coalesce(sum(t.duration_ms),0) FROM tracks t WHERE t.book_id=b.id AND t.available=1)`

func readBook(row interface{ Scan(...any) error }, added bool) (v BookView, e error) {
	var art string
	dest := []any{&v.ID, &v.LibraryID, &v.Title, &v.Author, &v.Narrator, &v.Series, &v.Available, &art, &v.TrackCount, &v.DurationMS}
	if added {
		dest = append(dest, &v.addedNS)
	}
	if e = row.Scan(dest...); e == nil && art != "" {
		v.Artwork = &art
	}
	return
}
func (m *Module) books(w http.ResponseWriter, r *http.Request, p principal) error {
	qvals, e := audiocore.StrictQuery(r.URL.RawQuery, "q", "library", "cursor", "limit")
	if e != nil {
		return invalid
	}
	q, lib, cursor := qvals.Get("q"), qvals.Get("library"), qvals.Get("cursor")
	if len(q) > 200 || (lib != "" && !audiocore.LabelPattern.MatchString(lib)) || (cursor != "" && !audiocore.ValidID(cursor)) {
		return invalid
	}
	lim := 50
	if s := qvals.Get("limit"); s != "" {
		v, e := strconv.Atoi(s)
		if e != nil || v < 1 || v > 100 {
			return invalid
		}
		lim = v
	}
	query := `SELECT ` + bookCols + ` FROM books b WHERE ` + p.VisibleSQL("b.library_id", "b.id") + ` AND CAST(? AS TEXT) IS NOT NULL AND b.id>? AND (?='' OR b.library_id=?)`
	args := []any{p.AccountID, cursor, lib, lib}
	if strings.TrimSpace(q) != "" {
		// The index holds available books only; the database re-checks
		// availability and grants for a hit the feeder has not caught up
		// with.
		if e = m.searchReady(); e != nil {
			return e
		}
		libs, e := m.grantedLibraries(r.Context(), p, lib)
		if e != nil {
			return e
		}
		ids := []string{}
		if len(libs) > 0 {
			ids = m.matchingBooks(q, libs, cursor)
		}
		if len(ids) == 0 {
			audiocore.JSON(w, 200, map[string]any{"books": []BookView{}, "next_cursor": ""})
			return nil
		}
		in, idArgs := inList(ids)
		query += ` AND b.available=1 AND b.id IN (` + in + `)`
		args = append(args, idArgs...)
	}
	query += " ORDER BY b.id LIMIT ?"
	rows, e := m.app.Read().QueryContext(r.Context(), query, append(args, lim+1)...)
	if e != nil {
		return e
	}
	defer rows.Close()
	out := []BookView{}
	for rows.Next() {
		v, e := readBook(rows, false)
		if e != nil {
			return e
		}
		out = append(out, v)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	next := ""
	if len(out) > lim {
		out = out[:lim]
		next = out[len(out)-1].ID
	}
	audiocore.JSON(w, 200, map[string]any{"books": out, "next_cursor": next})
	return nil
}
func (m *Module) book(w http.ResponseWriter, r *http.Request, p principal) error {
	ctx := r.Context()
	tx, e := m.app.ReadTx(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	v, e := readBook(tx.QueryRowContext(ctx, `SELECT `+bookCols+` FROM books b WHERE `+p.VisibleSQL("b.library_id", "b.id")+` AND CAST(? AS TEXT) IS NOT NULL AND b.id=?`, p.AccountID, r.PathValue("id")), false)
	if e != nil {
		return e
	}
	rows, e := tx.QueryContext(ctx, `SELECT id,codec,duration_ms,digest,available,chapters FROM tracks WHERE book_id=? ORDER BY available DESC,ordinal,id`, v.ID)
	if e != nil {
		return e
	}
	for rows.Next() {
		var t TrackView
		if e = rows.Scan(&t.ID, &t.Codec, &t.Duration, &t.Revision, &t.Available, &t.Chapters); e != nil {
			rows.Close()
			return e
		}
		v.Tracks = append(v.Tracks, t)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	if e = tx.Commit(); e != nil {
		return e
	}
	sequence(v.Tracks)
	audiocore.JSON(w, 200, v)
	return nil
}

type Position struct {
	TrackID       string `json:"track_id"`
	MS            int64  `json:"position_ms"`
	MediaRevision string `json:"media_revision"`
	Completed     bool   `json:"completed"`
	Revision      string `json:"revision,omitempty"`
}

func validatePosition(ctx context.Context, q audiocore.RowQuery, p principal, book string, v Position) error {
	var d string
	var dur int64
	var available bool
	if e := q.QueryRowContext(ctx, `SELECT t.digest,t.duration_ms,t.available FROM tracks t JOIN books b ON b.id=t.book_id WHERE `+p.VisibleSQL("b.library_id", "b.id")+` AND CAST(? AS TEXT) IS NOT NULL AND b.id=? AND t.id=?`, p.AccountID, book, v.TrackID).Scan(&d, &dur, &available); e != nil {
		return e
	}
	if !available || d != v.MediaRevision {
		return audiocore.Problem{Status: 409, Code: "media_revision_changed"}
	}
	if v.MS < 0 || v.MS > dur || v.Revision != "" {
		return invalid
	}
	return nil
}
func (m *Module) progress(w http.ResponseWriter, r *http.Request, p principal) error {
	v := Position{}
	e := m.app.Read().QueryRowContext(r.Context(), `SELECT p.track_id,p.position_ms,p.media_revision,p.completed,p.revision FROM progress p JOIN books b ON b.id=p.book_id
 JOIN (SELECT 1 AS ok) scope_filter ON `+p.VisibleSQL("b.library_id", "b.id")+` WHERE p.account_id=? AND p.book_id=?`, p.AccountID, r.PathValue("id")).Scan(&v.TrackID, &v.MS, &v.MediaRevision, &v.Completed, &v.Revision)
	if e != nil {
		return e
	}
	w.Header().Set("ETag", httprange.ETag(v.Revision))
	audiocore.JSON(w, 200, v)
	return nil
}
func (m *Module) putProgress(w http.ResponseWriter, r *http.Request, p principal) error {
	// Preconditions first: a missing one is 428 whatever the body.
	ctx, book := r.Context(), r.PathValue("id")
	match, none := r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
	if match == "" && none == "" {
		return audiocore.Problem{Status: 428, Code: "precondition_required"}
	}
	if (match != "" && none != "") || (none != "" && none != "*") || (match != "" && (len(match) != 34 || match[0] != '"' || match[33] != '"' || !audiocore.ValidID(match[1:33]))) {
		return invalid
	}
	var v Position
	if e := audiocore.DecodeBody(r, &v); e != nil {
		return e
	}
	next := audiocore.NewID()
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		if e := validatePosition(ctx, tx, p, book, v); e != nil {
			return e
		}
		var res sql.Result
		var e error
		if none == "*" {
			res, e = tx.ExecContext(ctx, `INSERT INTO progress VALUES(?,?,?,?,?,?,?,?) ON CONFLICT(account_id,book_id) DO NOTHING`,
				p.AccountID, book, v.TrackID, v.MS, v.MediaRevision, v.Completed, next, time.Now().UnixNano())
		} else {
			res, e = tx.ExecContext(ctx, `UPDATE progress SET track_id=?,position_ms=?,media_revision=?,completed=?,revision=?,updated=?
    WHERE account_id=? AND book_id=? AND revision=?`,
				v.TrackID, v.MS, v.MediaRevision, v.Completed, next, time.Now().UnixNano(), p.AccountID, book, match[1:33])
		}
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			m.app.Metrics.Conflicts.Add(1)
			return audiocore.Problem{Status: 412, Code: "stale_revision"}
		}
		return m.logState(ctx, tx, p.AccountID, "book_progress", book, book)
	})
	if e != nil {
		return e
	}
	v.Revision = next
	w.Header().Set("ETag", httprange.ETag(next))
	audiocore.JSON(w, 200, v)
	return nil
}

// Continue is the "books" member of GET /v1/me/continue.
func (m *Module) Continue(ctx context.Context, p principal) (string, any, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT p.book_id,b.title,p.track_id,p.position_ms,p.media_revision,p.revision,t.available,t.chapters
 FROM progress p JOIN books b ON p.book_id=b.id JOIN tracks t ON t.id=p.track_id
 JOIN (SELECT 1 AS ok) scope_filter ON `+p.VisibleSQL("b.library_id", "b.id")+`
 WHERE p.account_id=? AND p.completed=0 ORDER BY p.updated DESC LIMIT 100`, p.AccountID)
	if e != nil {
		return "", nil, e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var b, title string
		var v Position
		var avail bool
		var raw []byte
		if e = rows.Scan(&b, &title, &v.TrackID, &v.MS, &v.MediaRevision, &v.Revision, &avail, &raw); e != nil {
			return "", nil, e
		}
		var chapters []struct {
			Title string `json:"title"`
			Start int64  `json:"start_ms"`
			End   int64  `json:"end_ms"`
		}
		_ = json.Unmarshal(raw, &chapters)
		chapter := ""
		for _, c := range chapters {
			if v.MS >= c.Start && v.MS < c.End {
				chapter = c.Title
				break
			}
		}
		out = append(out, map[string]any{"book_id": b, "title": title, "position": v, "available": avail, "chapter": chapter})
	}
	if e = rows.Err(); e != nil {
		return "", nil, e
	}
	return "books", out, nil
}

type bookmark struct {
	ID     string `json:"id,omitempty"`
	BookID string `json:"book_id"`
	// Episode members belong to the podcast module; core dispatches non-empty
	// ones there, so here they are only accepted empty (the baseline union body).
	EpisodeID string `json:"episode_id,omitempty"`
	EditionID string `json:"edition_id,omitempty"`
	Label     string `json:"label"`
	Position
}

// ListBookmarks is the "bookmarks" member of GET /v1/me/bookmarks, in
// creation order (created_seq is a per-table counter assigned on insert).
func (m *Module) ListBookmarks(ctx context.Context, p principal) (string, any, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT n.id,n.book_id,n.label,n.track_id,n.position_ms,n.media_revision FROM bookmarks n JOIN books b ON n.book_id=b.id
 JOIN (SELECT 1 AS ok) scope_filter ON `+p.VisibleSQL("b.library_id", "b.id")+` WHERE n.account_id=? ORDER BY n.created_seq,n.id LIMIT 500`, p.AccountID)
	if e != nil {
		return "", nil, e
	}
	defer rows.Close()
	out := []bookmark{}
	for rows.Next() {
		var v bookmark
		if e = rows.Scan(&v.ID, &v.BookID, &v.Label, &v.TrackID, &v.MS, &v.MediaRevision); e != nil {
			return "", nil, e
		}
		out = append(out, v)
	}
	if e = rows.Err(); e != nil {
		return "", nil, e
	}
	return "bookmarks", out, nil
}
func (m *Module) AddBookmark(w http.ResponseWriter, r *http.Request, p principal, raw []byte) error {
	var v bookmark
	if e := audiocore.Decode(strings.NewReader(string(raw)), &v, 16<<10); e != nil {
		return invalid
	}
	if strings.TrimSpace(v.Label) == "" || len(v.Label) > 200 || v.ID != "" || v.Completed || v.EpisodeID != "" || v.EditionID != "" {
		return invalid
	}
	v.ID = audiocore.NewID()
	ctx := r.Context()
	return m.app.WriteCreation(ctx, w, m.Name(), v.ID, func(tx *sql.Tx, w http.ResponseWriter) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		if e := validatePosition(ctx, tx, p, v.BookID, v.Position); e != nil {
			return e
		}
		// The 500 limit applies per kind (podcast bookmarks count separately).
		n, e := m.CountBookmarks(ctx, tx, p.AccountID)
		if e != nil {
			return e
		}
		if n >= 500 {
			return audiocore.Problem{Status: 409, Code: "bookmark_limit"}
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO bookmarks(id,account_id,book_id,track_id,position_ms,media_revision,label,created_seq)
 SELECT ?,?,?,?,?,?,?,coalesce(max(created_seq),0)+1 FROM bookmarks`, v.ID, p.AccountID, v.BookID, v.TrackID, v.MS, v.MediaRevision, v.Label); e != nil {
			return e
		}
		if err := m.logState(ctx, tx, p.AccountID, "book_bookmark", v.BookID, v.ID); err != nil {
			return err
		}
		audiocore.JSON(w, 201, v)
		return nil
	})
}

func (m *Module) audio(w http.ResponseWriter, r *http.Request, p principal) error {
	if audiocore.ProfileRequested(r) {
		return m.app.ServeProfile(w, r, p, audiocore.MediaRef{Kind: audiocore.KindAudiobook, ID: r.PathValue("id")})
	}
	return m.app.ServeAudio(w, r, p, func(ctx context.Context, p audiocore.Principal) (audiocore.Stream, error) {
		var lib, path, codec, digest string
		var size, mtime int64
		var available bool
		e := m.app.Read().QueryRowContext(ctx, `SELECT b.library_id,t.path,t.codec,t.digest,t.size,t.mtime_ns,t.available FROM tracks t JOIN books b ON b.id=t.book_id
 WHERE `+p.VisibleSQL("b.library_id", "b.id")+` AND t.id=? AND CAST(? AS TEXT) IS NOT NULL`, r.PathValue("id"), p.AccountID).Scan(&lib, &path, &codec, &digest, &size, &mtime, &available)
		if e != nil {
			return audiocore.Stream{}, e
		}
		if !available || m.app.LibraryRoot(lib, audiocore.KindAudiobook) == "" {
			return audiocore.Stream{}, audiocore.Problem{Status: 409, Code: "media_unavailable"}
		}
		return audiocore.Stream{Root: m.app.LibraryRoot(lib, audiocore.KindAudiobook), Path: path, Digest: digest, Codec: codec, Size: size, MTimeNS: mtime,
			RootFailed: audiocore.Problem{Status: 409, Code: "media_unavailable"}, OpenFailed: audiocore.Problem{Status: 409, Code: "media_revision_changed"}}, nil
	})
}

// ReplayCreation rechecks the library grant so a historic receipt cannot
// disclose a bookmark after access to its library is removed.
func (m *Module) ReplayCreation(ctx context.Context, tx *sql.Tx, w http.ResponseWriter, p audiocore.Principal, id string) error {
	var v bookmark
	var granted bool
	err := tx.QueryRowContext(ctx, "SELECT n.id,n.book_id,n.label,n.track_id,n.position_ms,n.media_revision,"+p.VisibleSQL("b.library_id", "b.id")+" FROM bookmarks n JOIN books b ON n.book_id=b.id  WHERE n.account_id=? AND n.id=?", p.AccountID, id).Scan(&v.ID, &v.BookID, &v.Label, &v.TrackID, &v.MS, &v.MediaRevision, &granted)
	if err != nil {
		return err
	}
	if !granted {
		return audiocore.ErrNotFound
	}
	audiocore.JSON(w, 201, v)
	return nil
}
