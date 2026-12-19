package music

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Per-account state is private to the account and revision-checked like the
// podcast queue: writes take If-Match "<revision>" (or If-None-Match: * to
// create a queue); a stale revision is 412.

const (
	maxPlaylists     = 1000
	maxPlaylistItems = 5000
	maxQueue         = 1000
	maxFavourites    = 10000
	// maxPlaySkew bounds how far in the future a play may start (client
	// clock skew). There is no lower bound: a device may stay offline
	// indefinitely and replay its whole backlog.
	maxPlaySkew = time.Hour
)

var stale = audiocore.Problem{Status: 412, Code: "stale_revision"}

// condition parses the single write precondition.
func condition(r *http.Request, createAllowed bool) (rev string, create bool, err error) {
	match, none := r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
	if match == "" && none == "" {
		return "", false, audiocore.Problem{Status: 428, Code: "precondition_required"}
	}
	if match != "" && none != "" || none != "" && (none != "*" || !createAllowed) {
		return "", false, invalid
	}
	if none == "*" {
		return "", true, nil
	}
	if len(match) != 34 || match[0] != '"' || match[33] != '"' || !audiocore.ValidID(match[1:33]) {
		return "", false, invalid
	}
	return match[1:33], false, nil
}

// visibleTrack checks a track exists in a granted library.
func visibleTrack(ctx context.Context, q audiocore.RowQuery, p audiocore.Principal, id string) error {
	var one int
	if !audiocore.ValidID(id) {
		return audiocore.ErrNotFound
	}
	return q.QueryRowContext(ctx, "SELECT 1 FROM music_tracks t WHERE "+p.VisibleSQL("t.library_id", "t.album_id")+" AND t.id=?", p.VisibleArgs(id)...).Scan(&one)
}

func validText(s string, max int, required bool) bool {
	return utf8.ValidString(s) && len(s) <= max && (!required || strings.TrimSpace(s) != "") && !strings.ContainsAny(s, "\x00")
}

type Entry struct {
	ID        string `json:"entry_id"`
	TrackID   string `json:"track_id"`
	AddedAt   string `json:"added_at"`
	Available bool   `json:"available"`
}

