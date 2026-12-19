package library

// This file holds the one hand-written item query. Item lists need dynamic
// WHERE and ORDER BY clauses that sqlc cannot express; the SQL here is built
// only from the fixed fragments below, with every request value bound as a
// named parameter. Nothing from a request is ever interpolated.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
)

// Sort orders for ListItems.
const (
	SortByTitle     = "title"
	SortByAdded     = "added"
	SortByYear      = "year"
	SortByPremiered = "premiered"
	SortByRating    = "rating"
	// sortByIndex is the natural order of seasons and episodes.
	sortByIndex = "index"
)

// sortKey is the SQL expression of a sort's key, per direction. Keys are
// paired with the item id for keyset paging. Every key but "added" is TEXT;
// composite keys fold sort_title in so ties read naturally. A NULL year,
// premiere date or rating becomes '~' ascending and '!' descending, so items
// without a value come last in both directions. The expressions are
// repeated verbatim in the items_library_kind_* indexes of the schema, which
// is what lets a single-library, single-kind browse read in index order.
type sortKey struct{ asc, desc string }

func nullsLast(col, val string) sortKey {
	k := func(null string) string {
		return `(CASE WHEN ` + col + ` IS NULL THEN '` + null + `' ELSE ` + val + ` END || '|' || i.sort_title)`
	}
	return sortKey{asc: k("~"), desc: k("!")}
}

var sortKeys = map[string]sortKey{
	SortByTitle:     {`i.sort_title`, `i.sort_title`},
	SortByAdded:     {`i.added_at`, `i.added_at`},
	SortByYear:      nullsLast(`i.year`, `printf('%06d', i.year)`),
	SortByPremiered: nullsLast(`i.premiered`, `i.premiered`),
	SortByRating:    nullsLast(`i.community_rating`, `printf('%08.3f', i.community_rating)`),
	sortByIndex: {
		`printf('%06d|%09d|', COALESCE(i.season_number, 0), COALESCE(i.index_number, 0)) || i.sort_title`,
		`printf('%06d|%09d|', COALESCE(i.season_number, 0), COALESCE(i.index_number, 0)) || i.sort_title`,
	},
}

func (k sortKey) expr(desc bool) string {
	if desc {
		return k.desc
	}
	return k.asc
}

var (
	itemKinds      = []string{ItemMovie, ItemSeries, ItemSeason, ItemEpisode, ItemVideo, ItemChannel, ItemExtra}
	containerKinds = []string{ItemSeries, ItemSeason, ItemChannel}
	// topLevelKinds is what a library browse shows when no kind or parent
	// is given.
	topLevelKinds = []string{ItemMovie, ItemSeries, ItemChannel}
)

func isContainer(kind string) bool { return slices.Contains(containerKinds, kind) }

// ItemFilter selects and orders items for ListItems. Zero values mean "no
// constraint". With neither Kinds nor ParentID set, only top-level kinds
// (movie, series, channel) are listed.
type ItemFilter struct {
	LibraryID string
	Kinds     []string
	ParentID  string
	GenreID   string
	StudioID  string
	PersonID  string
	Year      *int
	YearFrom  *int
	YearTo    *int
	Played    *bool
	Favourite *bool
	Sort      string // SortBy*; default SortByTitle
	Desc      bool

	// Internal constraints used by ListEpisodes and friends.
	seriesID     string
	seasonNumber *int
	allKinds     bool
}

