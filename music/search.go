package music

import (
	"context"
	"database/sql"
	"iter"
	"slices"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
)

// Music search is the in-memory index "music" (shared/search), fed by the
// search change feed: every write that changes what a document says, or
// whether it exists, records the document in its own transaction.
//
// A document's scope is a library. Tracks and albums belong to one; artists
// and genres are shared by every library, so each has one document per
// library it has visible music in (a music_artist_stats or
// music_genre_stats row), with the id "<artist or genre id>@<library>".
// The index then filters by the caller's grants exactly as for tracks, and
// an artist known only in a library the caller cannot see never fills a
// place in the top hits. The database's grant check when the hits are
// loaded stays the authority. Playlists belong to an account, which the
// scope rule cannot express, so they stay a database lookup.

// searchSchema: an exact word in the name or title is worth twice one in
// the extra text (an album's artist; a track's artists and album).
var searchSchema = search.Schema{Name: audiocore.ScopeMusic, Fields: []search.Field{
	{Name: "name", Weight: 1}, {Name: "extra", Weight: 0.5},
}}

// searchTie orders equal scores: artists, albums, tracks, then genres.
var searchTie = map[string]int64{"artist": 4, "album": 3, "music_track": 2, "genre": 1}

// searchKinds are the kinds the index holds, in tie order.
var searchKinds = []string{"artist", "album", "music_track", "genre"}

// searchQueries select, per kind, (ref, library, name, extra) of every
// present document; a further condition is appended with AND.
var searchQueries = map[string]string{
	"music_track": `SELECT t.id,t.library_id,t.title,coalesce((SELECT group_concat(a.name,' ') FROM music_track_artists ta JOIN music_artists a ON a.id=ta.artist_id WHERE ta.track_id=t.id),'')||' '||al.title
 FROM music_tracks t JOIN music_albums al ON al.id=t.album_id WHERE t.available=1`,
	"album":  `SELECT al.id,al.library_id,al.title,a.name FROM music_albums al JOIN music_artists a ON a.id=al.artist_id WHERE al.available=1`,
	"artist": `SELECT s.artist_id,s.library_id,a.name,'' FROM music_artist_stats s JOIN music_artists a ON a.id=s.artist_id WHERE 1=1`,
	"genre":  `SELECT s.genre_id,s.library_id,g.name,'' FROM music_genre_stats s JOIN music_genres g ON g.id=s.genre_id WHERE s.track_count>0`,
}

// searchRefColumn is the column a kind's query is narrowed by ref with.
var searchRefColumn = map[string]string{"music_track": "t.id", "album": "al.id", "artist": "s.artist_id", "genre": "s.genre_id"}

// searchLibColumn is the column a kind's query is narrowed by library with.
var searchLibColumn = map[string]string{"music_track": "t.library_id", "album": "al.library_id", "artist": "s.library_id", "genre": "s.library_id"}

// perLibrary reports whether kind has one document per library.
func perLibrary(kind string) bool { return kind == "artist" || kind == "genre" }

// searchDocID is the index id of kind's ref in library lib.
func searchDocID(kind, ref, lib string) string {
	if perLibrary(kind) {
		return ref + "@" + lib
	}
	return ref
}

// searchRef is the catalog id behind an index id. Artist and genre ids are
// hex, so the first "@" ends them whatever the library id holds.
func searchRef(kind, id string) string {
	if perLibrary(kind) {
		ref, _, _ := strings.Cut(id, "@")
		return ref
	}
	return id
}

// openSearch makes the index and hands it to the host with its source.
func (m *Module) openSearch(a *audiocore.App) error {
	ix, e := search.New(searchSchema)
	if e != nil {
		return e
	}
	if e = a.RegisterSearchIndex(audiocore.ScopeMusic, audiocore.SearchIndex{Index: ix, Source: feed.Source{All: m.allSearchDocs, Load: m.loadSearchDocs}}); e != nil {
		_ = ix.Close()
		return e
	}
	m.ix = ix
	return nil
}

func scanSearchDoc(kind string, rows *sql.Rows) (search.Document, error) {
	var ref, lib, name, extra string
	if e := rows.Scan(&ref, &lib, &name, &extra); e != nil {
		return search.Document{}, e
	}
	return search.Document{Kind: kind, ID: searchDocID(kind, ref, lib), Scope: lib, Fields: []string{name, extra}, Tie: searchTie[kind]}, nil
}

