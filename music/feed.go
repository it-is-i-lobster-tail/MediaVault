package music

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// The change feed. A cursor records the log position S processed for the
// set G of libraries fully synced at S, plus an optional snapshot in
// progress. Each call first follows grant changes: a library in G that the
// account lost is paged out as removals (a "del" snapshot) and a newly
// granted library is paged in as upserts (an "add" snapshot); then the log
// after S is replayed for G. Every emitted item is resolved against the
// account's current grants: visible items are upserts, others removals, so
// an artist still visible through another library is never removed.

var feedKinds = []string{"artist", "album", "genre", "music_track"}

// accountKinds are the caller's own state, outside any library: playlists
// (the summary; entry changes bump the playlist) and favourites (id
// "<kind>:<item id>"). They are paged in after the first library snapshot
// and again whenever a library snapshot completes, since what they show
// follows the grants; afterwards the log replays the account's own rows.
var accountKinds = []string{"playlist", "favourite"}

type accountSnap struct {
	Kind  int    `json:"k"`
	After string `json:"a"`
}

// logAccount records that the account's (kind, id) changed, replacing its
// older row (items are always resolved to their current state).
func logAccount(ctx context.Context, tx *sql.Tx, account, kind, id string) error {
	if _, e := tx.ExecContext(ctx, "DELETE FROM music_changes WHERE account_id=? AND kind=? AND item_id=?", account, kind, id); e != nil {
		return e
	}
	var title string
	if kind == "favourite" {
		fk, item, _ := strings.Cut(id, ":")
		switch fk {
		case "album":
			title = item
		case "music_track":
			if e := tx.QueryRowContext(ctx, "SELECT album_id FROM music_tracks WHERE id=?", item).Scan(&title); e != nil && !errors.Is(e, sql.ErrNoRows) {
				return e
			}
		}
	}
	_, e := tx.ExecContext(ctx, "INSERT INTO music_changes(title_id,library_id,account_id,kind,item_id,generation,at_ns) VALUES(?,'',?,?,?,0,?)", title, account, kind, id, time.Now().UnixNano())
	return e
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

// resolveAccount turns playlist and favourite ids into upserts or
// deletions ("deleted"). A favourite of an item the account cannot see
// (its library is not granted) is a deletion with "access_revoked".
func (m *Module) resolveAccount(ctx context.Context, q querier, p audiocore.Principal, kind string, ids []string, reason string) ([]audiocore.Change, error) {
	out := make([]audiocore.Change, 0, len(ids))
	for _, id := range ids {
		c := audiocore.Change{Kind: kind, ID: id, Reason: reason}
		switch kind {
		case "playlist":
			v, e := m.loadPlaylist(ctx, q, p, id)
			if errors.Is(e, sql.ErrNoRows) || errors.Is(e, audiocore.ErrNotFound) {
				c.Removed, c.Reason = true, "deleted"
				break
			}
			if e != nil {
				return nil, e
			}
			v.Entries = nil
			c.Item = audiocore.Wrap("playlist", "playlist", v)
		case "favourite":
			fk, item, _ := strings.Cut(id, ":")
			var ns int64
			e := q.QueryRowContext(ctx, "SELECT created_ns FROM music_favourites WHERE account_id=? AND kind=? AND item_id=?", p.AccountID, fk, item).Scan(&ns)
			if errors.Is(e, sql.ErrNoRows) {
				c.Removed, c.Reason = true, "deleted"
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
				c.Removed, c.Reason = true, "access_revoked"
				break
			}
			c.Member = "favourite"
			c.Item = map[string]any{"kind": fk, "id": item, "favourited_at": audiocore.Timestamp(ns), "item": items[item]}
		}
		out = append(out, c)
	}
	return out, nil
}

type snapshot struct {
	Library string `json:"l"`
	Mode    string `json:"m"` // "add" or "del"
	Kind    int    `json:"k"`
	After   string `json:"a"`
}

type feedCursor struct {
	Seq    int64    `json:"s"`
	Synced []string `json:"g"`
	// All: Synced is the outer sync cursor's grant list (audiocore.CompactSynced).
	All  bool         `json:"a,omitempty"`
	Snap *snapshot    `json:"p,omitempty"`
	Acct *accountSnap `json:"u,omitempty"`
}

func decodeFeed(ctx context.Context, raw string) (feedCursor, error) {
	var c feedCursor
	b, e := base64.RawURLEncoding.DecodeString(raw)
	if e != nil || audiocore.Decode(strings.NewReader(string(b)), &c, int64(len(b))) != nil || c.Seq < 0 || c.Synced == nil {
		return c, audiocore.ErrCursorExpired
	}
	var ok bool
	if c.Synced, ok = audiocore.ExpandSynced(ctx, c.Synced, c.All); !ok {
		return c, audiocore.ErrCursorExpired
	}
	c.All = false
	if a := c.Acct; a != nil && (a.Kind < 0 || a.Kind >= len(accountKinds) || len(a.After) > 80) {
		return c, audiocore.ErrCursorExpired
	}
	if s := c.Snap; s != nil && (s.Mode != "add" && s.Mode != "del" || s.Kind < 0 || s.Kind >= len(feedKinds) || (s.After != "" && !audiocore.ValidID(s.After))) {
		return c, audiocore.ErrCursorExpired
	}
	return c, nil
}

// snapshotIDs pages IDs of one kind belonging to a library: visible items
// for "add", every item that ever belonged for "del".
func snapshotIDs(ctx context.Context, q querier, lib, kind, mode, after string, limit int) ([]string, error) {
	avail := " AND t.available=1"
	albumAvail := " AND al.available=1"
	if mode == "del" {
		avail, albumAvail = "", ""
	}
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
		if mode == "add" && !strings.HasPrefix(lib, "t-") {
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

// resolve turns (kind, id) pairs into upserts or removals for p.
func (m *Module) resolve(ctx context.Context, q querier, p audiocore.Principal, kind string, ids []string, reason string, removedReason string) ([]audiocore.Change, error) {
	items, e := m.items(ctx, q, p, kind, ids)
	if e != nil {
		return nil, e
	}
	out := make([]audiocore.Change, 0, len(ids))
	for _, id := range ids {
		c := audiocore.Change{Kind: kind, ID: id, Item: items[id], Reason: reason}
		if c.Item == nil {
			c.Removed, c.Reason = true, removedReason
		}
		out = append(out, c)
	}
	return out, nil
}

// ChangesSince implements audiocore.ChangeFeed for artists, albums, genres,
// music tracks, and the caller's playlists and favourites.
func (m *Module) ChangesSince(ctx context.Context, p audiocore.Principal, raw string, limit int) ([]audiocore.Change, string, bool, error) {
	tx, e := m.app.ReadTx(ctx)
	if e != nil {
		return nil, "", false, e
	}
	defer tx.Rollback()
	maxSeq, pruned, e := m.app.FeedHead(ctx, tx, "music_changes", p.AccountID)
	if e != nil {
		return nil, "", false, e
	}
	c := feedCursor{Seq: maxSeq, Synced: []string{}, Acct: &accountSnap{}}
	if raw != "" {
		if c, e = decodeFeed(ctx, raw); e != nil {
			return nil, "", false, e
		}
		if c.Seq < pruned || c.Seq > maxSeq {
			return nil, "", false, audiocore.ErrCursorExpired
		}
	}
	granted, e := m.app.FeedScopes(ctx, tx, p, "SELECT library_id FROM music_albums WHERE id=?")
	if e != nil {
		return nil, "", false, e
	}
	out := []audiocore.Change{}
	more := false
	for len(out) < limit {
		room := limit - len(out)
		if s := c.Snap; s != nil {
			in := slices.Contains(granted, s.Library)
			if (s.Mode == "add") != in {
				// Access changed mid-snapshot: an interrupted add is
				// treated as synced so the revoke pass removes what was
				// sent; an interrupted removal restarts as an add.
				if s.Mode == "add" {
					c.Synced = append(c.Synced, s.Library)
				}
				c.Snap = nil
				continue
			}
			kind := feedKinds[s.Kind]
			var ids []string
			if s.Mode == "del" {
				ids, e = audiocore.SeenIDs(ctx, tx, p, s.Library, kind, s.After, room)
			} else {
				ids, e = snapshotIDs(ctx, tx, s.Library, kind, s.Mode, s.After, room)
			}
			if e != nil {
				return nil, "", false, e
			}
			reason, gone := "access_granted", "deleted"
			if s.Mode == "del" {
				reason, gone = "changed", "access_revoked"
			}
			changes, e := m.resolve(ctx, tx, p, kind, ids, reason, gone)
			if e != nil {
				return nil, "", false, e
			}
			for i := range changes {
				changes[i].Scope = s.Library
			}
			out = append(out, changes...)
			if len(ids) == room {
				s.After = ids[len(ids)-1]
				continue
			}
			s.Kind, s.After = s.Kind+1, ""
			if s.Kind == len(feedKinds) {
				if s.Mode == "add" {
					c.Synced = append(c.Synced, s.Library)
				} else {
					c.Synced = slices.DeleteFunc(c.Synced, func(l string) bool { return l == s.Library })
				}
				slices.Sort(c.Synced)
				c.Snap = nil
				// What playlists and favourites show follows the grants.
				c.Acct = &accountSnap{}
			}
			continue
		}
		if i := slices.IndexFunc(c.Synced, func(l string) bool { return !slices.Contains(granted, l) }); i >= 0 {
			c.Snap = &snapshot{Library: c.Synced[i], Mode: "del"}
			continue
		}
		if i := slices.IndexFunc(granted, func(l string) bool { return !slices.Contains(c.Synced, l) }); i >= 0 {
			c.Snap = &snapshot{Library: granted[i], Mode: "add"}
			continue
		}
		if a := c.Acct; a != nil {
			kind := accountKinds[a.Kind]
			ids, e := accountIDs(ctx, tx, p, kind, a.After, room)
			if e != nil {
				return nil, "", false, e
			}
			changes, e := m.resolveAccount(ctx, tx, p, kind, ids, "changed")
			if e != nil {
				return nil, "", false, e
			}
			out = append(out, changes...)
			if len(ids) == room {
				a.After = ids[len(ids)-1]
				continue
			}
			if a.Kind++; a.Kind == len(accountKinds) {
				c.Acct = nil
			} else {
				a.After = ""
			}
			continue
		}
		// Catalog rows of the synced libraries and the account's own rows.
		visible := p.VisibleAfter(3, "library_id", "title_id")
		// A shared credit may disappear from its last visible album. Include
		// previous upserts as well as current membership before applying LIMIT.
		if len(p.Scope.View.Titles) > 0 {
			visible = "(" + visible + ` OR (kind IN ('artist','genre') AND (EXISTS(SELECT 1 FROM audio_sync_seen v WHERE v.account_id=?2 AND v.kind=c.kind AND v.item_id=c.item_id) OR EXISTS(` + creditTitles(p, "", 3) + `))))`
		}
		rows, e := tx.QueryContext(ctx, "SELECT seq,kind,item_id,account_id<>'',library_id,title_id FROM music_changes c WHERE seq>?1 AND ((account_id='' AND "+visible+") OR account_id=?2) ORDER BY seq LIMIT ?3", append([]any{c.Seq, p.AccountID, room}, p.VisibleArgs()...)...)
		if e != nil {
			return nil, "", false, e
		}
		type entry struct {
			kind, id, lib, title string
			own                  bool
		}
		var page []entry
		last := c.Seq
		for rows.Next() {
			var x entry
			if e = rows.Scan(&last, &x.kind, &x.id, &x.own, &x.lib, &x.title); e != nil {
				rows.Close()
				return nil, "", false, e
			}
			page = append(page, x)
		}
		rows.Close()
		if len(page) == 0 {
			c.Seq = maxSeq
			break
		}
		c.Seq = last
		for _, x := range page {
			resolve := m.resolve
			if x.own {
				resolve = func(ctx context.Context, q querier, p audiocore.Principal, kind string, ids []string, reason, _ string) ([]audiocore.Change, error) {
					return m.resolveAccount(ctx, q, p, kind, ids, reason)
				}
			}
			changes, e := resolve(ctx, tx, p, x.kind, []string{x.id}, "changed", "deleted")
			if e != nil {
				return nil, "", false, e
			}
			for i := range changes {
				scope := x.lib
				if x.title != "" && !p.CanView(scope, "") {
					scope = "t-" + x.title
				}
				changes[i].Scope = scope
				if !changes[i].Removed && (x.kind == "artist" || x.kind == "genre") && len(p.Scope.View.Titles) > 0 {
					rows, err := tx.QueryContext(ctx, "WITH c AS (SELECT CAST(? AS TEXT) AS kind,CAST(? AS TEXT) AS item_id) "+creditTitles(p, " CROSS JOIN c", 2), append([]any{x.kind, x.id}, p.VisibleArgs()...)...)
					if err != nil {
						return nil, "", false, err
					}
					for rows.Next() {
						var album string
						if err = rows.Scan(&album); err != nil {
							rows.Close()
							return nil, "", false, err
						}
						if slices.Contains(p.Scope.View.Titles, album) {
							changes[i].Also = append(changes[i].Also, "t-"+album)
						}
					}
					rows.Close()
					if err = rows.Err(); err != nil {
						return nil, "", false, err
					}
				}
			}
			out = append(out, changes...)
		}
		if len(page) < room {
			c.Seq = max(c.Seq, maxSeq)
			break
		}
	}
	if len(out) >= limit {
		more = true
	}
	for i := range out {
		out[i].Generation = c.Seq
	}
	c.Synced, c.All = audiocore.CompactSynced(ctx, c.Synced)
	b, _ := json.Marshal(c)
	return out, base64.RawURLEncoding.EncodeToString(b), more, nil
}

// creditTitles returns the visible albums of a changed artist or genre.
// c is the music_changes row, or a single bound credit.
func creditTitles(p audiocore.Principal, join string, n int) string {
	return `SELECT al.id FROM music_albums al` + join + ` WHERE c.kind='artist' AND al.artist_id=c.item_id AND al.available=1 AND ` + p.VisibleAfter(n, "al.library_id", "al.id") + `
 UNION SELECT t.album_id FROM music_tracks t` + join + ` WHERE t.available=1 AND ` + p.VisibleAfter(n, "t.library_id", "t.album_id") + ` AND (
 (c.kind='artist' AND EXISTS(SELECT 1 FROM music_track_artists a WHERE a.track_id=t.id AND a.artist_id=c.item_id))
 OR (c.kind='genre' AND EXISTS(SELECT 1 FROM music_track_genres g WHERE g.track_id=t.id AND g.genre_id=c.item_id)))`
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