// summarySelect is the column list of an ItemSummary. @uid selects user data; pl is the count of played leaves below a container.
const summarySelect = `SELECT
	i.id, i.library_id, COALESCE(i.title_id,'') AS title_id, i.kind, COALESCE(i.parent_id, '') AS parent_id, COALESCE(i.series_id, '') AS series_id,
	COALESCE(sr.title, '') AS series_title, i.title, i.sort_title, COALESCE(i.original_title, '') AS original_title,
	i.year, COALESCE(i.premiered, '') AS premiered, i.runtime_ms, COALESCE(i.official_rating, '') AS official_rating,
	i.community_rating, i.season_number, i.index_number, i.index_number_end, COALESCE(i.extra_kind, '') AS extra_kind,
	i.child_count, i.added_at, i.updated_at,
	COALESCE(ud.played, 0) AS ud_played, COALESCE(ud.play_count, 0) AS ud_play_count,
	COALESCE(ud.favourite, 0) AS ud_favourite, COALESCE(ud.position_ms, 0) AS ud_position_ms, ud.last_played_at AS ud_last_played_at,
	CASE i.kind
		WHEN 'series' THEN (SELECT COUNT(*) FROM items l JOIN user_data lu ON lu.item_id = l.id AND lu.user_id = @uid AND lu.played = 1
			WHERE l.series_id = i.id AND l.kind = 'episode')
		WHEN 'season' THEN (SELECT COUNT(*) FROM items l JOIN user_data lu ON lu.item_id = l.id AND lu.user_id = @uid AND lu.played = 1
			WHERE l.parent_id = i.id AND l.kind = 'episode')
		WHEN 'channel' THEN (SELECT COUNT(*) FROM items l JOIN user_data lu ON lu.item_id = l.id AND lu.user_id = @uid AND lu.played = 1
			WHERE l.parent_id = i.id AND l.kind = 'video')
		ELSE 0 END AS pl,
	ap.id AS ap_id, ap.etag AS ap_etag, ap.width AS ap_w, ap.height AS ap_h,
	ab.id AS ab_id, ab.etag AS ab_etag, ab.width AS ab_w, ab.height AS ab_h,
	at.id AS at_id, at.etag AS at_etag, at.width AS at_w, at.height AS at_h,
	al.id AS al_id, al.etag AS al_etag, al.width AS al_w, al.height AS al_h`

const summaryFrom = `
FROM items i
LEFT JOIN items sr ON sr.id = i.series_id
LEFT JOIN user_data ud ON ud.user_id = @uid AND ud.item_id = i.id
LEFT JOIN artwork ap ON ap.item_id = i.id AND ap.kind = 'poster'
LEFT JOIN artwork ab ON ab.item_id = i.id AND ab.kind = 'backdrop'
LEFT JOIN artwork at ON at.item_id = i.id AND at.kind = 'thumb'
LEFT JOIN artwork al ON al.item_id = i.id AND al.kind = 'logo'
WHERE 1=1`

// playedExpr is a summary's effective played flag, over the s.* aliases.
// It is an integer (0 or 1), not a comparison, so that it compares with a
// bound integer on Postgres too.
const playedExpr = `(CASE WHEN s.kind IN ('series', 'season', 'channel')
	THEN (CASE WHEN s.child_count > 0 AND s.pl >= s.child_count THEN 1 ELSE 0 END)
	ELSE (CASE WHEN s.ud_played = 1 THEN 1 ELSE 0 END) END)`

// Fixed filter fragments, each with its own named parameter.
const (
	fLibrary  = ` AND i.library_id = @lib`
	fKinds    = ` AND i.kind IN (SELECT value FROM json_each(@kinds))`
	fKind     = ` AND i.kind = @kind` // one kind: lets the browse indexes serve the order
	fParent   = ` AND i.parent_id = @parent`
	fSeries   = ` AND i.series_id = @series`
	fSeason   = ` AND i.season_number = @season`
	fGenre    = ` AND EXISTS (SELECT 1 FROM item_genres g WHERE g.item_id = i.id AND g.genre_id = @genre)`
	fStudio   = ` AND EXISTS (SELECT 1 FROM item_studios st WHERE st.item_id = i.id AND st.studio_id = @studio)`
	fPerson   = ` AND EXISTS (SELECT 1 FROM item_people p WHERE p.item_id = i.id AND p.person_id = @person)`
	fYear     = ` AND i.year = @year`
	fYearFrom = ` AND i.year >= @yfrom`
	fYearTo   = ` AND i.year <= @yto`
	fIDs      = ` AND i.id IN (SELECT value FROM json_each(@ids))`
	fPlayed   = ` AND ` + playedExpr + ` = @played`
	fFav      = ` AND s.ud_favourite = @fav`
	fAfterAsc = ` AND (s.sk, s.id) > (@ck, @cid)`
	fAfterDsc = ` AND (s.sk, s.id) < (@ck, @cid)`
	orderAsc  = ` ORDER BY s.sk, s.id LIMIT @lim`
	orderDesc = ` ORDER BY s.sk DESC, s.id DESC LIMIT @lim`
)