// allSearchDocs streams every document, kind by kind, outside any
// transaction.
func (m *Module) allSearchDocs(ctx context.Context) iter.Seq2[search.Document, error] {
	return func(yield func(search.Document, error) bool) {
		for _, kind := range searchKinds {
			rows, e := m.app.Read().QueryContext(ctx, searchQueries[kind])
			if e != nil {
				yield(search.Document{}, e)
				return
			}
			for rows.Next() {
				d, e := scanSearchDoc(kind, rows)
				if e != nil {
					rows.Close()
					yield(search.Document{}, e)
					return
				}
				if !yield(d, nil) {
					rows.Close()
					return
				}
			}
			e = rows.Err()
			rows.Close()
			if e != nil {
				yield(search.Document{}, e)
				return
			}
		}
	}
}

// loadSearchDocs returns the current documents of keys; a key left out is
// deleted from the index.
func (m *Module) loadSearchDocs(ctx context.Context, tx *sql.Tx, keys []feed.Key) ([]search.Document, error) {
	byKind := map[string][]string{}
	want := map[feed.Key]bool{}
	for _, k := range keys {
		if _, ok := searchQueries[k.Kind]; !ok {
			continue // not a music kind: nothing to load, so it is deleted
		}
		ref := searchRef(k.Kind, k.ID)
		if !slices.Contains(byKind[k.Kind], ref) {
			byKind[k.Kind] = append(byKind[k.Kind], ref)
		}
		want[k] = true
	}
	var out []search.Document
	for _, kind := range searchKinds {
		refs := byKind[kind]
		if len(refs) == 0 {
			continue
		}
		rows, e := tx.QueryContext(ctx, searchQueries[kind]+" AND "+searchRefColumn[kind]+" IN ("+placeholders(len(refs))+")", anyArgs(refs)...)
		if e != nil {
			return nil, e
		}
		for rows.Next() {
			d, e := scanSearchDoc(kind, rows)
			if e != nil {
				rows.Close()
				return nil, e
			}
			// An artist or genre is read in every library; only the
			// libraries asked for are answered.
			if want[feed.Key{Kind: d.Kind, ID: d.ID}] {
				out = append(out, d)
			}
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return nil, e
		}
	}
	return out, nil
}

// searchRecorder records search changes in one write transaction, each
// document once.
type searchRecorder struct {
	tx   *sql.Tx
	seen map[feed.Key]bool
}

func newSearchRecorder(tx *sql.Tx) *searchRecorder {
	return &searchRecorder{tx: tx, seen: map[feed.Key]bool{}}
}

func (r *searchRecorder) add(ctx context.Context, kind, id string) error {
	k := feed.Key{Kind: kind, ID: id}
	if r.seen[k] {
		return nil
	}
	r.seen[k] = true
	return db.RecordSearchChange(ctx, r.tx, audiocore.ScopeMusic, kind, id)
}

// addQuery records kind for every id the query returns (ids of tracks or
// albums, or libraries of the per-library ref).
func (r *searchRecorder) addQuery(ctx context.Context, kind, ref, query string, args ...any) error {
	rows, e := r.tx.QueryContext(ctx, query, args...)
	if e != nil {
		return e
	}
	var ids []string
	for rows.Next() {
		var v string
		if e = rows.Scan(&v); e != nil {
			rows.Close()
			return e
		}
		if perLibrary(kind) {
			v = searchDocID(kind, ref, v)
		}
		ids = append(ids, v)
	}
	e = rows.Err()
	rows.Close()
	if e != nil {
		return e
	}
	for _, id := range ids {
		if e = r.add(ctx, kind, id); e != nil {
			return e
		}
	}
	return nil
}

// searchSnapshot is the text of a library's albums, artists and genres as
// the index holds it, so an import can record exactly the documents whose
// text or presence it changed. Tracks are found by their fingerprints.
type searchSnapshot map[string]map[string]string // kind -> ref -> name\x00extra

func takeSearchSnapshot(ctx context.Context, tx *sql.Tx, lib string) (searchSnapshot, error) {
	s := searchSnapshot{}
	for _, kind := range []string{"album", "artist", "genre"} {
		rows, e := tx.QueryContext(ctx, searchQueries[kind]+" AND "+searchLibColumn[kind]+"=?", lib)
		if e != nil {
			return nil, e
		}
		m := map[string]string{}
		for rows.Next() {
			var ref, l, name, extra string
			if e = rows.Scan(&ref, &l, &name, &extra); e != nil {
				rows.Close()
				return nil, e
			}
			m[ref] = name + "\x00" + extra
		}
		e = rows.Err()
		rows.Close()
		if e != nil {
			return nil, e
		}
		s[kind] = m
	}
	return s, nil
}