type Playlist struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	Description string   `json:"description"`
	Revision    string   `json:"revision"`
	ItemCount   int      `json:"item_count"`
	DurationMS  int64    `json:"duration_ms"`
	Artwork     []string `json:"artwork_hashes"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
	Entries     *[]Entry `json:"entries,omitempty"`
}

func playlistCols(p audiocore.Principal) string {
	return `p.id,p.name,p.description,p.revision,p.created_ns,p.updated_ns,
 (SELECT count(*) FROM music_playlist_entries e JOIN music_tracks t ON t.id=e.track_id WHERE e.playlist_id=p.id AND ` + p.VisibleSQL("t.library_id", "t.album_id") + `),
 (SELECT coalesce(sum(t.duration_ms),0) FROM music_playlist_entries e JOIN music_tracks t ON t.id=e.track_id WHERE ` + p.VisibleSQL("t.library_id", "t.album_id") + ` AND e.playlist_id=p.id AND t.available=1),
 coalesce((SELECT group_concat(artwork) FROM (SELECT t.artwork FROM music_playlist_entries e JOIN music_tracks t ON t.id=e.track_id WHERE ` + p.VisibleSQL("t.library_id", "t.album_id") + ` AND e.playlist_id=p.id AND t.available=1 AND t.artwork<>'' GROUP BY t.artwork ORDER BY min(e.ordinal) LIMIT 4)),'')`
}

func scanPlaylist(row interface{ Scan(...any) error }) (Playlist, error) {
	var v Playlist
	var created, updated int64
	var art string
	e := row.Scan(&v.ID, &v.Name, &v.Description, &v.Revision, &created, &updated, &v.ItemCount, &v.DurationMS, &art)
	v.CreatedAt, v.UpdatedAt, v.Artwork = audiocore.Timestamp(created), audiocore.Timestamp(updated), []string{}
	if art != "" {
		v.Artwork = strings.Split(art, ",")
	}
	return v, e
}

func (m *Module) loadPlaylist(ctx context.Context, q querier, p audiocore.Principal, id string) (Playlist, error) {
	if !audiocore.ValidID(id) {
		return Playlist{}, audiocore.ErrNotFound
	}
	v, e := scanPlaylist(q.QueryRowContext(ctx, "SELECT "+playlistCols(p)+" FROM music_playlists p WHERE p.id=? AND p.account_id=?", p.VisibleArgs(id, p.AccountID)...))
	if e != nil {
		return v, e
	}
	rows, e := q.QueryContext(ctx, `SELECT e.id,e.track_id,e.added_ns,t.available=1 FROM music_playlist_entries e JOIN music_tracks t ON t.id=e.track_id
 WHERE `+p.VisibleSQL("t.library_id", "t.album_id")+` AND e.playlist_id=? ORDER BY e.ordinal`, p.VisibleArgs(id)...)
	if e != nil {
		return v, e
	}
	defer rows.Close()
	entries := []Entry{}
	for rows.Next() {
		var x Entry
		var added int64
		if e = rows.Scan(&x.ID, &x.TrackID, &added, &x.Available); e != nil {
			return v, e
		}
		x.AddedAt = audiocore.Timestamp(added)
		entries = append(entries, x)
	}
	v.Entries = &entries
	return v, rows.Err()
}

func (m *Module) playlists(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	l, e := parseList(r, []string{"name", "updated"}, "name", 100, 50)
	if e != nil {
		return e
	}
	tail, e := l.page("p.id", map[string]string{"name": "p.name", "updated": "p.updated_ns"}, map[string]bool{"name": true})
	if e != nil {
		return e
	}
	rows, e := m.app.Read().QueryContext(r.Context(), "SELECT "+playlistCols(p)+" FROM music_playlists p WHERE p.account_id=?"+tail, append(p.VisibleArgs(p.AccountID), l.args...)...)
	if e != nil {
		return e
	}
	defer rows.Close()
	out := []Playlist{}
	for rows.Next() {
		v, e := scanPlaylist(rows)
		if e != nil {
			return e
		}
		out = append(out, v)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	next := l.next(len(out), func(i int) (any, string) {
		if l.sort == "updated" {
			return m.sortKey(r, l, "SELECT updated_ns FROM music_playlists WHERE id=?", out[i].ID), out[i].ID
		}
		return out[i].Name, out[i].ID
	})
	writeJSON(w, r, map[string]any{"playlists": out[:min(len(out), l.limit)], "next_cursor": next})
	return nil
}

func (m *Module) playlist(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	v, e := m.loadPlaylist(r.Context(), m.app.Read(), p, r.PathValue("id"))
	if e != nil {
		return e
	}
	tag := httprange.ETag(v.Revision)
	w.Header().Set("ETag", tag)
	if httprange.NoneMatch(r.Header, tag) {
		w.WriteHeader(304)
		return nil
	}
	audiocore.JSON(w, 200, v)
	return nil
}

// playlistSlots reads both orders in the writer transaction. Only visible
// entry IDs participate in validation, limits and client indexes.
func playlistSlots(ctx context.Context, tx *sql.Tx, p audiocore.Principal, id string) (all, visible []string, err error) {
	rows, err := tx.QueryContext(ctx, "SELECT e.id,"+p.VisibleSQL("t.library_id", "t.album_id")+" FROM music_playlist_entries e JOIN music_tracks t ON t.id=e.track_id WHERE e.playlist_id=? ORDER BY e.ordinal", p.VisibleArgs(id)...)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var entry string
		var shown bool
		if err = rows.Scan(&entry, &shown); err != nil {
			return nil, nil, err
		}
		all = append(all, entry)
		if shown {
			visible = append(visible, entry)
		}
	}
	return all, visible, rows.Err()
}

func entrySet(ids []string) map[string]bool {
	set := make(map[string]bool, len(ids))
	for _, id := range ids {
		set[id] = true
	}
	return set
}

func writeOrder(ctx context.Context, tx *sql.Tx, order []string) error {
	for i, id := range order {
		if _, err := tx.ExecContext(ctx, "UPDATE music_playlist_entries SET ordinal=? WHERE id=?", i, id); err != nil {
			return err
		}
	}
	return nil
}

func insertEntries(ctx context.Context, tx *sql.Tx, p audiocore.Principal, playlist string, ids []string, index int, replace bool) error {
	all, visible, err := playlistSlots(ctx, tx, p, playlist)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := visibleTrack(ctx, tx, p, id); err != nil {
			return err
		}
	}
	if !replace && len(visible)+len(ids) > maxPlaylistItems {
		return audiocore.Problem{Status: 409, Code: "playlist_item_limit"}
	}
	now := time.Now().UnixNano()
	added := make([]string, len(ids))
	for i, id := range ids {
		added[i] = audiocore.NewID()
		if _, err := tx.ExecContext(ctx, "INSERT INTO music_playlist_entries VALUES(?,?,?,?,?)", added[i], playlist, len(all)+i, id, now); err != nil {
			return err
		}
	}
	if replace {
		for _, entry := range visible {
			if _, err = tx.ExecContext(ctx, "DELETE FROM music_playlist_entries WHERE id=?", entry); err != nil {
				return err
			}
		}
		all, _ = audiocore.ReplaceVisible(all, entrySet(visible), added)
	} else {
		// Insert immediately before the indexed visible entry.
		if index < 0 || index >= len(visible) {
			return nil
		}
		all = slices.Insert(all, slices.Index(all, visible[index]), added...)
	}
	return writeOrder(ctx, tx, all)
}

type playlistBody struct {
	Name        *string   `json:"name"`
	Description *string   `json:"description"`
	TrackIDs    *[]string `json:"track_ids"`
}

func (b playlistBody) valid(update bool) bool {
	if b.Name == nil || !validText(*b.Name, 200, true) || (update && b.Description == nil) || (b.Description != nil && !validText(*b.Description, 2000, false)) {
		return false
	}
	return b.TrackIDs == nil || len(*b.TrackIDs) <= maxPlaylistItems
}

// mutate runs fn for an owned playlist at the If-Match revision and responds
// with the playlist after the change and its new revision.
func (m *Module) mutate(w http.ResponseWriter, r *http.Request, p audiocore.Principal, fn func(ctx context.Context, tx *sql.Tx, id string) error) error {
	rev, _, e := condition(r, false)
	if e != nil {
		return e
	}
	ctx, id := r.Context(), r.PathValue("id")
	if !audiocore.ValidID(id) {
		return audiocore.ErrNotFound
	}
	next := audiocore.NewID()
	var v Playlist
	e = m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		var cur string
		if e := tx.QueryRowContext(ctx, "SELECT revision FROM music_playlists WHERE id=? AND account_id=?", id, p.AccountID).Scan(&cur); e != nil {
			return e
		}
		if cur != rev {
			m.app.Metrics.Conflicts.Add(1)
			return stale
		}
		if e := fn(ctx, tx, id); e != nil {
			return e
		}
		if e := logAccount(ctx, tx, p.AccountID, "playlist", id); e != nil {
			return e
		}
		res, e := tx.ExecContext(ctx, "UPDATE music_playlists SET revision=?,updated_ns=? WHERE id=?", next, time.Now().UnixNano(), id)
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // deleted
		}
		v, e = m.loadPlaylist(ctx, tx, p, id)
		return e
	})
	if e != nil {
		return e
	}
	if v.ID == "" {
		w.WriteHeader(204)
		return nil
	}
	w.Header().Set("ETag", httprange.ETag(v.Revision))
	audiocore.JSON(w, 200, v)
	return nil
}

func (m *Module) createPlaylist(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var b playlistBody
	if e := audiocore.DecodeBody(r, &b); e != nil || !b.valid(false) {
		return invalid
	}
	ctx, id, rev, now := r.Context(), audiocore.NewID(), audiocore.NewID(), time.Now().UnixNano()
	desc := ""
	if b.Description != nil {
		desc = *b.Description
	}
	var v Playlist
	return m.app.WriteCreation(ctx, w, m.Name(), id, func(tx *sql.Tx, w http.ResponseWriter) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		var n int
		if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM music_playlists WHERE account_id=?", p.AccountID).Scan(&n); e != nil {
			return e
		}
		if n >= maxPlaylists {
			return audiocore.Problem{Status: 409, Code: "playlist_limit"}
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO music_playlists VALUES(?,?,?,?,?,?,?)", id, p.AccountID, *b.Name, desc, rev, now, now); e != nil {
			return e
		}
		if b.TrackIDs != nil {
			if e := insertEntries(ctx, tx, p, id, *b.TrackIDs, -1, false); e != nil {
				return e
			}
		}
		if e := logAccount(ctx, tx, p.AccountID, "playlist", id); e != nil {
			return e
		}
		var e error
		v, e = m.loadPlaylist(ctx, tx, p, id)
		if e != nil {
			return e
		}
		w.Header().Set("ETag", httprange.ETag(rev))
		w.Header().Set("Location", "/v1/me/playlists/"+id)
		audiocore.JSON(w, 201, v)
		return nil
	})
}

func (m *Module) putPlaylist(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var b playlistBody
	if e := audiocore.DecodeBody(r, &b); e != nil || !b.valid(true) {
		return invalid
	}
	return m.mutate(w, r, p, func(ctx context.Context, tx *sql.Tx, id string) error {
		if _, e := tx.ExecContext(ctx, "UPDATE music_playlists SET name=?,description=? WHERE id=?", *b.Name, *b.Description, id); e != nil {
			return e
		}
		if b.TrackIDs == nil {
			return nil
		}
		return insertEntries(ctx, tx, p, id, *b.TrackIDs, -1, true)
	})
}

func (m *Module) deletePlaylist(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	return m.mutate(w, r, p, func(ctx context.Context, tx *sql.Tx, id string) error {
		_, e := tx.ExecContext(ctx, "DELETE FROM music_playlists WHERE id=?", id)
		return e
	})
}

func (m *Module) addItems(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var b struct {
		TrackIDs []string `json:"track_ids"`
		Index    *int     `json:"index"`
	}
	if e := audiocore.DecodeBody(r, &b); e != nil || len(b.TrackIDs) == 0 || len(b.TrackIDs) > 500 || (b.Index != nil && *b.Index < 0) {
		return invalid
	}
	index := -1
	if b.Index != nil {
		index = *b.Index
	}
	return m.mutate(w, r, p, func(ctx context.Context, tx *sql.Tx, id string) error {
		return insertEntries(ctx, tx, p, id, b.TrackIDs, index, false)
	})
}

func uniqueIDs(ids []string, max int, allowEmpty bool) bool {
	if len(ids) > max || (!allowEmpty && len(ids) == 0) {
		return false
	}
	seen := map[string]bool{}
	for _, id := range ids {
		if !audiocore.ValidID(id) || seen[id] {
			return false
		}
		seen[id] = true
	}
	return true
}

func (m *Module) removeItems(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var b struct {
		EntryIDs []string `json:"entry_ids"`
	}
	if e := audiocore.DecodeBody(r, &b); e != nil || !uniqueIDs(b.EntryIDs, 500, false) {
		return invalid
	}
	return m.mutate(w, r, p, func(ctx context.Context, tx *sql.Tx, id string) error {
		all, visible, err := playlistSlots(ctx, tx, p, id)
		if err != nil {
			return err
		}
		shown := entrySet(visible)
		removed := map[string]bool{}
		for _, entry := range b.EntryIDs {
			if !shown[entry] {
				continue
			}
			if _, err = tx.ExecContext(ctx, "DELETE FROM music_playlist_entries WHERE id=?", entry); err != nil {
				return err
			}
			removed[entry] = true
		}
		return writeOrder(ctx, tx, slices.DeleteFunc(all, func(id string) bool { return removed[id] }))
	})
}

// moveItem moves one entry before or after another, so reordering a long
// playlist never needs the whole order in one request.
func (m *Module) moveItem(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var b struct {
		EntryID string `json:"entry_id"`
		Before  string `json:"before"`
		After   string `json:"after"`
	}
	if e := audiocore.DecodeBody(r, &b); e != nil || !audiocore.ValidID(b.EntryID) || (b.Before == "") == (b.After == "") {
		return invalid
	}
	anchor := b.Before + b.After
	if !audiocore.ValidID(anchor) || anchor == b.EntryID {
		return invalid
	}
	return m.mutate(w, r, p, func(ctx context.Context, tx *sql.Tx, id string) error {
		all, visible, err := playlistSlots(ctx, tx, p, id)
		if err != nil {
			return err
		}
		order := slices.Clone(visible)
		from := slices.Index(order, b.EntryID)
		if from < 0 {
			return audiocore.Problem{Status: 409, Code: "playlist_entry_missing"}
		}
		order = slices.Delete(order, from, from+1)
		at := slices.Index(order, anchor)
		if at < 0 {
			return audiocore.Problem{Status: 409, Code: "playlist_entry_missing"}
		}
		if b.After != "" {
			at++
		}
		order = slices.Insert(order, at, b.EntryID)
		merged, _ := audiocore.ReplaceVisible(all, entrySet(visible), order)
		return writeOrder(ctx, tx, merged)
	})
}

func (m *Module) orderItems(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var b struct {
		EntryIDs []string `json:"entry_ids"`
	}
	if e := audiocore.DecodeBody(r, &b); e != nil || !uniqueIDs(b.EntryIDs, maxPlaylistItems, true) {
		return invalid
	}
	return m.mutate(w, r, p, func(ctx context.Context, tx *sql.Tx, id string) error {
		all, visible, err := playlistSlots(ctx, tx, p, id)
		if err != nil {
			return err
		}
		expected := slices.Clone(visible)
		actual := slices.Clone(b.EntryIDs)
		slices.Sort(expected)
		slices.Sort(actual)
		if !slices.Equal(expected, actual) {
			return audiocore.Problem{Status: 409, Code: "playlist_order_mismatch"}
		}
		merged, _ := audiocore.ReplaceVisible(all, entrySet(visible), b.EntryIDs)
		return writeOrder(ctx, tx, merged)
	})
}

// Favourites and ratings.

func favouriteKind(k string) (string, bool) {
	switch k {
	case "artist", "album", "music_track":
		return k, true
	case "track":
		return "music_track", true
	}
	return "", false
}

// visibleItem checks an artist, album or track is visible to p.
func visibleItem(ctx context.Context, q querier, p audiocore.Principal, kind, id string) error {
	if !audiocore.ValidID(id) {
		return audiocore.ErrNotFound
	}
	var one int
	switch kind {
	case "music_track":
		return visibleTrack(ctx, q, p, id)
	case "album":
		return q.QueryRowContext(ctx, "SELECT 1 FROM music_albums al WHERE "+p.VisibleSQL("al.library_id", "al.id")+" AND al.id=? AND al.available=1", p.VisibleArgs(id)...).Scan(&one)
	case "artist":
		return q.QueryRowContext(ctx, "SELECT 1 FROM music_artists a WHERE "+visibleArtist(p)+" AND a.id=?", p.VisibleArgs(id)...).Scan(&one)
	}
	return audiocore.ErrNotFound
}

func (m *Module) putFavourite(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	kind, ok := favouriteKind(r.PathValue("kind"))
	if !ok {
		return invalid
	}
	ctx, id := r.Context(), r.PathValue("id")
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		if e := visibleItem(ctx, tx, p, kind, id); e != nil {
			return e
		}
		var n int
		if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM music_favourites WHERE account_id=?", p.AccountID).Scan(&n); e != nil {
			return e
		}
		if n >= maxFavourites {
			return audiocore.Problem{Status: 409, Code: "favourite_limit"}
		}
		res, e := tx.ExecContext(ctx, "INSERT INTO music_favourites VALUES(?,?,?,?) ON CONFLICT DO NOTHING", p.AccountID, kind, id, time.Now().UnixNano())
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil // already a favourite
		}
		return logAccount(ctx, tx, p.AccountID, "favourite", kind+":"+id)
	})
	if e != nil {
		return e
	}
	w.WriteHeader(204)
	return nil
}

func (m *Module) deleteFavourite(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	kind, ok := favouriteKind(r.PathValue("kind"))
	if !ok {
		return invalid
	}
	ctx, id := r.Context(), r.PathValue("id")
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		// Absent is success; an unknown or invisible item is just absent,
		// so nothing about other libraries is revealed.
		if !audiocore.ValidID(id) {
			return invalid
		}
		res, e := tx.ExecContext(ctx, "DELETE FROM music_favourites WHERE account_id=? AND kind=? AND item_id=?", p.AccountID, kind, id)
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		return logAccount(ctx, tx, p.AccountID, "favourite", kind+":"+id)
	})
	if e != nil {
		return e
	}
	w.WriteHeader(204)
	return nil
}

func (m *Module) favourites(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	l, e := parseList(r, []string{"added"}, "added", 100, 50)
	if e != nil {
		return e
	}
	l.desc = true
	// Only favourites in granted libraries are listed; hidden ones reappear
	// when access returns. A track whose files are gone stays listed with
	// available: false; albums and artists are listed while they have
	// available music.
	l.where(`((f.kind='music_track' AND EXISTS(SELECT 1 FROM music_tracks t WHERE ` + p.VisibleSQL("t.library_id", "t.album_id") + ` AND t.id=f.item_id))
 OR (f.kind='album' AND EXISTS(SELECT 1 FROM music_albums al WHERE ` + p.VisibleSQL("al.library_id", "al.id") + ` AND al.id=f.item_id AND al.available=1))
 OR (f.kind='artist' AND EXISTS(SELECT 1 FROM music_artists a WHERE a.id=f.item_id AND ` + visibleArtist(p) + `)))`)
	l.where("f.account_id=?", p.AccountID)
	if k := l.q.Get("kind"); k != "" {
		kind, ok := favouriteKind(k)
		if !ok {
			return invalid
		}
		l.where("f.kind=?", kind)
	}
	tail, e := l.page("f.item_id", map[string]string{"added": "f.created_ns"}, nil)
	if e != nil {
		return e
	}
	rows, e := m.app.Read().QueryContext(r.Context(), "SELECT f.kind,f.item_id,f.created_ns FROM music_favourites f WHERE 1=1"+tail, p.VisibleArgs(l.args...)...)
	if e != nil {
		return e
	}
	type fav struct {
		Kind string `json:"kind"`
		ID   string `json:"id"`
		At   string `json:"favourited_at"`
		Item any    `json:"item,omitempty"`
		ns   int64
	}
	out := []fav{}
	for rows.Next() {
		var f fav
		if e = rows.Scan(&f.Kind, &f.ID, &f.ns); e != nil {
			rows.Close()
			return e
		}
		f.At = audiocore.Timestamp(f.ns)
		out = append(out, f)
	}
	rows.Close()
	next := l.next(len(out), func(i int) (any, string) { return out[i].ns, out[i].ID })
	out = out[:min(len(out), l.limit)]
	byKind := map[string][]string{}
	for _, f := range out {
		byKind[f.Kind] = append(byKind[f.Kind], f.ID)
	}
	for kind, ids := range byKind {
		items, e := m.itemsWith(r.Context(), m.app.Read(), p, kind, ids, true)
		if e != nil {
			return e
		}
		for i := range out {
			if out[i].Kind == kind {
				out[i].Item = items[out[i].ID]
			}
		}
	}
	writeJSON(w, r, map[string]any{"favourites": out, "next_cursor": next})
	return nil
}

type rating struct {
	Kind    string  `json:"kind"`
	ID      string  `json:"id"`
	Rating  *int    `json:"rating"`
	RatedAt *string `json:"rated_at"`
}

func ratingKind(k string) (string, bool) {
	switch k {
	case "album", "music_track":
		return k, true
	case "track":
		return "music_track", true
	}
	return "", false
}

func readRating(ctx context.Context, q audiocore.RowQuery, p audiocore.Principal, kind, id string) (rating, error) {
	v := rating{Kind: kind, ID: id}
	var n int
	var at int64
	e := q.QueryRowContext(ctx, "SELECT rating,updated_ns FROM music_ratings WHERE account_id=? AND kind=? AND item_id=?", p.AccountID, kind, id).Scan(&n, &at)
	if errors.Is(e, sql.ErrNoRows) {
		return v, nil
	}
	ts := audiocore.Timestamp(at)
	v.Rating, v.RatedAt = &n, &ts
	return v, e
}

func (m *Module) rating(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	kind, ok := ratingKind(r.PathValue("kind"))
	if !ok {
		return invalid
	}
	ctx, id := r.Context(), r.PathValue("id")
	if e := visibleItem(ctx, m.app.Read(), p, kind, id); e != nil {
		return e
	}
	v, e := readRating(ctx, m.app.Read(), p, kind, id)
	if e != nil {
		return e
	}
	audiocore.JSON(w, 200, v)
	return nil
}

func (m *Module) putRating(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	kind, ok := ratingKind(r.PathValue("kind"))
	if !ok {
		return invalid
	}
	var b struct {
		Rating *int `json:"rating"`
	}
	raw := map[string]json.RawMessage{}
	if e := audiocore.DecodeBody(r, &raw); e != nil {
		return e
	}
	if _, present := raw["rating"]; !present || len(raw) != 1 || json.Unmarshal(raw["rating"], &b.Rating) != nil {
		return invalid
	}
	if b.Rating != nil && (*b.Rating < 1 || *b.Rating > 5) {
		return invalid
	}
	ctx, id := r.Context(), r.PathValue("id")
	var v rating
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		if e := visibleItem(ctx, tx, p, kind, id); e != nil {
			return e
		}
		var e error
		if b.Rating == nil {
			_, e = tx.ExecContext(ctx, "DELETE FROM music_ratings WHERE account_id=? AND kind=? AND item_id=?", p.AccountID, kind, id)
		} else {
			_, e = tx.ExecContext(ctx, "INSERT INTO music_ratings VALUES(?,?,?,?,?) ON CONFLICT(account_id,kind,item_id) DO UPDATE SET rating=excluded.rating,updated_ns=excluded.updated_ns", p.AccountID, kind, id, *b.Rating, time.Now().UnixNano())
		}
		if e != nil {
			return e
		}
		v, e = readRating(ctx, tx, p, kind, id)
		return e
	})
	if e != nil {
		return e
	}
	audiocore.JSON(w, 200, v)
	return nil
}

// The music queue.

type queueContext struct {
	Kind string `json:"kind"`
	ID   string `json:"id,omitempty"`
}

type queueState struct {
	TrackIDs     []string      `json:"track_ids"`
	CurrentIndex *int          `json:"current_index"`
	PositionMS   int64         `json:"position_ms"`
	Shuffle      bool          `json:"shuffle"`
	Repeat       string        `json:"repeat"`
	Context      *queueContext `json:"context,omitempty"`
}

type queueView struct {
	queueState
	Revision  string `json:"revision,omitempty"`
	UpdatedAt string `json:"updated_at,omitempty"`
	UpdatedBy string `json:"updated_by_device_id,omitempty"`
}

var contextKinds = map[string]bool{"album": true, "artist": true, "genre": true, "playlist": true, "search": true, "library": true, "favourites": true}

func (m *Module) readQueue(ctx context.Context, q querier, p audiocore.Principal) (queueView, error) {
	v := queueView{queueState: queueState{TrackIDs: []string{}, Repeat: "off"}}
	var state string
	var at int64
	e := q.QueryRowContext(ctx, "SELECT revision,state,updated_ns,device_id FROM music_queues WHERE account_id=?", p.AccountID).Scan(&v.Revision, &state, &at, &v.UpdatedBy)
	if errors.Is(e, sql.ErrNoRows) {
		return v, nil
	}
	if e != nil {
		return v, e
	}
	v.UpdatedAt = audiocore.Timestamp(at)
	if e = json.Unmarshal([]byte(state), &v.queueState); e != nil {
		return v, e
	}
	visible, e := visibleQueueTracks(ctx, q, p, v.TrackIDs)
	if e != nil {
		return v, e
	}
	current := v.CurrentIndex
	v.CurrentIndex = nil
	ids := []string{}
	for i, id := range v.TrackIDs {
		if !visible[id] {
			v.Context = nil
			continue
		}
		// Restoring access can reveal more tracks than fit in one queue.
		if len(ids) == maxQueue {
			break
		}
		if current != nil && i == *current {
			pos := len(ids)
			v.CurrentIndex = &pos
		}
		ids = append(ids, id)
	}
	if current != nil && v.CurrentIndex == nil {
		v.PositionMS = 0
	}
	v.TrackIDs = ids
	return v, nil
}

func visibleQueueTracks(ctx context.Context, q querier, p audiocore.Principal, ids []string) (map[string]bool, error) {
	raw, e := json.Marshal(ids)
	if e != nil {
		return nil, e
	}
	rows, e := q.QueryContext(ctx, "SELECT t.id FROM music_tracks t WHERE "+p.VisibleSQL("t.library_id", "t.album_id")+" AND t.id IN (SELECT value FROM json_each(?))", p.VisibleArgs(string(raw))...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	visible := map[string]bool{}
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		visible[id] = true
	}
	return visible, rows.Err()
}

func (m *Module) queue(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	v, e := m.readQueue(r.Context(), m.app.Read(), p)
	if e != nil {
		return e
	}
	if v.Revision != "" {
		w.Header().Set("ETag", httprange.ETag(v.Revision))
	}
	audiocore.JSON(w, 200, v)
	return nil
}

func (m *Module) putQueue(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var s queueState
	if e := audiocore.DecodeBody(r, &s); e != nil || s.TrackIDs == nil || len(s.TrackIDs) > maxQueue || s.PositionMS < 0 {
		return invalid
	}
	if s.Repeat != "off" && s.Repeat != "one" && s.Repeat != "all" {
		return invalid
	}
	if s.CurrentIndex != nil && (*s.CurrentIndex < 0 || *s.CurrentIndex >= len(s.TrackIDs)) {
		return invalid
	}
	if c := s.Context; c != nil && (!contextKinds[c.Kind] || len(c.ID) > 128 || !utf8.ValidString(c.ID)) {
		return invalid
	}
	for _, id := range s.TrackIDs {
		if !audiocore.ValidID(id) {
			return invalid
		}
	}
	old, create, e := condition(r, true)
	if e != nil {
		return e
	}
	ctx, rev := r.Context(), audiocore.NewID()
	var v queueView
	e = m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		var prior, raw string
		err := tx.QueryRowContext(ctx, "SELECT revision,state FROM music_queues WHERE account_id=?", p.AccountID).Scan(&prior, &raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if create && err == nil || !create && prior != old {
			m.app.Metrics.Conflicts.Add(1)
			return stale
		}
		seen := map[string]bool{}
		for _, id := range s.TrackIDs {
			if !seen[id] {
				if e := visibleTrack(ctx, tx, p, id); e != nil {
					return e
				}
			}
			seen[id] = true
		}
		if !create {
			var previous queueState
			if err := json.Unmarshal([]byte(raw), &previous); err != nil {
				return err
			}
			visible, err := visibleQueueTracks(ctx, tx, p, previous.TrackIDs)
			if err != nil {
				return err
			}
			merged, positions := audiocore.ReplaceVisible(previous.TrackIDs, visible, s.TrackIDs)
			s.TrackIDs = merged
			if s.CurrentIndex != nil {
				s.CurrentIndex = &positions[*s.CurrentIndex]
			}
		}
		b, _ := json.Marshal(s)
		if _, e := tx.ExecContext(ctx, "INSERT INTO music_queues VALUES(?,?,?,?,?) ON CONFLICT(account_id) DO UPDATE SET revision=excluded.revision,state=excluded.state,updated_ns=excluded.updated_ns,device_id=excluded.device_id",
			p.AccountID, rev, string(b), time.Now().UnixNano(), p.DeviceID); e != nil {
			return e
		}
		var e error
		v, e = m.readQueue(ctx, tx, p)
		return e
	})
	if e != nil {
		return e
	}
	w.Header().Set("ETag", httprange.ETag(rev))
	audiocore.JSON(w, 200, v)
	return nil
}

// Plays.

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

type play struct {
	PlayID    string          `json:"play_id"`
	Kind      string          `json:"kind"`
	ItemID    string          `json:"item_id"`
	TrackID   string          `json:"track_id,omitempty"`
	StartedAt string          `json:"started_at"`
	PlayedMS  int64           `json:"played_ms"`
	Completed bool            `json:"completed"`
	Profile   string          `json:"profile"`
	Source    string          `json:"source"`
	Context   json.RawMessage `json:"context,omitempty"`
}

func (m *Module) plays(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	var b struct {
		Plays []play `json:"plays"`
	}
	if e := audiocore.DecodeBody(r, &b); e != nil || len(b.Plays) == 0 || len(b.Plays) > 500 {
		return invalid
	}
	type rejected struct {
		PlayID string `json:"play_id"`
		Code   string `json:"code"`
	}
	result := struct {
		Accepted   int        `json:"accepted"`
		Duplicates int        `json:"duplicates"`
		Rejected   []rejected `json:"rejected"`
	}{Rejected: []rejected{}}
	ctx, now := r.Context(), time.Now()
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		for _, x := range b.Plays {
			if !uuidPattern.MatchString(x.PlayID) {
				return invalid
			}
			started, err := time.Parse(time.RFC3339, x.StartedAt)
			reject := func(code string) { result.Rejected = append(result.Rejected, rejected{x.PlayID, code}) }
			switch {
			case err != nil || x.PlayedMS < 0 || x.Kind != "music_track" || x.TrackID != "" || x.Source != "stream" && x.Source != "download" || x.Profile == "" || len(x.Profile) > 16:
				reject("invalid_request")
				continue
			case started.After(now.Add(maxPlaySkew)):
				reject("invalid_request")
				continue
			}
			if visibleTrack(ctx, tx, p, x.ItemID) != nil {
				reject("not_found")
				continue
			}
			canon, _ := json.Marshal(x)
			sum := sha256.Sum256(canon)
			fp := hex.EncodeToString(sum[:])
			var prior string
			err = tx.QueryRowContext(ctx, "SELECT fingerprint FROM music_plays WHERE account_id=? AND play_id=?", p.AccountID, x.PlayID).Scan(&prior)
			switch {
			case err == nil && prior == fp:
				result.Duplicates++
			case err == nil:
				reject("idempotency_key_reused")
			case errors.Is(err, sql.ErrNoRows):
				if _, e := tx.ExecContext(ctx, "INSERT INTO music_plays VALUES(?,?,?,?,?,?,?,?)", p.AccountID, x.PlayID, x.ItemID, started.UnixNano(), x.PlayedMS, x.Completed, fp, now.UnixNano()); e != nil {
					return e
				}
				result.Accepted++
			default:
				return err
			}
		}
		return nil
	})
	if e != nil {
		return e
	}
	audiocore.JSON(w, 200, result)
	return nil
}

// ReplayCreation reads the current revision, including edits on another device.
func (m *Module) ReplayCreation(ctx context.Context, tx *sql.Tx, w http.ResponseWriter, p audiocore.Principal, id string) error {
	v, err := m.loadPlaylist(ctx, tx, p, id)
	if err != nil {
		return err
	}
	w.Header().Set("ETag", httprange.ETag(v.Revision))
	w.Header().Set("Location", "/v1/me/playlists/"+id)
	audiocore.JSON(w, 201, v)
	return nil
}
