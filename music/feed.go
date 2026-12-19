package music

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

var feedKinds = []string{"artist", "album", "genre", "music_track"}

// logAccount records that the account's (kind, id) changed, replacing its
// older row (items are always resolved to their current state).
func logAccount(ctx context.Context, tx *sql.Tx, account, kind, id string) error {
	if kind != "favourite" {
		return accountChange(ctx, tx, account, kind, id, "", "")
	}
	fk, item, _ := strings.Cut(id, ":")
	var query string
	switch fk {
	case "album":
		query = "SELECT library_id,id FROM music_albums WHERE id=?"
	case "music_track":
		query = "SELECT library_id,album_id FROM music_tracks WHERE id=?"
	case "artist":
		query = `SELECT library_id,id FROM music_albums WHERE artist_id=?1 AND available=1
      UNION SELECT t.library_id,t.album_id FROM music_tracks t JOIN music_track_artists a ON a.track_id=t.id WHERE a.artist_id=?1 AND t.available=1`
	default:
		return audiocore.ErrInvalid
	}
	rows, err := tx.QueryContext(ctx, query, item)
	if err != nil {
		return err
	}
	var audiences [][2]string
	for rows.Next() {
		var pair [2]string
		if err = rows.Scan(&pair[0], &pair[1]); err != nil {
			rows.Close()
			return err
		}
		audiences = append(audiences, pair)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	for _, pair := range audiences {
		if err = accountChange(ctx, tx, account, kind, id, pair[0], pair[1]); err != nil {
			return err
		}
	}
	return nil
}

func accountChange(ctx context.Context, tx *sql.Tx, account, kind, id, lib, title string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM music_changes WHERE account_id=? AND title_id=? AND kind=? AND item_id=? AND library_id=?", account, title, kind, id, lib); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO music_changes(title_id,library_id,account_id,kind,item_id,generation,at_ns) VALUES(?,?,?,?,?,0,?)", title, lib, account, kind, id, time.Now().UnixNano())
	return err
}

