package music

import (
	"context"
	"database/sql"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// DownloadKinds are the music kinds of POST /v1/me/downloads.
func (m *Module) DownloadKinds() []string { return []string{"music_track", "album", "playlist"} }

// ExpandDownload lists the tracks a music download holds, in play order:
// one track; an album's available tracks by disc and number; or the
// account's playlist entries whose tracks are granted and available, first
// occurrence only. A playlist download is a snapshot of the playlist at
// request time: later playlist edits do not change it (the app re-requests).
// Unknown, ungranted or empty items are sql.ErrNoRows.
func (m *Module) ExpandDownload(ctx context.Context, p audiocore.Principal, kind, id string) ([]audiocore.MediaRef, error) {
	var q string
	var args []any
	switch kind {
	case "music_track":
		q = `SELECT t.id FROM music_tracks t WHERE ` + p.VisibleSQL("t.library_id", "t.album_id") + ` AND t.id=? AND CAST(? AS TEXT) IS NOT NULL AND t.available=1`
		args = []any{id, p.AccountID}
	case "album":
		q = `SELECT t.id FROM music_tracks t JOIN music_albums a ON a.id=t.album_id WHERE ` + p.VisibleSQL("a.library_id", "a.id") + ` AND a.id=? AND CAST(? AS TEXT) IS NOT NULL AND t.available=1 ORDER BY t.disc,t.number,t.sort_title,t.id`
		args = []any{id, p.AccountID}
	case "playlist":
		q = `SELECT t.id FROM music_playlist_entries e JOIN music_playlists pl ON pl.id=e.playlist_id JOIN music_tracks t ON t.id=e.track_id
 JOIN (SELECT 1 AS ok) scope_filter ON ` + p.VisibleSQL("t.library_id", "t.album_id") + ` WHERE pl.id=? AND pl.account_id=? AND t.available=1 ORDER BY e.ordinal,e.id`
		args = []any{id, p.AccountID}
	default:
		return nil, sql.ErrNoRows
	}
	rows, e := m.app.Read().QueryContext(ctx, q, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []audiocore.MediaRef
	seen := map[string]bool{}
	for rows.Next() {
		var t string
		if e := rows.Scan(&t); e != nil {
			return nil, e
		}
		if !seen[t] {
			seen[t] = true
			out = append(out, audiocore.MediaRef{Kind: audiocore.KindMusic, ID: t})
		}
	}
	if e := rows.Err(); e != nil {
		return nil, e
	}
	if len(out) == 0 {
		return nil, sql.ErrNoRows
	}
	return out, nil
}
