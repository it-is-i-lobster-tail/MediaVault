package podcast

import (
	"context"
	"database/sql"
	"fmt"
	"iter"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/db"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search"
	"github.com/it-is-i-lobster-tail/mediavault/shared/search/feed"
)

// Podcast search is the in-memory index "podcasts" (shared/search), built
// from the database and kept current by the change feed: every write that
// changes what a document holds records it in search_changes through
// logCatalog, the one place imports and edition approvals already diff
// what they changed.
//
// One field list serves both kinds; a kind leaves the fields it does not
// use empty. A show is its title and publisher, an episode its title and
// its show's title. Episode notes are not indexed (they would make the
// index several times larger); they are the obvious next field. Every
// granted episode is listed whatever its status or edition (the lists
// show its availability instead), so every episode is indexed; Search
// still loads each hit under the caller's grants, as the lists do.
var searchSchema = search.Schema{Name: audiocore.ScopePodcasts, Fields: []search.Field{
	{Name: "title", Weight: 1},
	{Name: "show_title", Weight: 0.4},
	{Name: "publisher", Weight: 0.5},
}}

// showTie puts shows before episodes among equal scores; episodes order
// by publication time, newest first (see episodeTie).
const showTie = math.MaxInt64

const (
	showDocQuery    = `SELECT s.id,s.library,s.title,s.publisher FROM podcast_shows s`
	episodeDocQuery = `SELECT e.id,s.library,e.title,s.title,e.published FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id`
)

// openSearch makes the index and hands it to the host, which feeds it.
func (m *Module) openSearch() error {
	ix, err := search.New(searchSchema)
	if err != nil {
		return err
	}
	err = m.app.RegisterSearchIndex(audiocore.ScopePodcasts, audiocore.SearchIndex{
		Index:  ix,
		Source: feed.Source{All: m.allSearchDocs, Load: m.loadSearchDocs},
	})
	if err != nil {
		_ = ix.Close()
		return err
	}
	m.ix = ix
	return nil
}

func scanShowDoc(rows *sql.Rows) (search.Document, error) {
	var id, lib, title, publisher string
	if err := rows.Scan(&id, &lib, &title, &publisher); err != nil {
		return search.Document{}, err
	}
	return search.Document{Kind: "show", ID: id, Scope: lib, Fields: []string{title, "", publisher}, Tie: showTie}, nil
}

func scanEpisodeDoc(rows *sql.Rows) (search.Document, error) {
	var id, lib, title, show, published string
	if err := rows.Scan(&id, &lib, &title, &show, &published); err != nil {
		return search.Document{}, err
	}
	return search.Document{Kind: "episode", ID: id, Scope: lib, Fields: []string{title, show, ""}, Tie: episodeTie(published)}, nil
}

// episodeTie is the publication time in unix milliseconds; an episode
// without one (or with one that does not parse) sorts after dated ones.
func episodeTie(published string) int64 {
	t, err := time.Parse(time.RFC3339, published)
	if err != nil {
		return math.MinInt64
	}
	return t.UnixMilli()
}

type docQuery struct {
	query string
	scan  func(*sql.Rows) (search.Document, error)
}

// allSearchDocs streams every show, then every episode.
func (m *Module) allSearchDocs(ctx context.Context) iter.Seq2[search.Document, error] {
	return func(yield func(search.Document, error) bool) {
		for _, q := range []docQuery{{showDocQuery, scanShowDoc}, {episodeDocQuery, scanEpisodeDoc}} {
			if !m.streamDocs(ctx, m.app.Read(), q, "", nil, yield) {
				return
			}
		}
	}
}

// streamDocs yields the documents of q with where appended; false when the
// stream must stop (an error was yielded or the consumer stopped).
func (m *Module) streamDocs(ctx context.Context, rd audiocore.RowQueries, q docQuery, where string, args []any, yield func(search.Document, error) bool) bool {
	rows, err := rd.QueryContext(ctx, q.query+where, args...)
	if err != nil {
		yield(search.Document{}, fmt.Errorf("podcast search documents: %w", err))
		return false
	}
	defer rows.Close()
	for rows.Next() {
		d, err := q.scan(rows)
		if err != nil {
			yield(search.Document{}, fmt.Errorf("podcast search documents: %w", err))
			return false
		}
		if !yield(d, nil) {
			return false
		}
	}
	if err = rows.Err(); err != nil {
		yield(search.Document{}, fmt.Errorf("podcast search documents: %w", err))
		return false
	}
	return true
}