type itemCursor struct {
	Sort  string          `json:"s"`
	Desc  bool            `json:"d"`
	Key   json.RawMessage `json:"k"`
	ID    string          `json:"i"`
	Shape string          `json:"h"` // shapeHash of the query that made it
}

// shapeHash is a short digest of everything that selects and orders a list,
// so a cursor cannot be replayed against a different query.
func shapeHash(parts ...any) string {
	b, err := json.Marshal(parts)
	if err != nil {
		panic(fmt.Sprintf("library: hash cursor shape: %v", err)) // only plain values are hashed
	}
	sum := sha256.Sum256(b)
	return base64.RawURLEncoding.EncodeToString(sum[:9])
}

func (f ItemFilter) shape(sortName string, kinds []string) string {
	ks := slices.Clone(kinds)
	slices.Sort(ks)
	ks = slices.Compact(ks)
	return shapeHash("items", sortName, f.Desc, f.LibraryID, ks, f.ParentID, f.GenreID, f.StudioID, f.PersonID,
		f.Year, f.YearFrom, f.YearTo, f.Played, f.Favourite, f.seriesID, f.seasonNumber)
}

func scopeArgs(a access.Set) (string, []any) {
	args := []any{sql.Named("uid", a.UserID)}
	if a.Unrestricted() {
		return "", args
	}
	if lib, ok := a.View.Single(); ok {
		return " AND i.library_id = @slib", append(args, sql.Named("slib", lib))
	}
	libs, titles := a.View.Args()
	return ` AND (i.library_id IN (SELECT value FROM json_each(@libs)) OR i.title_id IN (SELECT value FROM json_each(@titles)))`, append(args, sql.Named("libs", libs), sql.Named("titles", titles))
}

// itemsQuery is a built item list statement.
type itemsQuery struct {
	sql      string
	args     []any
	sortName string
	shape    string
	limit    int
}

// buildItemsQuery builds the item list statement for f and p from the fixed
// fragments, every value bound.
func buildItemsQuery(a access.Set, f ItemFilter, p Page) (itemsQuery, error) {
	sortName := f.Sort
	if sortName == "" {
		sortName = SortByTitle
	}
	key, ok := sortKeys[sortName]
	if !ok || (sortName == sortByIndex && f.Sort != sortByIndex) {
		return itemsQuery{}, invalid("unknown sort")
	}
	var inner, outer strings.Builder
	scope, args := scopeArgs(a)
	inner.WriteString(summarySelect)
	inner.WriteString(",\n\t" + key.expr(f.Desc) + " AS sk")
	inner.WriteString(summaryFrom + scope)

	kinds := f.Kinds
	if len(kinds) == 0 && f.ParentID == "" && f.seriesID == "" && !f.allKinds {
		kinds = topLevelKinds
	}
	for _, k := range kinds {
		if !slices.Contains(itemKinds, k) {
			return itemsQuery{}, invalid("unknown item kind")
		}
	}
	switch distinct := slices.Compact(slices.Sorted(slices.Values(kinds))); len(distinct) {
	case 0:
	case 1:
		inner.WriteString(fKind)
		args = append(args, sql.Named("kind", distinct[0]))
	default:
		inner.WriteString(fKinds)
		args = append(args, sql.Named("kinds", idsJSON(distinct)))
	}
	add := func(cond bool, frag, name string, v any) {
		if cond {
			inner.WriteString(frag)
			args = append(args, sql.Named(name, v))
		}
	}
	add(f.LibraryID != "", fLibrary, "lib", f.LibraryID)
	add(f.ParentID != "", fParent, "parent", f.ParentID)
	add(f.seriesID != "", fSeries, "series", f.seriesID)
	add(f.seasonNumber != nil, fSeason, "season", derefInt(f.seasonNumber))
	add(f.GenreID != "", fGenre, "genre", f.GenreID)
	add(f.StudioID != "", fStudio, "studio", f.StudioID)
	add(f.PersonID != "", fPerson, "person", f.PersonID)
	add(f.Year != nil, fYear, "year", derefInt(f.Year))
	add(f.YearFrom != nil, fYearFrom, "yfrom", derefInt(f.YearFrom))
	add(f.YearTo != nil, fYearTo, "yto", derefInt(f.YearTo))

	outer.WriteString("SELECT * FROM (")
	outer.WriteString(inner.String())
	outer.WriteString(") AS s WHERE 1 = 1")
	if f.Played != nil {
		outer.WriteString(fPlayed)
		args = append(args, sql.Named("played", boolInt(*f.Played)))
	}
	if f.Favourite != nil {
		outer.WriteString(fFav)
		args = append(args, sql.Named("fav", boolInt(*f.Favourite)))
	}
	shape := f.shape(sortName, kinds)
	if p.Cursor != "" {
		var c itemCursor
		if err := decodeCursor(p.Cursor, &c); err != nil {
			return itemsQuery{}, err
		}
		if c.Sort != sortName || c.Desc != f.Desc || c.ID == "" {
			return itemsQuery{}, invalid("cursor does not match the sort order")
		}
		if c.Shape != shape {
			return itemsQuery{}, invalid("cursor does not match the query")
		}
		key, err := cursorKey(sortName, c.Key)
		if err != nil {
			return itemsQuery{}, err
		}
		if f.Desc {
			outer.WriteString(fAfterDsc)
		} else {
			outer.WriteString(fAfterAsc)
		}
		args = append(args, sql.Named("ck", key), sql.Named("cid", c.ID))
	}
	if f.Desc {
		outer.WriteString(orderDesc)
	} else {
		outer.WriteString(orderAsc)
	}
	limit := p.limit()
	args = append(args, sql.Named("lim", limit+1))
	return itemsQuery{sql: outer.String(), args: args, sortName: sortName, shape: shape, limit: limit}, nil
}

