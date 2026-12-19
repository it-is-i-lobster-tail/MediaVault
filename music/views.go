package music

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// Response shapes follow shared/audiocore/api/audio.yaml (Artist, Album, MusicTrack, Genre).

type Ref struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}
type AlbumRef struct {
	ID    string `json:"id"`
	Title string `json:"title"`
}

type TrackGain struct {
	TrackGain *float64 `json:"track_gain_db"`
	TrackPeak *float64 `json:"track_peak"`
	AlbumGain *float64 `json:"album_gain_db"`
	AlbumPeak *float64 `json:"album_peak"`
}
type TrackMB struct {
	Recording *string  `json:"recording_id"`
	Track     *string  `json:"track_id"`
	Release   *string  `json:"release_id"`
	Artists   []string `json:"artist_ids"`
}

type Track struct {
	ID          string    `json:"id"`
	Version     string    `json:"audio_version"`
	LibraryID   string    `json:"library_id"`
	Title       string    `json:"title"`
	Artists     []Ref     `json:"artists"`
	Album       AlbumRef  `json:"album"`
	AlbumArtist Ref       `json:"album_artist"`
	Compilation bool      `json:"compilation"`
	Disc        int       `json:"disc_number"`
	Number      int       `json:"track_number"`
	Year        *int      `json:"year"`
	Genres      []string  `json:"genres"`
	DurationMS  int64     `json:"duration_ms"`
	Codec       string    `json:"codec"`
	Bitrate     int       `json:"bitrate_kbps"`
	SampleRate  int       `json:"sample_rate_hz"`
	BitDepth    *int      `json:"bit_depth"`
	Channels    int       `json:"channels"`
	Lossless    bool      `json:"lossless"`
	ReplayGain  TrackGain `json:"replaygain"`
	MusicBrainz TrackMB   `json:"musicbrainz"`
	Artwork     *string   `json:"artwork_hash"`
	Available   bool      `json:"available"`
	AddedAt     string    `json:"added_at"`
	Favourite   bool      `json:"favourite"`
	Rating      *int      `json:"rating"`
}

type AlbumGain struct {
	Gain *float64 `json:"gain_db"`
	Peak *float64 `json:"peak"`
}
type AlbumMB struct {
	Release      *string `json:"release_id"`
	ReleaseGroup *string `json:"release_group_id"`
}
type Album struct {
	ID           string    `json:"id"`
	LibraryID    string    `json:"library_id"`
	Title        string    `json:"title"`
	SortTitle    string    `json:"sort_title"`
	AlbumArtist  Ref       `json:"album_artist"`
	Compilation  bool      `json:"compilation"`
	Year         *int      `json:"year"`
	OriginalYear *int      `json:"original_year"`
	Genres       []string  `json:"genres"`
	DiscCount    int       `json:"disc_count"`
	TrackCount   int       `json:"track_count"`
	DurationMS   int64     `json:"duration_ms"`
	ReplayGain   AlbumGain `json:"replaygain"`
	MusicBrainz  AlbumMB   `json:"musicbrainz"`
	Artwork      *string   `json:"artwork_hash"`
	AddedAt      string    `json:"added_at"`
	Favourite    bool      `json:"favourite"`
	Rating       *int      `json:"rating"`
	available    bool
}

type Artist struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	SortName   string  `json:"sort_name"`
	MBID       *string `json:"musicbrainz_artist_id"`
	Artwork    *string `json:"artwork_hash"`
	AlbumCount int     `json:"album_count"`
	TrackCount int     `json:"track_count"`
	Favourite  bool    `json:"favourite"`
}

type Genre struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	AlbumCount int    `json:"album_count"`
	TrackCount int    `json:"track_count"`
}

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
func optInt(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}
func optRating(n sql.NullInt64) *int {
	if !n.Valid {
		return nil
	}
	v := int(n.Int64)
	return &v
}
func optFloat(n sql.NullFloat64) *float64 {
	if !n.Valid {
		return nil
	}
	return &n.Float64
}