// loadSearchDocs returns the current documents of keys; a show or episode
// that no longer exists is left out, which deletes it from the index.
func (m *Module) loadSearchDocs(ctx context.Context, tx *sql.Tx, keys []feed.Key) ([]search.Document, error) {
	var shows, eps []string
	for _, k := range keys {
		switch k.Kind {
		case "show":
			shows = append(shows, k.ID)
		case "episode":
			eps = append(eps, k.ID)
		}
	}
	var out []search.Document
	var err error
	collect := func(d search.Document, e error) bool {
		if e != nil {
			err = e
			return false
		}
		out = append(out, d)
		return true
	}
	if len(shows) > 0 {
		in, args := inList(shows)
		m.streamDocs(ctx, tx, docQuery{showDocQuery, scanShowDoc}, " WHERE s.id IN ("+in+")", args, collect)
	}
	if err == nil && len(eps) > 0 {
		in, args := inList(eps)
		m.streamDocs(ctx, tx, docQuery{episodeDocQuery, scanEpisodeDoc}, " WHERE e.id IN ("+in+")", args, collect)
	}
	return out, err
}

// recordSearchChanges records, in the write's transaction, every show and
// episode whose document differs between before and after. A renamed show
// changes the documents of all its episodes: they are recorded with one
// INSERT ... SELECT rather than a statement each, since a show can have
// thousands; the show's own change, recorded through db.RecordSearchChange,
// marks the transaction so its commit wakes the feeder.
func recordSearchChanges(ctx context.Context, tx *sql.Tx, before, after *catalogState) error {
	renamed := map[string]bool{}
	keys := make([]string, 0, len(after.search))
	for key, now := range after.search {
		keys = append(keys, key)
		if was, ok := before.search[key]; ok && strings.HasPrefix(key, "show\x00") && was.title != now.title {
			renamed[now.show] = true
		}
	}
	for key := range before.search {
		if _, ok := after.search[key]; !ok {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for _, key := range keys {
		was, hadBefore := before.search[key]
		now, hasNow := after.search[key]
		if hadBefore && hasNow && was == now {
			continue
		}
		parts := strings.SplitN(key, "\x00", 3)
		show := now.show
		if !hasNow {
			show = was.show
		}
		if parts[0] == "episode" && renamed[show] {
			continue
		}
		if err := db.RecordSearchChange(ctx, tx, audiocore.ScopePodcasts, parts[0], parts[2]); err != nil {
			return err
		}
	}
	shows := make([]string, 0, len(renamed))
	for show := range renamed {
		shows = append(shows, show)
	}
	slices.Sort(shows)
	for _, show := range shows {
		if _, err := tx.ExecContext(ctx, `INSERT INTO search_changes(index_name,kind,ref_id,at)
 SELECT CAST(? AS TEXT),'episode',e.id,CAST(? AS INTEGER) FROM podcast_episodes e WHERE e.show_id=? ORDER BY e.seq`,
			audiocore.ScopePodcasts, time.Now().UnixMilli(), show); err != nil {
			return fmt.Errorf("record search changes of the episodes of show %s: %w", show, err)
		}
	}
	return nil
}

// SearchScope is the podcasts product's search.
func (m *Module) SearchScope() string { return audiocore.ScopePodcasts }

// SearchKinds are the kinds a podcast search returns.
func (m *Module) SearchKinds() []string { return []string{"show", "episode"} }

// Search asks the index for granted shows and episodes, then loads each
// hit under the caller's grants (a hit no longer visible is dropped) and
// keeps the index's order and score.
func (m *Module) Search(ctx context.Context, p principal, sq audiocore.SearchQuery) ([]audiocore.SearchHit, error) {
	out := []audiocore.SearchHit{}
	if m.ix == nil || strings.TrimSpace(sq.Text) == "" || !podText(sq.Text, 200, false) || sq.Limit < 1 {
		return out, nil
	}
	rd := m.app.Read()
	libs, e := queryIDs(ctx, rd, "SELECT library_id FROM grants WHERE account_id=? ORDER BY library_id", p.AccountID)
	if e != nil || len(libs) == 0 {
		return out, e
	}
	hits := m.ix.Search(search.Query{Text: sq.Text, Kinds: sq.Kinds, Limit: sq.Limit, Scopes: search.Scopes{IDs: libs}})
	var shows, eps []string
	for _, h := range hits {
		if h.Kind == "show" {
			shows = append(shows, h.ID)
		} else {
			eps = append(eps, h.ID)
		}
	}
	items := map[string]audiocore.SearchHit{}
	showRows, e := m.showList(ctx, rd, p, shows)
	if e != nil {
		return nil, e
	}
	for _, s := range showRows {
		items["show"+s.ID] = audiocore.SearchHit{Kind: "show", ID: s.ID, LibraryID: s.Library, Title: s.Title, Subtitle: s.Publisher, Item: audiocore.Wrap("show", "show", s)}
	}
	if len(eps) > 0 {
		in, args := inList(eps)
		epRows, e := m.episodeList(ctx, rd, p, " AND e.id IN ("+in+")", args...)
		if e != nil {
			return nil, e
		}
		for _, x := range epRows {
			items["episode"+x.ID] = audiocore.SearchHit{Kind: "episode", ID: x.ID, LibraryID: x.library, Title: x.Title, Subtitle: x.showTitle, Item: audiocore.Wrap("episode", "episode", x)}
		}
	}
	for _, h := range hits {
		if it, ok := items[h.Kind+h.ID]; ok {
			it.Score = h.Score
			out = append(out, it)
		}
	}
	return out, nil
}