// queryItems runs the item list query for f.
func (s *Store) queryItems(ctx context.Context, a access.Set, f ItemFilter, p Page) (ItemsPage, error) {
	q, err := buildItemsQuery(a, f, p)
	if err != nil {
		return ItemsPage{}, err
	}
	sortName, limit := q.sortName, q.limit
	rows, err := s.db.QueryContext(ctx, q.sql, q.args...)
	if err != nil {
		return ItemsPage{}, fmt.Errorf("library: list items: %w", err)
	}
	defer rows.Close()
	var out ItemsPage
	out.Items = []ItemSummary{}
	var lastKey any
	for rows.Next() {
		var r summaryRow
		var key any
		if err := rows.Scan(append(r.dest(), &key)...); err != nil {
			return ItemsPage{}, fmt.Errorf("library: scan item: %w", err)
		}
		it := r.finish(a)
		if len(out.Items) == limit {
			out.NextCursor = encodeCursor(itemCursor{Sort: sortName, Desc: f.Desc, Key: mustJSON(lastKey), ID: out.Items[limit-1].ID, Shape: q.shape})
			break
		}
		lastKey = key
		out.Items = append(out.Items, it)
	}
	if err := rows.Err(); err != nil {
		return ItemsPage{}, fmt.Errorf("library: list items: %w", err)
	}
	return out, nil
}

func cursorKey(sortName string, raw json.RawMessage) (any, error) {
	if sortName == SortByAdded {
		n, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			return nil, invalid("malformed cursor")
		}
		return n, nil
	}
	var str string
	if err := json.Unmarshal(raw, &str); err != nil {
		return nil, invalid("malformed cursor")
	}
	return str, nil
}

func mustJSON(v any) json.RawMessage {
	if b, ok := v.([]byte); ok {
		v = string(b)
	}
	out, _ := json.Marshal(v)
	return out
}

func derefInt(p *int) int64 {
	if p == nil {
		return 0
	}
	return int64(*p)
}

// summaryScan holds the nullable columns of a summary row while scanning.
type summaryScan struct {
	year, runtime, season, index, indexEnd, lastPlayed sql.NullInt64
	rating                                             sql.NullFloat64
	played, favourite, playedLeaves                    int64
	art                                                [4]artScan
}

type artScan struct {
	id, etag sql.NullString
	w, h     sql.NullInt64
}

func (a artScan) ref() *ArtworkRef {
	if !a.id.Valid {
		return nil
	}
	return &ArtworkRef{ID: a.id.String, ETag: a.etag.String, Width: a.w.Int64, Height: a.h.Int64}
}