// recordSnapshotChanges records the albums, artists and genres of lib that
// appeared, vanished or changed text between before and after. A renamed
// artist or genre is shared by other libraries, and its name is part of
// album and track documents, so those are recorded too; an album whose
// text changed records its tracks, whose extra text holds the album title.
func (r *searchRecorder) recordSnapshotChanges(ctx context.Context, lib string, before, after searchSnapshot) error {
	for _, kind := range []string{"album", "artist", "genre"} {
		b, a := before[kind], after[kind]
		var changed, renamed []string
		for ref, text := range a {
			if old, ok := b[ref]; !ok {
				changed = append(changed, ref)
			} else if old != text {
				changed, renamed = append(changed, ref), append(renamed, ref)
			}
		}
		for ref := range b {
			if _, ok := a[ref]; !ok {
				changed = append(changed, ref)
			}
		}
		slices.Sort(changed)
		slices.Sort(renamed)
		for _, ref := range changed {
			if e := r.add(ctx, kind, searchDocID(kind, ref, lib)); e != nil {
				return e
			}
		}
		for _, ref := range renamed {
			var e error
			switch kind {
			case "album":
				e = r.addQuery(ctx, "music_track", ref, "SELECT id FROM music_tracks WHERE album_id=? AND available=1 ORDER BY id", ref)
			case "artist":
				if e = r.addQuery(ctx, "artist", ref, "SELECT library_id FROM music_artist_stats WHERE artist_id=? ORDER BY library_id", ref); e != nil {
					return e
				}
				if e = r.addQuery(ctx, "album", ref, "SELECT id FROM music_albums WHERE artist_id=? AND available=1 ORDER BY id", ref); e != nil {
					return e
				}
				e = r.addQuery(ctx, "music_track", ref, "SELECT DISTINCT t.id FROM music_track_artists ta JOIN music_tracks t ON t.id=ta.track_id WHERE ta.artist_id=? AND t.available=1 ORDER BY t.id", ref)
			case "genre":
				e = r.addQuery(ctx, "genre", ref, "SELECT library_id FROM music_genre_stats WHERE genre_id=? AND track_count>0 ORDER BY library_id", ref)
			}
			if e != nil {
				return e
			}
		}
	}
	return nil
}

// SearchScope is the music product's search.
func (m *Module) SearchScope() string { return audiocore.ScopeMusic }

// SearchKinds are the kinds a music search returns: playlists and genres
// are music.
func (m *Module) SearchKinds() []string {
	return []string{"artist", "album", "music_track", "genre", "playlist"}
}

// Search asks the index for artists, albums, tracks and genres in the
// caller's granted libraries, loads them under the grants (a hit no longer
// visible is dropped), and adds the caller's own playlists from the
// database, scored by playlistScore.
func (m *Module) Search(ctx context.Context, p audiocore.Principal, sq audiocore.SearchQuery) ([]audiocore.SearchHit, error) {
	out := []audiocore.SearchHit{}
	q, limit := sq.Text, sq.Limit
	if strings.TrimSpace(q) == "" || len(q) > 200 || limit < 1 {
		return out, nil
	}
	var kinds []string
	for _, k := range searchKinds {
		if sq.Wants(k) {
			kinds = append(kinds, k)
		}
	}
	if len(kinds) > 0 && m.ix != nil {
		libs, e := grantedLibraries(ctx, m.app.Read(), p.AccountID)
		if e != nil {
			return nil, e
		}
		if len(libs) > 0 {
			hits, e := m.indexHits(ctx, p, libs, kinds, q, limit)
			if e != nil {
				return nil, e
			}
			out = append(out, hits...)
		}
	}
	if sq.Wants("playlist") {
		pls, e := m.searchPlaylists(ctx, p, q, limit)
		if e != nil {
			return nil, e
		}
		out = append(out, pls...)
	}
	// Index hits come first, so they stay ahead of playlists of equal score.
	slices.SortStableFunc(out, func(a, b audiocore.SearchHit) int {
		switch {
		case a.Score > b.Score:
			return -1
		case a.Score < b.Score:
			return 1
		}
		return 0
	})
	return out[:min(len(out), limit)], nil
}

func grantedLibraries(ctx context.Context, q querier, account string) ([]string, error) {
	rows, e := q.QueryContext(ctx, "SELECT library_id FROM grants WHERE account_id=? ORDER BY library_id", account)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var l string
		if e = rows.Scan(&l); e != nil {
			return nil, e
		}
		out = append(out, l)
	}
	return out, rows.Err()
}