// accountIDs pages the account's playlists or favourites after after.
func accountIDs(ctx context.Context, q querier, p audiocore.Principal, kind, after string, limit int) ([]string, error) {
	query := "SELECT id FROM music_playlists WHERE account_id=?1 AND id>?2 ORDER BY id LIMIT ?3"
	if kind == "favourite" {
		query = "SELECT kind||':'||item_id k FROM music_favourites WHERE account_id=?1 AND kind||':'||item_id>?2 ORDER BY k LIMIT ?3"
	}
	rows, e := q.QueryContext(ctx, query, p.AccountID, after, limit)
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

func (m *Module) resolveChanges(ctx context.Context, q audiocore.RowQueries, p audiocore.Principal, kind string, ids []string) (map[string]any, error) {
	if kind != "playlist" && kind != "favourite" {
		return m.items(ctx, q, p, kind, ids)
	}
	out := map[string]any{}
	for _, id := range ids {
		switch kind {
		case "playlist":
			v, e := m.loadPlaylist(ctx, q, p, id)
			if errors.Is(e, sql.ErrNoRows) || errors.Is(e, audiocore.ErrNotFound) {
				break
			}
			if e != nil {
				return nil, e
			}
			v.Entries = nil
			out[id] = audiocore.Wrap("playlist", "playlist", v)
		case "favourite":
			fk, item, _ := strings.Cut(id, ":")
			var ns int64
			e := q.QueryRowContext(ctx, "SELECT created_ns FROM music_favourites WHERE account_id=? AND kind=? AND item_id=?", p.AccountID, fk, item).Scan(&ns)
			if errors.Is(e, sql.ErrNoRows) {
				break
			}
			if e != nil {
				return nil, e
			}
			items, e := m.itemsWith(ctx, q, p, fk, []string{item}, true)
			if e != nil {
				return nil, e
			}
			if items[item] == nil {
				break
			}
			out[id] = map[string]any{"kind": fk, "id": item, "favourited_at": audiocore.Timestamp(ns), "item": items[item]}
		}
	}
	return out, nil
}

func snapshotIDs(ctx context.Context, q audiocore.RowQueries, p audiocore.Principal, lib, kind, after string, limit int) ([]string, error) {
	if lib == "" {
		return accountIDs(ctx, q, p, kind, after, limit)
	}
	const avail = " AND t.available=1"
	const albumAvail = " AND al.available=1"
	var query string
	switch kind {
	case "music_track":
		query = "SELECT t.id FROM music_tracks t WHERE t.library_id=?1" + avail + " AND t.id>?2 ORDER BY t.id LIMIT ?3"
	case "album":
		query = "SELECT al.id FROM music_albums al WHERE al.library_id=?1" + albumAvail + " AND al.id>?2 ORDER BY al.id LIMIT ?3"
	case "artist":
		// Walk artists in id order and test membership, rather than
		// collecting every credit of the library for each page.
		query = `SELECT a.id FROM music_artists a WHERE a.id>?2 AND (EXISTS(SELECT 1 FROM music_albums al WHERE al.artist_id=a.id AND al.library_id=?1` + albumAvail + `)
 OR EXISTS(SELECT 1 FROM music_track_artists ta JOIN music_tracks t ON t.id=ta.track_id WHERE ta.artist_id=a.id AND t.library_id=?1` + avail + `)) ORDER BY a.id LIMIT ?3`
	case "genre":
		if !strings.HasPrefix(lib, "t-") {
			query = `SELECT genre_id FROM music_genre_stats WHERE library_id=?1 AND genre_id>?2 ORDER BY genre_id LIMIT ?3`
			break
		}
		query = `SELECT DISTINCT tg.genre_id FROM music_track_genres tg JOIN music_tracks t ON t.id=tg.track_id WHERE t.library_id=?1` + avail + ` AND tg.genre_id>?2 ORDER BY tg.genre_id LIMIT ?3`
	}
	if id, ok := strings.CutPrefix(lib, "t-"); ok {
		query = strings.NewReplacer("al.library_id=?1", "al.id=?1", "t.library_id=?1", "t.album_id=?1").Replace(query)
		lib = id
	}
	rows, e := q.QueryContext(ctx, query, lib, after, limit)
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

// ChangesSince sends one library copy per credit to whole-library
// viewers. Per-album copies match only explicit title grants.
func (m *Module) ChangesSince(ctx context.Context, p audiocore.Principal, scopes []string, raw string, limit int) ([]audiocore.Change, string, bool, error) {
	log := audiocore.ChangeLog{Table: "music_changes", Kinds: feedKinds, AccountKinds: []string{"playlist", "favourite"}, Snapshot: snapshotIDs, Resolve: m.resolveChanges,
		CatalogSQL: func(p audiocore.Principal) string {
			return p.VisibleAfter(2, "(CASE WHEN kind IN ('artist','genre') AND title_id<>'' THEN '' ELSE library_id END)", "title_id")
		}}
	return log.ChangesSince(ctx, m.app, p, scopes, raw, limit)
}

// Home lists recently played tracks and recently added albums.
func (m *Module) Home(ctx context.Context, p audiocore.Principal, limit int) ([]audiocore.HomeItem, error) {
	out := []audiocore.HomeItem{}
	// Continue listening: the queue's current track at its position, else
	// the most recent unfinished play.
	q, e := m.readQueue(ctx, m.app.Read(), p)
	if e != nil {
		return nil, e
	}
	resume, pos, at := "", int64(0), int64(0)
	if q.CurrentIndex != nil && q.Revision != "" {
		resume, pos = q.TrackIDs[*q.CurrentIndex], q.PositionMS
		_ = m.app.Read().QueryRowContext(ctx, "SELECT updated_ns FROM music_queues WHERE account_id=?", p.AccountID).Scan(&at)
	} else {
		var done bool
		if m.app.Read().QueryRowContext(ctx, "SELECT track_id,played_ms,completed,started_ns FROM music_plays mp JOIN music_tracks t ON t.id=mp.track_id WHERE "+p.VisibleSQL("t.library_id", "t.album_id")+" AND mp.account_id=? ORDER BY started_ns DESC LIMIT 1", p.VisibleArgs(p.AccountID)...).Scan(&resume, &pos, &done, &at) != nil || done {
			resume = ""
		}
	}
	if resume != "" {
		items, e := m.items(ctx, m.app.Read(), p, "music_track", []string{resume})
		if e != nil {
			return nil, e
		}
		if it, ok := items[resume]; ok {
			t := it.(map[string]any)["track"].(Track)
			pos = min(pos, t.DurationMS)
			out = append(out, audiocore.HomeItem{Kind: "music_track", Section: "continue", ID: resume, Title: t.Title, PositionMS: pos, UpdatedNS: at, Available: true, Item: it, TrackID: resume})
		}
	}
	rows, e := m.app.Read().QueryContext(ctx, `SELECT track_id,max(started_ns) s FROM music_plays mp JOIN music_tracks t ON t.id=mp.track_id WHERE `+p.VisibleSQL("t.library_id", "t.album_id")+` AND mp.account_id=? GROUP BY track_id ORDER BY s DESC LIMIT ?`, p.VisibleArgs(p.AccountID, limit*2)...)
	if e != nil {
		return nil, e
	}
	var ids []string
	when := map[string]int64{}
	for rows.Next() {
		var id string
		var at int64
		if e = rows.Scan(&id, &at); e != nil {
			rows.Close()
			return nil, e
		}
		ids = append(ids, id)
		when[id] = at
	}
	rows.Close()
	items, e := m.items(ctx, m.app.Read(), p, "music_track", ids)
	if e != nil {
		return nil, e
	}
	for _, id := range ids {
		if it, ok := items[id]; ok && len(out) < limit {
			t := it.(map[string]any)["track"].(Track)
			out = append(out, audiocore.HomeItem{Kind: "music_track", Section: "played", ID: id, Title: t.Title, UpdatedNS: when[id], Available: true, Item: it})
		}
	}
	albums, e := loadAlbums(ctx, p, m.app.Read(), "WHERE al.available=1 ORDER BY al.added_ns DESC,al.id LIMIT ?", limit)
	if e != nil {
		return nil, e
	}
	for _, a := range albums {
		var added int64
		_ = m.app.Read().QueryRowContext(ctx, "SELECT added_ns FROM music_albums WHERE id=?", a.ID).Scan(&added)
		out = append(out, audiocore.HomeItem{Kind: "album", Section: "added", ID: a.ID, Title: a.Title, UpdatedNS: added, Available: true, Item: wrapAlbum(a)})
	}
	return out, nil
}

// ArtworkVisible reports whether hash is the artwork of a visible track or album.
func (m *Module) ArtworkVisible(ctx context.Context, p audiocore.Principal, hash string) (bool, error) {
	var one int
	e := m.app.Read().QueryRowContext(ctx, `SELECT 1 WHERE EXISTS(SELECT 1 FROM music_tracks t WHERE `+p.VisibleSQL("t.library_id", "t.album_id")+` AND t.artwork=? AND t.available=1)
 OR EXISTS(SELECT 1 FROM music_albums al WHERE `+p.VisibleSQL("al.library_id", "al.id")+` AND al.artwork=? AND al.available=1)`, p.VisibleArgs(hash, hash)...).Scan(&one)
	if e == sql.ErrNoRows {
		return false, nil
	}
	return e == nil, e
}
