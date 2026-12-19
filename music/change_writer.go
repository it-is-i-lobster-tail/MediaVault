package music

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"
)

// Keep independent tombstones for each album a track or credit left.
func catalogChange(ctx context.Context, tx *sql.Tx, lib string, gen int64, title, kind, id string) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM music_changes WHERE library_id=? AND title_id=? AND account_id='' AND kind=? AND item_id=?", lib, title, kind, id); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO music_changes(title_id,library_id,kind,item_id,generation,at_ns) VALUES(?,?,?,?,?,?)", title, lib, kind, id, gen, time.Now().UnixNano())
	return err
}

// Capture both sides of a write. A credit can leave its last visible
// album even while it remains in the library.
type creditLink struct {
	kind, id, album, track string
	fields                 creditFields
}
type creditFields struct{ name, sort, mbid string }

func creditLinks(ctx context.Context, tx *sql.Tx, lib string) ([]creditLink, error) {
	rows, err := tx.QueryContext(ctx, `SELECT 'artist',a.id,b.id,'',a.name,a.sort_name,a.mbid
 FROM music_albums b JOIN music_artists a ON a.id=b.artist_id WHERE b.library_id=?1 AND b.available=1
 UNION ALL SELECT 'artist',a.id,t.album_id,t.id,a.name,a.sort_name,a.mbid
 FROM music_tracks t JOIN music_track_artists ta ON ta.track_id=t.id JOIN music_artists a ON a.id=ta.artist_id
 WHERE t.library_id=?1 AND t.available=1
 UNION ALL SELECT 'genre',g.id,t.album_id,t.id,g.name,'',''
 FROM music_tracks t JOIN music_track_genres tg ON tg.track_id=t.id JOIN music_genres g ON g.id=tg.genre_id
 WHERE t.library_id=?1 AND t.available=1`, lib)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var links []creditLink
	for rows.Next() {
		var c creditLink
		if err := rows.Scan(&c.kind, &c.id, &c.album, &c.track, &c.fields.name, &c.fields.sort, &c.fields.mbid); err != nil {
			return nil, err
		}
		links = append(links, c)
	}
	return links, rows.Err()
}

func logCredits(ctx context.Context, tx *sql.Tx, lib string, gen int64, before []creditLink, tracks, albums map[string]bool) error {
	after, err := creditLinks(ctx, tx, lib)
	if err != nil {
		return err
	}
	// Counts and artwork depend on visible albums alone. Only a change
	// to the stored credit fields reaches otherwise unchanged albums.
	for _, kind := range []string{"artist", "genre"} {
		old := map[string]creditFields{}
		for _, c := range before {
			if c.kind == kind {
				old[c.id] = c.fields
			}
		}
		changed := map[string]bool{}
		for _, c := range after {
			if prior, ok := old[c.id]; c.kind == kind && ok && prior != c.fields {
				changed[c.id] = true
			}
		}
		touched := map[string]map[string]bool{}
		for _, links := range [][]creditLink{before, after} {
			for _, c := range links {
				if c.kind != kind || !(changed[c.id] || tracks[c.track] || albums[c.album]) {
					continue
				}
				if touched[c.id] == nil {
					touched[c.id] = map[string]bool{"": true}
				}
				touched[c.id][c.album] = true
			}
		}
		// Fetch holders of the affected artists in one query.
		ids := sortedKeys(touched)
		holders := map[string][]string{}
		if kind == "artist" && len(touched) > 0 {
			raw, _ := json.Marshal(ids) // []string always marshals
			rows, err := tx.QueryContext(ctx, `SELECT item_id,account_id FROM music_favourites
 WHERE kind='artist' AND item_id IN (SELECT value FROM json_each(?)) ORDER BY item_id,account_id`, string(raw))
			if err != nil {
				return err
			}
			for rows.Next() {
				var id, account string
				if err := rows.Scan(&id, &account); err != nil {
					rows.Close()
					return err
				}
				holders[id] = append(holders[id], account)
			}
			rows.Close()
			if err := rows.Err(); err != nil {
				return err
			}
		}
		for _, id := range ids {
			for _, album := range sortedKeys(touched[id]) {
				if err := catalogChange(ctx, tx, lib, gen, album, kind, id); err != nil {
					return err
				}
				if album != "" {
					for _, account := range holders[id] {
						if err := accountChange(ctx, tx, account, "favourite", "artist:"+id, lib, album); err != nil {
							return err
						}
					}
				}
			}
		}
	}
	return nil
}

// trackMoved records the item leaving a title and the account objects
// that refer to it. For a link, capture references before merging the ids.
func trackMoved(ctx context.Context, tx *sql.Tx, lib string, gen int64, from, into, previous, current string) error {
	if err := catalogChange(ctx, tx, lib, gen, previous, "music_track", from); err != nil {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT account_id,'favourite','music_track:'||item_id FROM music_favourites WHERE kind='music_track' AND item_id=?1
 UNION SELECT p.account_id,'playlist',p.id FROM music_playlist_entries e JOIN music_playlists p ON p.id=e.playlist_id WHERE e.track_id=?1`, from)
	if err != nil {
		return err
	}
	type ref struct{ account, kind, id string }
	var refs []ref
	for rows.Next() {
		var r ref
		if err := rows.Scan(&r.account, &r.kind, &r.id); err != nil {
			rows.Close()
			return err
		}
		refs = append(refs, r)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, r := range refs {
		if r.kind == "favourite" {
			if err := accountChange(ctx, tx, r.account, r.kind, r.id, lib, previous); err != nil {
				return err
			}
			if err := accountChange(ctx, tx, r.account, r.kind, "music_track:"+into, lib, current); err != nil {
				return err
			}
			continue
		}
		if err := logAccount(ctx, tx, r.account, r.kind, r.id); err != nil {
			return err
		}
	}
	return nil
}