// summaryRow scans one summary row: dest() lists the scan targets in
// summarySelect order, finish() turns the nullable buffers into the summary.
type summaryRow struct {
	it ItemSummary
	b  summaryScan
}

func (r *summaryRow) dest() []any {
	it, b := &r.it, &r.b
	d := []any{
		&it.ID, &it.LibraryID, &it.TitleID, &it.Kind, &it.ParentID, &it.SeriesID,
		&it.SeriesTitle, &it.Title, &it.SortTitle, &it.OriginalTitle,
		&b.year, &it.Premiered, &b.runtime, &it.OfficialRating,
		&b.rating, &b.season, &b.index, &b.indexEnd, &it.ExtraKind,
		&it.ChildCount, &it.AddedAt, &it.UpdatedAt,
		&b.played, &it.UserData.PlayCount, &b.favourite, &it.UserData.PositionMs, &b.lastPlayed,
		&b.playedLeaves,
	}
	for i := range b.art {
		d = append(d, &b.art[i].id, &b.art[i].etag, &b.art[i].w, &b.art[i].h)
	}
	return d
}

func (r *summaryRow) finish(a access.Set) ItemSummary {
	it, b := r.it, &r.b
	it.CanDownload = a.Can(access.Download, access.Ref{LibraryID: it.LibraryID, TitleID: it.TitleID})
	it.Year = intPtr(b.year)
	it.RuntimeMs = int64Ptr(b.runtime)
	it.CommunityRating = floatPtr(b.rating)
	it.SeasonNumber = intPtr(b.season)
	it.IndexNumber = intPtr(b.index)
	it.IndexNumberEnd = intPtr(b.indexEnd)
	it.UserData.Favourite = b.favourite == 1
	it.UserData.LastPlayedAt = int64Ptr(b.lastPlayed)
	if isContainer(it.Kind) {
		it.UserData.UnplayedCount = max(it.ChildCount-b.playedLeaves, 0)
		it.UserData.Played = it.ChildCount > 0 && it.UserData.UnplayedCount == 0
	} else {
		it.UserData.Played = b.played == 1
	}
	it.Artwork = ItemArtwork{Poster: b.art[0].ref(), Backdrop: b.art[1].ref(), Thumb: b.art[2].ref(), Logo: b.art[3].ref()}
	return it
}

// loadSummaries returns the visible items among ids, in the order of ids.
// Invisible or unknown ids are dropped.
func (s *Store) loadSummaries(ctx context.Context, a access.Set, ids []string) ([]ItemSummary, error) {
	out := []ItemSummary{}
	if len(ids) == 0 {
		return out, nil
	}
	scope, args := scopeArgs(a)
	q := summarySelect + summaryFrom + scope + fIDs
	rows, err := s.db.QueryContext(ctx, q, append(args, sql.Named("ids", idsJSON(ids)))...)
	if err != nil {
		return nil, fmt.Errorf("library: load items: %w", err)
	}
	defer rows.Close()
	byID := make(map[string]ItemSummary, len(ids))
	for rows.Next() {
		var r summaryRow
		if err := rows.Scan(r.dest()...); err != nil {
			return nil, fmt.Errorf("library: scan item: %w", err)
		}
		it := r.finish(a)
		byID[it.ID] = it
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("library: load items: %w", err)
	}
	for _, id := range ids {
		if it, ok := byID[id]; ok {
			out = append(out, it)
			delete(byID, id) // a repeated id appears once
		}
	}
	return out, nil
}

// loadSummary returns one visible item or ErrNotFound.
func (s *Store) loadSummary(ctx context.Context, a access.Set, id string) (ItemSummary, error) {
	var r summaryRow
	err := s.db.QueryRowContext(ctx, summarySelect+summaryFrom+" AND i.id = @id", sql.Named("uid", a.UserID), sql.Named("id", id)).Scan(r.dest()...)
	if err == sql.ErrNoRows || err == nil && !a.Can(access.View, access.Ref{LibraryID: r.it.LibraryID, TitleID: r.it.TitleID}) {
		return ItemSummary{}, ErrNotFound
	}
	if err != nil {
		return ItemSummary{}, err
	}
	return r.finish(a), nil
}
