package music

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

var invalid = audiocore.ErrInvalid

// writeJSON writes v with a strong ETag of its bytes and answers a matching
// If-None-Match with 304.
func writeJSON(w http.ResponseWriter, r *http.Request, v any) {
	b, _ := json.Marshal(v)
	sum := sha256.Sum256(b)
	tag := httprange.ETag(hex.EncodeToString(sum[:16]))
	w.Header().Set("ETag", tag)
	if httprange.NoneMatch(r.Header, tag) {
		w.WriteHeader(304)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(200)
	_, _ = w.Write(append(b, '\n'))
}

// listQuery is the parsed, validated paging, sort and filter input.
type listQuery struct {
	limit  int
	sort   string
	desc   bool
	seed   int64
	after  *cursorKey
	q      url.Values
	filter []string
	args   []any
}

type cursorKey struct {
	Sort string          `json:"s"`
	Seed int64           `json:"r,omitempty"`
	Key  json.RawMessage `json:"k"`
	ID   string          `json:"i"`
}

func encodeCursor(c cursorKey) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

func validLabel(s string) bool { return audiocore.LabelPattern.MatchString(s) }

// parseList reads limit, sort (allowed names, "-" for descending, "random"
// with an integer seed) and cursor.
func parseList(r *http.Request, sorts []string, def string, maxLimit, defLimit int) (*listQuery, error) {
	q := r.URL.Query()
	l := &listQuery{limit: defLimit, sort: def, q: q}
	if s := q.Get("limit"); s != "" {
		v, e := strconv.Atoi(s)
		if e != nil || v < 1 || v > maxLimit {
			return nil, invalid
		}
		l.limit = v
	}
	if s := q.Get("sort"); s != "" {
		l.desc = strings.HasPrefix(s, "-")
		l.sort = strings.TrimPrefix(s, "-")
		ok := false
		for _, n := range sorts {
			ok = ok || n == l.sort
		}
		if !ok || (l.desc && l.sort == "random") {
			return nil, invalid
		}
	}
	if l.sort == "random" {
		v, e := strconv.ParseInt(q.Get("seed"), 10, 32)
		if e != nil || v < 0 {
			return nil, invalid
		}
		l.seed = v
	}
	if c := q.Get("cursor"); c != "" {
		b, e := base64.RawURLEncoding.DecodeString(c)
		var k cursorKey
		if e != nil || len(c) > 512 || audiocore.Decode(strings.NewReader(string(b)), &k, 1024) != nil || !audiocore.ValidID(k.ID) || k.Sort != q.Get("sort") || k.Seed != l.seed {
			return nil, invalid
		}
		l.after = &k
	}
	return l, nil
}

func (l *listQuery) where(cond string, args ...any) {
	l.filter = append(l.filter, cond)
	l.args = append(l.args, args...)
}

func (l *listQuery) idParam(name string) (string, bool, error) {
	v := l.q.Get(name)
	if v == "" {
		return "", false, nil
	}
	if !audiocore.ValidID(v) {
		return "", false, invalid
	}
	return v, true, nil
}

func (l *listQuery) boolParam(name string) (bool, bool, error) {
	switch l.q.Get(name) {
	case "":
		return false, false, nil
	case "true":
		return true, true, nil
	case "false":
		return false, true, nil
	}
	return false, false, invalid
}

func (l *listQuery) intParam(name string) (int, bool, error) {
	s := l.q.Get(name)
	if s == "" {
		return 0, false, nil
	}
	v, e := strconv.Atoi(s)
	if e != nil || v < 0 || v > 9999 {
		return 0, false, invalid
	}
	return v, true, nil
}

// shuffleMix returns the seeded shuffle permutation of a row's random
// 31-bit shuffle column, x -> (a*x + b) mod p, with p the
// Mersenne prime 2^31-1 and a, b drawn from the seed by splitmix64. A
// different multiplier scatters the random keys into an unrelated order, so
// neighbouring seeds share nothing, and the expression costs one multiply
// per row (products stay below 2^62).
func shuffleMix(seed int64) (a, b int64) {
	z := uint64(seed) + 0x9e3779b97f4a7c15
	z = (z ^ (z >> 30)) * 0xbf58476d1ce4e5b9
	z = (z ^ (z >> 27)) * 0x94d049bb133111eb
	z ^= z >> 31
	const p = 1<<31 - 1
	return int64(1 + (z&0xffffffff)%(p-1)), int64((z >> 32) % p)
}

// randomPage runs query, which selects (id, shuffle) rows matching the
// filters, and returns the next limit+1 ids in seeded shuffle order after
// the cursor, with their keys. SQLite keeps only the top rows while it
// sorts.
func (l *listQuery) randomPage(ctx context.Context, q querier, query string, args ...any) ([]string, map[string]int64, error) {
	a, b := shuffleMix(l.seed)
	key := "(shuffle*" + strconv.FormatInt(a, 10) + "+" + strconv.FormatInt(b, 10) + ")%2147483647"
	outer := "SELECT id,k FROM (SELECT id," + key + " AS k FROM (" + query + "))"
	if l.after != nil {
		var after int64
		if json.Unmarshal(l.after.Key, &after) != nil {
			return nil, nil, invalid
		}
		outer += " WHERE (k,id)>(?,?)"
		args = append(args, after, l.after.ID)
	}
	outer += " ORDER BY k,id LIMIT " + strconv.Itoa(l.limit+1)
	rows, e := q.QueryContext(ctx, outer, args...)
	if e != nil {
		return nil, nil, e
	}
	defer rows.Close()
	var ids []string
	keys := map[string]int64{}
	for rows.Next() {
		var id string
		var k int64
		if e = rows.Scan(&id, &k); e != nil {
			return nil, nil, e
		}
		ids, keys[id] = append(ids, id), k
	}
	return ids, keys, rows.Err()
}

// page builds the ORDER BY and keyset condition. exprs maps a sort name to
// its SQL key; text keys compare case-insensitively (lower(), which
// folds ASCII only on both databases, compared by byte).
func (l *listQuery) page(idCol string, exprs map[string]string, text map[string]bool) (string, error) {
	if l.sort == "random" {
		// Ordered and paged by randomPage.
		cond := ""
		if len(l.filter) > 0 {
			cond = " AND " + strings.Join(l.filter, " AND ")
		}
		return cond, nil
	}
	expr := exprs[l.sort]
	if text[l.sort] {
		expr = "lower(" + expr + ")"
	}
	dir, cmp := "ASC", ">"
	if l.desc {
		dir, cmp = "DESC", "<"
	}
	if l.after != nil {
		var key any
		if text[l.sort] {
			var s string
			if json.Unmarshal(l.after.Key, &s) != nil {
				return "", invalid
			}
			key = s
		} else {
			var n int64
			if json.Unmarshal(l.after.Key, &n) != nil {
				return "", invalid
			}
			key = n
		}
		rhs := "?"
		if text[l.sort] {
			// The sort key is folded, so its cursor key is too, or
			// uppercase pages repeat.
			rhs = "lower(?)"
		}
		l.where("("+expr+","+idCol+")"+cmp+"("+rhs+",?)", key, l.after.ID)
	}
	cond := ""
	if len(l.filter) > 0 {
		cond = " AND " + strings.Join(l.filter, " AND ")
	}
	return cond + " ORDER BY " + expr + " " + dir + "," + idCol + " " + dir + " LIMIT " + strconv.Itoa(l.limit+1), nil
}

// next returns the cursor after the last of n+1 fetched rows, or "".
func (l *listQuery) next(n int, key func(i int) (any, string)) string {
	if n <= l.limit {
		return ""
	}
	k, id := key(l.limit - 1)
	b, _ := json.Marshal(k)
	return encodeCursor(cursorKey{Sort: l.q.Get("sort"), Seed: l.seed, Key: b, ID: id})
}

// libraryFilter validates ?library= against configured libraries.
func (m *Module) libraryFilter(l *listQuery, col string) error {
	lib := l.q.Get("library")
	if lib == "" {
		return nil
	}
	if !validLabel(lib) {
		return invalid
	}
	l.where(col+"=?", lib)
	return nil
}

func (m *Module) tracks(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	l, e := parseList(r, []string{"title", "name", "artist", "album", "year", "added", "random"}, "title", 100, 50)
	if e != nil {
		return e
	}
	if raw := l.q.Get("ids"); raw != "" {
		ids := strings.Split(raw, ",")
		if len(ids) > 100 {
			return invalid
		}
		for _, id := range ids {
			if !audiocore.ValidID(id) {
				return invalid
			}
		}
		l.where("t.id IN ("+placeholders(len(ids))+")", anyArgs(ids)...)
	} else {
		l.where("t.available=1")
	}
	if e = m.libraryFilter(l, "t.library_id"); e != nil {
		return e
	}
	if v, ok, e := l.idParam("artist"); e != nil {
		return e
	} else if ok {
		l.where("(al.artist_id=? OR EXISTS(SELECT 1 FROM music_track_artists ta WHERE ta.track_id=t.id AND ta.artist_id=?))", v, v)
	}
	if v, ok, e := l.idParam("album"); e != nil {
		return e
	} else if ok {
		l.where("t.album_id=?", v)
	}
	if v, ok, e := l.idParam("genre"); e != nil {
		return e
	} else if ok {
		l.where("EXISTS(SELECT 1 FROM music_track_genres tg WHERE tg.track_id=t.id AND tg.genre_id=?)", v)
	}
	if e = years(l, "t.year"); e != nil {
		return e
	}
	if v, ok, e := l.boolParam("favourite"); e != nil {
		return e
	} else if ok {
		l.where("CASE WHEN EXISTS(SELECT 1 FROM music_favourites f WHERE f.account_id=? AND f.kind='music_track' AND f.item_id=t.id) THEN 1 ELSE 0 END=?", p.AccountID, v)
	}
	exprs := map[string]string{"title": "t.sort_title", "name": "t.sort_title", "artist": "t.artist_sort", "album": "al.sort_title", "year": "t.year", "added": "t.added_ns"}
	tail, e := l.page("t.id", exprs, map[string]bool{"title": true, "name": true, "artist": true, "album": true})
	if e != nil {
		return e
	}
	// Page in two steps: the ids of the page from the sort indexes alone,
	// then the full rows (favourite, rating, artists, genres) for those ids.
	join, cond, scope, e := m.scope(r.Context(), p, "t")
	if e != nil {
		return e
	}
	if l.sort == "album" || l.q.Get("artist") != "" {
		join += " JOIN music_albums al ON al.id=t.album_id"
	}
	var ids []string
	var keys map[string]int64
	if l.sort == "random" {
		ids, keys, e = l.randomPage(r.Context(), m.app.Read(), "SELECT t.id,t.shuffle FROM music_tracks t"+join+" WHERE "+cond+tail, append([]any{scope}, l.args...)...)
	} else {
		ids, e = pageIDs(r.Context(), m.app.Read(), "SELECT t.id FROM music_tracks t"+join+" WHERE "+cond+tail, append([]any{scope}, l.args...)...)
	}
	if e != nil {
		return e
	}
	ts, e := loadTracks(r.Context(), m.app.Read(), "WHERE t.id IN ("+placeholders(max(1, len(ids)))+")", append([]any{p.AccountID}, idArgs(ids)...)...)
	if e != nil {
		return e
	}
	ts = inOrder(ids, ts, func(t Track) string { return t.ID })
	// Sort keys of the page boundary are read back from the row.
	next := l.next(len(ts), func(i int) (any, string) {
		if keys != nil {
			return keys[ts[i].ID], ts[i].ID
		}
		return m.trackKey(r, l, ts[i].ID), ts[i].ID
	})
	writeJSON(w, r, map[string]any{"tracks": ts[:min(len(ts), l.limit)], "next_cursor": next})
	return nil
}

// scope limits a library-scoped table (alias) to the account's grants: a
// join and a WHERE condition, with one argument between them. With a single
// granted library it is a plain library_id condition, so a sort index yields
// the page without sorting the library; otherwise it joins grants.
func (m *Module) scope(ctx context.Context, p audiocore.Principal, alias string) (join, cond string, arg any, e error) {
	rows, e := m.app.Read().QueryContext(ctx, "SELECT library_id FROM grants WHERE account_id=? LIMIT 2", p.AccountID)
	if e != nil {
		return "", "", nil, e
	}
	var libs []string
	for rows.Next() {
		var l string
		if e = rows.Scan(&l); e != nil {
			rows.Close()
			return "", "", nil, e
		}
		libs = append(libs, l)
	}
	rows.Close()
	if len(libs) == 1 {
		return "", alias + ".library_id=?", libs[0], nil
	}
	return " JOIN grants g ON g.library_id=" + alias + ".library_id AND g.account_id=?", "1=1", p.AccountID, nil
}

// pageIDs runs a query selecting one id column.
func pageIDs(ctx context.Context, q querier, query string, args ...any) ([]string, error) {
	rows, e := q.QueryContext(ctx, query, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if e = rows.Scan(&id); e != nil {
			return nil, e
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// idArgs is ids as query arguments; an empty list matches nothing.
func idArgs(ids []string) []any {
	if len(ids) == 0 {
		return []any{""}
	}
	return anyArgs(ids)
}

// inOrder returns the items in the order of ids, dropping ids not loaded.
func inOrder[T any](ids []string, items []T, id func(T) string) []T {
	by := make(map[string]T, len(items))
	for _, it := range items {
		by[id(it)] = it
	}
	out := make([]T, 0, len(ids))
	for _, i := range ids {
		if it, ok := by[i]; ok {
			out = append(out, it)
		}
	}
	return out
}

func years(l *listQuery, col string) error {
	for name, cond := range map[string]string{"year": "=", "year_from": ">=", "year_to": "<="} {
		v, ok, e := l.intParam(name)
		if e != nil {
			return e
		}
		if ok {
			l.where(col+cond+"?", v)
		}
	}
	return nil
}

// trackKey, albumKey and artistKey read the boundary row's sort key.
func (m *Module) sortKey(r *http.Request, l *listQuery, q string, id string) any {
	var v any
	_ = m.app.Read().QueryRowContext(r.Context(), q, id).Scan(&v)
	if b, ok := v.([]byte); ok {
		return string(b)
	}
	return v
}
func (m *Module) trackKey(r *http.Request, l *listQuery, id string) any {
	expr := map[string]string{"title": "t.sort_title", "name": "t.sort_title", "artist": "t.artist_sort", "album": "al.sort_title", "year": "t.year", "added": "t.added_ns"}[l.sort]
	return m.sortKey(r, l, "SELECT "+expr+" FROM music_tracks t JOIN music_albums al ON al.id=t.album_id WHERE t.id=?", id)
}

func (m *Module) track(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	if !audiocore.ValidID(r.PathValue("id")) {
		return audiocore.ErrNotFound
	}
	ts, e := loadTracks(r.Context(), m.app.Read(), "WHERE t.id=?", p.AccountID, r.PathValue("id"))
	if e != nil {
		return e
	}
	if len(ts) == 0 {
		return sql.ErrNoRows
	}
	writeJSON(w, r, ts[0])
	return nil
}

func (m *Module) albums(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	l, e := parseList(r, []string{"title", "name", "artist", "year", "added", "random"}, "title", 100, 50)
	if e != nil {
		return e
	}
	l.where("al.available=1")
	if e = m.libraryFilter(l, "al.library_id"); e != nil {
		return e
	}
	if v, ok, e := l.idParam("artist"); e != nil {
		return e
	} else if ok {
		l.where("(al.artist_id=? OR EXISTS(SELECT 1 FROM music_tracks t JOIN music_track_artists ta ON ta.track_id=t.id WHERE t.album_id=al.id AND t.available=1 AND ta.artist_id=?))", v, v)
	}
	if v, ok, e := l.idParam("genre"); e != nil {
		return e
	} else if ok {
		l.where("EXISTS(SELECT 1 FROM music_tracks t JOIN music_track_genres tg ON tg.track_id=t.id WHERE t.album_id=al.id AND t.available=1 AND tg.genre_id=?)", v)
	}
	if e = years(l, "al.year"); e != nil {
		return e
	}
	if v, ok, e := l.boolParam("favourite"); e != nil {
		return e
	} else if ok {
		l.where("CASE WHEN EXISTS(SELECT 1 FROM music_favourites f WHERE f.account_id=? AND f.kind='album' AND f.item_id=al.id) THEN 1 ELSE 0 END=?", p.AccountID, v)
	}
	if v, ok, e := l.boolParam("compilation"); e != nil {
		return e
	} else if ok {
		l.where("al.compilation=?", v)
	}
	exprs := map[string]string{"title": "al.sort_title", "name": "al.sort_title", "artist": "aa.sort_name", "year": "al.year", "added": "al.added_ns"}
	tail, e := l.page("al.id", exprs, map[string]bool{"title": true, "name": true, "artist": true})
	if e != nil {
		return e
	}
	join, cond, scope, e := m.scope(r.Context(), p, "al")
	if e != nil {
		return e
	}
	if l.sort == "artist" {
		join += " JOIN music_artists aa ON aa.id=al.artist_id"
	}
	var ids []string
	var keys map[string]int64
	if l.sort == "random" {
		ids, keys, e = l.randomPage(r.Context(), m.app.Read(), "SELECT al.id,al.shuffle FROM music_albums al"+join+" WHERE "+cond+tail, append([]any{scope}, l.args...)...)
	} else {
		ids, e = pageIDs(r.Context(), m.app.Read(), "SELECT al.id FROM music_albums al"+join+" WHERE "+cond+tail, append([]any{scope}, l.args...)...)
	}
	if e != nil {
		return e
	}
	as, e := loadAlbums(r.Context(), m.app.Read(), "WHERE al.id IN ("+placeholders(max(1, len(ids)))+")", append([]any{p.AccountID}, idArgs(ids)...)...)
	if e != nil {
		return e
	}
	as = inOrder(ids, as, func(a Album) string { return a.ID })
	next := l.next(len(as), func(i int) (any, string) {
		if keys != nil {
			return keys[as[i].ID], as[i].ID
		}
		expr := map[string]string{"title": "al.sort_title", "name": "al.sort_title", "artist": "aa.sort_name", "year": "al.year", "added": "al.added_ns"}[l.sort]
		return m.sortKey(r, l, "SELECT "+expr+" FROM music_albums al JOIN music_artists aa ON aa.id=al.artist_id WHERE al.id=?", as[i].ID), as[i].ID
	})
	writeJSON(w, r, map[string]any{"albums": as[:min(len(as), l.limit)], "next_cursor": next})
	return nil
}

func (m *Module) album(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	id := r.PathValue("id")
	if !audiocore.ValidID(id) {
		return audiocore.ErrNotFound
	}
	ctx := r.Context()
	tx, e := m.app.ReadTx(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	as, e := loadAlbums(ctx, tx, "WHERE al.id=? AND al.available=1", p.AccountID, id)
	if e != nil {
		return e
	}
	if len(as) == 0 {
		return sql.ErrNoRows
	}
	ts, e := loadTracks(ctx, tx, "WHERE t.album_id=? AND t.available=1 ORDER BY t.disc,t.number,t.path,t.id", p.AccountID, id)
	if e != nil {
		return e
	}
	writeJSON(w, r, map[string]any{"album": as[0], "tracks": ts})
	return nil
}

func (m *Module) artists(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	l, e := parseList(r, []string{"name", "added", "random"}, "name", 100, 50)
	if e != nil {
		return e
	}
	lib := l.q.Get("library")
	if lib != "" && !validLabel(lib) {
		return invalid
	}
	if lib != "" {
		l.where(`(EXISTS(SELECT 1 FROM music_albums al WHERE al.artist_id=a.id AND al.available=1 AND al.library_id=?)
 OR EXISTS(SELECT 1 FROM music_track_artists ta JOIN music_tracks t ON t.id=ta.track_id WHERE ta.artist_id=a.id AND t.available=1 AND t.library_id=?))`, lib, lib)
	}
	if v, ok, e := l.idParam("genre"); e != nil {
		return e
	} else if ok {
		l.where(`EXISTS(SELECT 1 FROM music_track_artists ta JOIN music_tracks t ON t.id=ta.track_id JOIN music_track_genres tg ON tg.track_id=t.id
 JOIN grants g2 ON g2.library_id=t.library_id AND g2.account_id=?1 WHERE ta.artist_id=a.id AND t.available=1 AND tg.genre_id=?)`, v)
	}
	if v, ok, e := l.boolParam("favourite"); e != nil {
		return e
	} else if ok {
		l.where("CASE WHEN EXISTS(SELECT 1 FROM music_favourites f WHERE f.account_id=?1 AND f.kind='artist' AND f.item_id=a.id) THEN 1 ELSE 0 END=?", v)
	}
	switch l.q.Get("role") {
	case "", "any":
	case "album_artist":
		l.where("EXISTS(SELECT 1 FROM music_albums al JOIN grants g2 ON g2.library_id=al.library_id AND g2.account_id=?1 WHERE al.artist_id=a.id AND al.available=1)")
	default:
		return invalid
	}
	tail, e := l.page("a.id", map[string]string{"name": "a.sort_name", "added": "a.added_ns"}, map[string]bool{"name": true})
	if e != nil {
		return e
	}
	var ids []string
	var keys map[string]int64
	if l.sort == "random" {
		ids, keys, e = l.randomPage(r.Context(), m.app.Read(), "SELECT a.id,a.shuffle FROM music_artists a WHERE "+visibleArtist+tail, append([]any{p.AccountID}, l.args...)...)
	} else {
		ids, e = pageIDs(r.Context(), m.app.Read(), "SELECT a.id FROM music_artists a WHERE "+visibleArtist+tail, append([]any{p.AccountID}, l.args...)...)
	}
	if e != nil {
		return e
	}
	as, e := loadArtists(r.Context(), m.app.Read(), "AND a.id IN ("+placeholders(max(1, len(ids)))+")", append([]any{p.AccountID}, idArgs(ids)...)...)
	if e != nil {
		return e
	}
	as = inOrder(ids, as, func(a Artist) string { return a.ID })
	next := l.next(len(as), func(i int) (any, string) {
		if keys != nil {
			return keys[as[i].ID], as[i].ID
		}
		expr := map[string]string{"name": "a.sort_name", "added": "a.added_ns"}[l.sort]
		return m.sortKey(r, l, "SELECT "+expr+" FROM music_artists a WHERE a.id=?", as[i].ID), as[i].ID
	})
	writeJSON(w, r, map[string]any{"artists": as[:min(len(as), l.limit)], "next_cursor": next})
	return nil
}

func (m *Module) artist(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	id := r.PathValue("id")
	if !audiocore.ValidID(id) {
		return audiocore.ErrNotFound
	}
	ctx := r.Context()
	tx, e := m.app.ReadTx(ctx)
	if e != nil {
		return e
	}
	defer tx.Rollback()
	as, e := loadArtists(ctx, tx, "AND a.id=?", p.AccountID, id)
	if e != nil {
		return e
	}
	if len(as) == 0 {
		return sql.ErrNoRows
	}
	own, e := loadAlbums(ctx, tx, "WHERE al.artist_id=? AND al.available=1 ORDER BY al.year,lower(al.sort_title),al.id", p.AccountID, id)
	if e != nil {
		return e
	}
	appears, e := loadAlbums(ctx, tx, `WHERE al.artist_id<>? AND al.available=1 AND EXISTS(SELECT 1 FROM music_tracks t JOIN music_track_artists ta ON ta.track_id=t.id
 WHERE t.album_id=al.id AND t.available=1 AND ta.artist_id=?) ORDER BY al.year,lower(al.sort_title),al.id`, p.AccountID, id, id)
	if e != nil {
		return e
	}
	writeJSON(w, r, map[string]any{"artist": as[0], "albums": own, "appears_on": appears})
	return nil
}

func (m *Module) genres(w http.ResponseWriter, r *http.Request, p audiocore.Principal) error {
	l, e := parseList(r, []string{"name"}, "name", 500, 200)
	if e != nil {
		return e
	}
	lib := l.q.Get("library")
	if lib != "" && !validLabel(lib) {
		return invalid
	}
	tail, e := l.page("ge.id", map[string]string{"name": "ge.name"}, map[string]bool{"name": true})
	if e != nil {
		return e
	}
	gs, e := loadGenres(r.Context(), m.app.Read(), tail, append([]any{p.AccountID, lib}, l.args...)...)
	if e != nil {
		return e
	}
	next := l.next(len(gs), func(i int) (any, string) { return gs[i].Name, gs[i].ID })
	writeJSON(w, r, map[string]any{"genres": gs[:min(len(gs), l.limit)], "next_cursor": next})
	return nil
}