type querier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func placeholders(n int) string {
	// The last grant can disappear between sync pages. IN () is invalid on
	// PostgreSQL. An empty subquery preserves IN and NOT IN semantics.
	if n == 0 {
		return "SELECT NULL WHERE 1=0"
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func anyArgs(v []string) []any {
	out := make([]any, len(v))
	for i, s := range v {
		out[i] = s
	}
	return out
}

// granted is the join that limits a library-scoped row x to the account.
const trackCols = `t.id,t.version,t.library_id,t.title,t.album_id,al.title,al.artist_id,aa.name,t.compilation,t.disc,t.number,t.year,t.duration_ms,t.codec,t.bitrate_kbps,t.sample_rate,
 t.bit_depth,t.channels,t.lossless,t.rg_track_gain,t.rg_track_peak,t.rg_album_gain,t.rg_album_peak,t.mb_recording,t.mb_track,t.mb_release,t.mb_artists,t.artwork,t.available,t.added_ns,
 EXISTS(SELECT 1 FROM music_favourites f WHERE f.account_id=g.account_id AND f.kind='music_track' AND f.item_id=t.id),
 (SELECT rating FROM music_ratings r WHERE r.account_id=g.account_id AND r.kind='music_track' AND r.item_id=t.id)`

func trackFrom(p audiocore.Principal) string {
	return ` FROM music_tracks t JOIN music_albums al ON al.id=t.album_id JOIN music_artists aa ON aa.id=al.artist_id JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON ` + p.VisibleSQL("t.library_id", "t.album_id") + ``
}

func scanTrack(row interface{ Scan(...any) error }) (Track, error) {
	var t Track
	var year, depth int
	var added int64
	var rec, mbt, rel, mbArtists, art string
	var tg, tp, ag, ap sql.NullFloat64
	var rating sql.NullInt64
	e := row.Scan(&t.ID, &t.Version, &t.LibraryID, &t.Title, &t.Album.ID, &t.Album.Title, &t.AlbumArtist.ID, &t.AlbumArtist.Name, &t.Compilation, &t.Disc, &t.Number, &year, &t.DurationMS,
		&t.Codec, &t.Bitrate, &t.SampleRate, &depth, &t.Channels, &t.Lossless, &tg, &tp, &ag, &ap, &rec, &mbt, &rel, &mbArtists, &art, &t.Available, &added, &t.Favourite, &rating)
	if e != nil {
		return t, e
	}
	t.Year, t.BitDepth, t.Artwork, t.Rating = optInt(year), optInt(depth), optStr(art), optRating(rating)
	t.ReplayGain = TrackGain{optFloat(tg), optFloat(tp), optFloat(ag), optFloat(ap)}
	t.MusicBrainz = TrackMB{Recording: optStr(rec), Track: optStr(mbt), Release: optStr(rel), Artists: []string{}}
	_ = json.Unmarshal([]byte(mbArtists), &t.MusicBrainz.Artists)
	if t.MusicBrainz.Artists == nil {
		t.MusicBrainz.Artists = []string{}
	}
	t.AddedAt = audiocore.Timestamp(added)
	t.Artists, t.Genres = []Ref{}, []string{}
	return t, nil
}

// loadTracks runs a track query and fills artists and genres.
func loadTracks(ctx context.Context, p audiocore.Principal, q querier, where string, args ...any) ([]Track, error) {
	rows, e := q.QueryContext(ctx, "SELECT "+trackCols+trackFrom(p)+" "+where, args...)
	if e != nil {
		return nil, e
	}
	out := []Track{}
	for rows.Next() {
		t, e := scanTrack(rows)
		if e != nil {
			rows.Close()
			return nil, e
		}
		out = append(out, t)
	}
	e = rows.Err()
	rows.Close()
	if e != nil || len(out) == 0 {
		return out, e
	}
	return out, fillTracks(ctx, q, out)
}

func fillTracks(ctx context.Context, q querier, ts []Track) error {
	idx := map[string][]int{}
	ids := make([]string, 0, len(ts))
	for i, t := range ts {
		if idx[t.ID] == nil {
			ids = append(ids, t.ID)
		}
		idx[t.ID] = append(idx[t.ID], i)
	}
	for start := 0; start < len(ids); start += 400 {
		chunk := ids[start:min(start+400, len(ids))]
		rows, e := q.QueryContext(ctx, `SELECT ta.track_id,a.id,a.name FROM music_track_artists ta JOIN music_artists a ON a.id=ta.artist_id WHERE ta.track_id IN (`+placeholders(len(chunk))+`) ORDER BY ta.track_id,ta.ordinal`, anyArgs(chunk)...)
		if e != nil {
			return e
		}
		for rows.Next() {
			var id string
			var r Ref
			if e = rows.Scan(&id, &r.ID, &r.Name); e != nil {
				rows.Close()
				return e
			}
			for _, i := range idx[id] {
				ts[i].Artists = append(ts[i].Artists, r)
			}
		}
		rows.Close()
		rows, e = q.QueryContext(ctx, `SELECT tg.track_id,g.name FROM music_track_genres tg JOIN music_genres g ON g.id=tg.genre_id WHERE tg.track_id IN (`+placeholders(len(chunk))+`) ORDER BY tg.track_id,g.name`, anyArgs(chunk)...)
		if e != nil {
			return e
		}
		for rows.Next() {
			var id, name string
			if e = rows.Scan(&id, &name); e != nil {
				rows.Close()
				return e
			}
			for _, i := range idx[id] {
				ts[i].Genres = append(ts[i].Genres, name)
			}
		}
		rows.Close()
	}
	return nil
}

const albumCols = `al.id,al.library_id,al.title,al.sort_title,al.artist_id,aa.name,al.compilation,al.year,al.original_year,al.disc_count,al.track_count,al.duration_ms,al.rg_gain,al.rg_peak,
 al.mb_release,al.mb_release_group,al.artwork,al.added_ns,al.available,
 EXISTS(SELECT 1 FROM music_favourites f WHERE f.account_id=g.account_id AND f.kind='album' AND f.item_id=al.id),
 (SELECT rating FROM music_ratings r WHERE r.account_id=g.account_id AND r.kind='album' AND r.item_id=al.id)`

func albumFrom(p audiocore.Principal) string {
	return ` FROM music_albums al JOIN music_artists aa ON aa.id=al.artist_id JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON ` + p.VisibleSQL("al.library_id", "al.id") + ``
}

func loadAlbums(ctx context.Context, p audiocore.Principal, q querier, where string, args ...any) ([]Album, error) {
	rows, e := q.QueryContext(ctx, "SELECT "+albumCols+albumFrom(p)+" "+where, args...)
	if e != nil {
		return nil, e
	}
	out := []Album{}
	for rows.Next() {
		var a Album
		var year, orig int
		var added int64
		var rel, grp, art string
		var gain, peak sql.NullFloat64
		var rating sql.NullInt64
		if e = rows.Scan(&a.ID, &a.LibraryID, &a.Title, &a.SortTitle, &a.AlbumArtist.ID, &a.AlbumArtist.Name, &a.Compilation, &year, &orig, &a.DiscCount, &a.TrackCount, &a.DurationMS,
			&gain, &peak, &rel, &grp, &art, &added, &a.available, &a.Favourite, &rating); e != nil {
			rows.Close()
			return nil, e
		}
		a.Year, a.OriginalYear, a.Artwork, a.Rating = optInt(year), optInt(orig), optStr(art), optRating(rating)
		a.ReplayGain = AlbumGain{optFloat(gain), optFloat(peak)}
		a.MusicBrainz = AlbumMB{optStr(rel), optStr(grp)}
		a.AddedAt = audiocore.Timestamp(added)
		a.Genres = []string{}
		out = append(out, a)
	}
	e = rows.Err()
	rows.Close()
	if e != nil || len(out) == 0 {
		return out, e
	}
	idx := map[string][]int{}
	var ids []string
	for i, a := range out {
		if idx[a.ID] == nil {
			ids = append(ids, a.ID)
		}
		idx[a.ID] = append(idx[a.ID], i)
	}
	rows, e = q.QueryContext(ctx, `SELECT DISTINCT t.album_id,g.name FROM music_tracks t JOIN music_track_genres tg ON tg.track_id=t.id JOIN music_genres g ON g.id=tg.genre_id
 WHERE t.available=1 AND t.album_id IN (`+placeholders(len(ids))+`) ORDER BY t.album_id,g.name`, anyArgs(ids)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var id, name string
		if e = rows.Scan(&id, &name); e != nil {
			return nil, e
		}
		for _, i := range idx[id] {
			out[i].Genres = append(out[i].Genres, name)
		}
	}
	return out, rows.Err()
}

// Artist visibility and counts are computed over the account's granted
// libraries only.
func artistCols(p audiocore.Principal) string {
	// Library totals include unshared albums. Derive counts and cover from
	// the visible credits when the viewer has individual titles.
	if len(p.Scope.View.Titles) > 0 {
		albums := " FROM music_albums al WHERE al.artist_id=a.id AND al.available=1 AND " + p.VisibleSQL("al.library_id", "al.id")
		return `a.id,a.name,a.sort_name,a.mbid,
 (SELECT al.artwork` + albums + ` AND al.artwork<>'' ORDER BY al.year DESC,al.id LIMIT 1),
 (SELECT count(*)` + albums + `),
 (SELECT count(DISTINCT t.id) FROM music_tracks t JOIN music_track_artists ta ON ta.track_id=t.id WHERE ta.artist_id=a.id AND t.available=1 AND ` + p.VisibleSQL("t.library_id", "t.album_id") + `),
 EXISTS(SELECT 1 FROM music_favourites f WHERE f.account_id=?1 AND f.kind='artist' AND f.item_id=a.id)`
	}
	return `a.id,a.name,a.sort_name,a.mbid,
 (SELECT s.artwork FROM music_artist_stats s JOIN (SELECT CAST(?1 AS TEXT) AS account_id) g ON ` + p.VisibleSQL("s.library_id", "NULL") + ` WHERE s.artist_id=a.id AND s.artwork<>'' ORDER BY s.artwork_year DESC,s.artwork_album LIMIT 1),
 (SELECT coalesce(sum(s.album_count),0) FROM music_artist_stats s JOIN (SELECT CAST(?1 AS TEXT) AS account_id) g ON ` + p.VisibleSQL("s.library_id", "NULL") + ` WHERE s.artist_id=a.id),
 (SELECT coalesce(sum(s.track_count),0) FROM music_artist_stats s JOIN (SELECT CAST(?1 AS TEXT) AS account_id) g ON ` + p.VisibleSQL("s.library_id", "NULL") + ` WHERE s.artist_id=a.id),
 EXISTS(SELECT 1 FROM music_favourites f WHERE f.account_id=?1 AND f.kind='artist' AND f.item_id=a.id)`
}

// visibleArtist(p) is the condition for an artist with visible music: an
// album artist of an available album or a credit on an available track in a
// granted library (music_artist_stats keeps exactly those rows).
func visibleArtist(p audiocore.Principal) string {
	if len(p.Scope.View.Titles) > 0 {
		return `(CAST(?1 AS TEXT) IS NOT NULL AND (EXISTS(SELECT 1 FROM music_albums al WHERE al.artist_id=a.id AND al.available=1 AND ` + p.VisibleSQL("al.library_id", "al.id") + `)
 OR EXISTS(SELECT 1 FROM music_tracks t JOIN music_track_artists ta ON ta.track_id=t.id WHERE ta.artist_id=a.id AND t.available=1 AND ` + p.VisibleSQL("t.library_id", "t.album_id") + `)))`
	}
	return `EXISTS(SELECT 1 FROM music_artist_stats s JOIN (SELECT CAST(?1 AS TEXT) AS account_id) g ON ` + p.VisibleSQL("s.library_id", "NULL") + ` WHERE s.artist_id=a.id)`
}

// loadArtists runs "SELECT artistCols(p) FROM music_artists a WHERE visible AND
// where"; ?1 is the account and must be the first argument.
func loadArtists(ctx context.Context, p audiocore.Principal, q querier, where string, args ...any) ([]Artist, error) {
	rows, e := q.QueryContext(ctx, "SELECT "+artistCols(p)+" FROM music_artists a WHERE "+visibleArtist(p)+" "+where, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Artist{}
	for rows.Next() {
		var a Artist
		var mbid string
		var art sql.NullString
		if e = rows.Scan(&a.ID, &a.Name, &a.SortName, &mbid, &art, &a.AlbumCount, &a.TrackCount, &a.Favourite); e != nil {
			return nil, e
		}
		a.MBID, a.Artwork = optStr(mbid), optStr(art.String)
		out = append(out, a)
	}
	return out, rows.Err()
}

// genreRows(p) lists genres with visible tracks and their counts from
// music_genre_stats; ?1 account, ?2 library or ”.
func genreRows(p audiocore.Principal) string {
	if len(p.Scope.View.Titles) > 0 {
		return `SELECT ge.id,ge.name,count(DISTINCT t.album_id) AS albums,count(*) AS tracks FROM music_genres ge JOIN music_track_genres tg ON tg.genre_id=ge.id JOIN music_tracks t ON t.id=tg.track_id
 WHERE CAST(?1 AS TEXT) IS NOT NULL AND t.available=1 AND (?2='' OR t.library_id=?2) AND ` + p.VisibleSQL("t.library_id", "t.album_id") + ` GROUP BY ge.id`
	}
	return `SELECT ge.id,ge.name,sum(s.album_count) AS albums,sum(s.track_count) AS tracks FROM music_genres ge JOIN music_genre_stats s ON s.genre_id=ge.id
 JOIN (SELECT CAST(?1 AS TEXT) AS account_id) g ON ` + p.VisibleSQL("s.library_id", "NULL") + ` WHERE (?2='' OR s.library_id=?2) GROUP BY ge.id`
}

// loadGenres lists genres with visible tracks; ?1 account, ?2 library or ”.
func loadGenres(ctx context.Context, p audiocore.Principal, q querier, where string, args ...any) ([]Genre, error) {
	rows, e := q.QueryContext(ctx, "SELECT * FROM ("+genreRows(p)+") ge WHERE tracks>0 "+where, args...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []Genre{}
	for rows.Next() {
		var g Genre
		if e = rows.Scan(&g.ID, &g.Name, &g.AlbumCount, &g.TrackCount); e != nil {
			return nil, e
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// Wrappers in the contract's CatalogItem form.
func wrapTrack(t Track) any   { return audiocore.Wrap("music_track", "track", t) }
func wrapAlbum(a Album) any   { return audiocore.Wrap("album", "album", a) }
func wrapArtist(a Artist) any { return audiocore.Wrap("artist", "artist", a) }
func wrapGenre(g Genre) any   { return audiocore.Wrap("genre", "genre", g) }

// items loads visible items of one kind by ID as CatalogItem wrappers.
func (m *Module) items(ctx context.Context, q querier, p audiocore.Principal, kind string, ids []string) (map[string]any, error) {
	return m.itemsWith(ctx, q, p, kind, ids, false)
}

// itemsWith is items, optionally including unavailable tracks (favourites
// and playlists keep them, flagged available: false).
func (m *Module) itemsWith(ctx context.Context, q querier, p audiocore.Principal, kind string, ids []string, unavailable bool) (map[string]any, error) {
	out := map[string]any{}
	if len(ids) == 0 {
		return out, nil
	}
	in := "(" + placeholders(len(ids)) + ")"
	switch kind {
	case "music_track":
		cond := "WHERE t.available=1 AND t.id IN "
		if unavailable {
			cond = "WHERE t.id IN "
		}
		ts, e := loadTracks(ctx, p, q, cond+in, append([]any{p.AccountID}, anyArgs(ids)...)...)
		for _, t := range ts {
			out[t.ID] = wrapTrack(t)
		}
		return out, e
	case "album":
		as, e := loadAlbums(ctx, p, q, "WHERE al.available=1 AND al.id IN "+in, append([]any{p.AccountID}, anyArgs(ids)...)...)
		for _, a := range as {
			out[a.ID] = wrapAlbum(a)
		}
		return out, e
	case "artist":
		as, e := loadArtists(ctx, p, q, "AND a.id IN "+in, append([]any{p.AccountID}, anyArgs(ids)...)...)
		for _, a := range as {
			out[a.ID] = wrapArtist(a)
		}
		return out, e
	case "genre":
		gs, e := loadGenres(ctx, p, q, "AND ge.id IN "+in, append([]any{p.AccountID, ""}, anyArgs(ids)...)...)
		for _, g := range gs {
			out[g.ID] = wrapGenre(g)
		}
		return out, e
	}
	return out, nil
}