// indexHits searches the index and loads the hits, best first. It asks the
// index for more than limit: an artist or genre in several granted
// libraries is one hit per library, and hits the database no longer shows
// are dropped. It loads them from the database a limit's worth at a time,
// best first, and stops once limit are visible: loading costs far more per
// hit than the index does, and the hits past the limit are seldom needed.
func (m *Module) indexHits(ctx context.Context, p audiocore.Principal, libs, kinds []string, q string, limit int) ([]audiocore.SearchHit, error) {
	found := m.ix.Search(search.Query{Text: q, Kinds: kinds, Scopes: search.Scopes{IDs: libs}, Limit: min(limit*4, search.MaxLimit)})
	type ref struct{ kind, id string }
	var order []ref
	score := map[ref]float64{}
	for _, h := range found {
		r := ref{h.Kind, searchRef(h.Kind, h.ID)}
		if _, dup := score[r]; dup {
			continue // the same artist or genre in another library
		}
		score[r] = h.Score
		order = append(order, r)
	}
	out := []audiocore.SearchHit{}
	for start := 0; start < len(order) && len(out) < limit; {
		batch := order[start:min(start+limit-len(out), len(order))]
		start += len(batch)
		ids := map[string][]string{}
		for _, r := range batch {
			ids[r.kind] = append(ids[r.kind], r.id)
		}
		items := map[ref]any{}
		for kind, list := range ids {
			got, e := m.items(ctx, m.app.Read(), p, kind, list)
			if e != nil {
				return nil, e
			}
			for id, it := range got {
				items[ref{kind, id}] = it
			}
		}
		for _, r := range batch {
			item, ok := items[r]
			if !ok {
				continue
			}
			h := audiocore.SearchHit{Kind: r.kind, ID: r.id, Item: item, Score: score[r]}
			switch v := item.(map[string]any); r.kind {
			case "artist":
				h.Title = v["artist"].(Artist).Name
			case "album":
				a := v["album"].(Album)
				h.Title, h.Subtitle, h.LibraryID = a.Title, a.AlbumArtist.Name, a.LibraryID
			case "music_track":
				t := v["track"].(Track)
				h.Title, h.Subtitle, h.LibraryID = t.Title, t.AlbumArtist.Name, t.LibraryID
			case "genre":
				h.Title = v["genre"].(Genre).Name
			}
			out = append(out, h)
		}
	}
	return out, nil
}

// searchPlaylists matches the caller's own playlists by case-insensitive
// substring of the name, as before the index; they are few.
func (m *Module) searchPlaylists(ctx context.Context, p audiocore.Principal, q string, limit int) ([]audiocore.SearchHit, error) {
	like := "%" + strings.NewReplacer(`\`, `\\`, "%", `\%`, "_", `\_`).Replace(strings.ToLower(q)) + "%"
	rows, e := m.app.Read().QueryContext(ctx, "SELECT "+playlistCols+` FROM music_playlists p WHERE p.account_id=? AND lower(p.name) LIKE ? ESCAPE '\' ORDER BY lower(p.name),p.id LIMIT ?`, p.AccountID, like, limit)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []audiocore.SearchHit{}
	for rows.Next() {
		v, e := scanPlaylist(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, audiocore.SearchHit{Kind: "playlist", ID: v.ID, Title: v.Name, Score: playlistScore(q, v.Name), Item: audiocore.Wrap("playlist", "playlist", v)})
	}
	return out, rows.Err()
}

// playlistScore scores a playlist name the database matched the way the
// index scores a one-field document of weight 1: each query word adds 1.0
// for a word of the name, 0.8 for a prefix of one (the last query word
// only) and 0.5 otherwise (the substring the database matched lies inside
// a word or across words), times the index's length factor; the sum is
// divided by the word count. So a playlist named exactly as asked scores
// like an artist of that name, and every matched playlist scores in
// (0.45, 1].
func playlistScore(q, name string) float64 {
	words, terms := search.Terms(q), search.Terms(name)
	if len(words) > search.MaxQueryWords {
		words = words[:search.MaxQueryWords]
	}
	lenFactor := 0.9 + 0.1/float64(max(min(len(terms), 255), 1))
	if len(words) == 0 {
		return 0.5 * lenFactor
	}
	sum := 0.0
	for i, w := range words {
		best := 0.5
		for _, t := range terms {
			switch {
			case t == w:
				best = 1
			case i == len(words)-1 && strings.HasPrefix(t, w):
				best = max(best, 0.8)
			}
		}
		sum += best * lenFactor
	}
	return min(sum/float64(len(words)), 1)
}
