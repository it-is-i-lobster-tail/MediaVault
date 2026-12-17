package podcast

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"strings"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// The podcast change feed (audiocore.ChangeLog over podcast_changes). Catalog rows
// (account "") are logged when an import, retention, reconciliation or an
// edition approval changes what a show or episode looks like. Account rows
// carry the listener's own view: "show" again when its follow changes,
// "episode" again when read/pin/played/queued/previously_published change,
// and the state kinds episode_progress (id = episode id), episode_bookmark
// (id = bookmark id) and episode_queue (id "queue", library "", emitted
// after every library snapshot because its visible content follows grants).
// Shows and episodes are never deleted, so a removal is always a revocation
// (or a deleted bookmark).

var feedKinds = []string{"show", "episode", "episode_progress", "episode_bookmark"}

const queueID = "queue"

func snapshotIDs(ctx context.Context, q audiocore.RowQueries, p principal, lib, kind, _ string, after string, limit int) ([]string, error) {
	var query string
	args := []any{lib, after, limit}
	switch kind {
	case "show":
		query = "SELECT id FROM podcast_shows WHERE library=?1 AND id>?2 ORDER BY id LIMIT ?3"
	case "episode":
		query = "SELECT e.id FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id WHERE s.library=?1 AND e.id>?2 ORDER BY e.id LIMIT ?3"
	case "episode_progress":
		query = "SELECT p.episode FROM podcast_progress p JOIN podcast_episodes e ON e.id=p.episode JOIN podcast_shows s ON s.id=e.show_id WHERE s.library=?1 AND p.account=?4 AND p.episode>?2 ORDER BY p.episode LIMIT ?3"
		args = append(args, p.AccountID)
	case "episode_bookmark":
		query = "SELECT n.id FROM podcast_bookmarks n JOIN podcast_episodes e ON e.id=n.episode JOIN podcast_shows s ON s.id=e.show_id WHERE s.library=?1 AND n.account=?4 AND n.id>?2 ORDER BY n.id LIMIT ?3"
		args = append(args, p.AccountID)
	}
	return queryIDs(ctx, q, query, args...)
}

func queryIDs(ctx context.Context, q audiocore.RowQueries, query string, args ...any) ([]string, error) {
	rows, e := q.QueryContext(ctx, query, args...)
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

func inList(ids []string) (string, []any) {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return strings.TrimSuffix(strings.Repeat("?,", len(ids)), ","), args
}

// progressState is the sync object of kind episode_progress.
type progressState struct {
	Episode   string `json:"episode_id"`
	Edition   string `json:"edition_id"`
	MS        int64  `json:"position_ms"`
	Completed bool   `json:"completed"`
	Revision  string `json:"revision"`
	UpdatedAt string `json:"updated_at"`
}

// queueState is the sync object of kind episode_queue.
type queueState struct {
	podQueueBody
	Revision  string `json:"revision"`
	UpdatedAt string `json:"updated_at"`
}

func (m *Module) resolve(ctx context.Context, q audiocore.RowQueries, p principal, kind string, ids []string) (map[string]any, error) {
	out := map[string]any{}
	switch kind {
	case "show":
		shows, e := m.showList(ctx, q, p, ids)
		if e != nil {
			return nil, e
		}
		for _, s := range shows {
			out[s.ID] = audiocore.Wrap("show", "show", s)
		}
	case "episode":
		in, args := inList(ids)
		eps, e := m.episodeList(ctx, q, p, " AND e.id IN ("+in+")", args...)
		if e != nil {
			return nil, e
		}
		for _, x := range eps {
			out[x.ID] = audiocore.Wrap("episode", "episode", x)
		}
	case "episode_progress":
		in, args := inList(ids)
		rows, e := q.QueryContext(ctx, `SELECT p.episode,p.edition,p.position,p.completed,p.revision,p.updated FROM podcast_progress p JOIN podcast_episodes e ON e.id=p.episode
 JOIN podcast_shows s ON s.id=e.show_id JOIN grants g ON g.library_id=s.library AND g.account_id=p.account WHERE p.account=? AND p.episode IN (`+in+`)`, append([]any{p.AccountID}, args...)...)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		for rows.Next() {
			var v progressState
			var at int64
			if e = rows.Scan(&v.Episode, &v.Edition, &v.MS, &v.Completed, &v.Revision, &at); e != nil {
				return nil, e
			}
			v.UpdatedAt = audiocore.Timestamp(at)
			out[v.Episode] = audiocore.Wrap("episode_progress", "episode_progress", v)
		}
		return out, rows.Err()
	case "episode_bookmark":
		in, args := inList(ids)
		rows, e := q.QueryContext(ctx, `SELECT n.id,n.episode,n.edition,n.label,n.position FROM podcast_bookmarks n JOIN podcast_episodes e ON e.id=n.episode
 JOIN podcast_shows s ON s.id=e.show_id JOIN grants g ON g.library_id=s.library AND g.account_id=n.account WHERE n.account=? AND n.id IN (`+in+`)`, append([]any{p.AccountID}, args...)...)
		if e != nil {
			return nil, e
		}
		defer rows.Close()
		for rows.Next() {
			var v podBookmark
			if e = rows.Scan(&v.ID, &v.Episode, &v.Edition, &v.Label, &v.MS); e != nil {
				return nil, e
			}
			out[v.ID] = audiocore.Wrap("episode_bookmark", "episode_bookmark", v)
		}
		return out, rows.Err()
	case "episode_queue":
		v, ok, e := m.queueState(ctx, q, p)
		if e != nil || !ok {
			return out, e
		}
		out[queueID] = audiocore.Wrap("episode_queue", "episode_queue", v)
	}
	return out, nil
}

func (m *Module) queueState(ctx context.Context, q audiocore.RowQueries, p principal) (queueState, bool, error) {
	var v queueState
	var at int64
	e := q.QueryRowContext(ctx, "SELECT revision,updated FROM podcast_queue_revisions WHERE account=?", p.AccountID).Scan(&v.Revision, &at)
	if errors.Is(e, sql.ErrNoRows) {
		return v, false, nil
	}
	if e != nil {
		return v, false, e
	}
	v.UpdatedAt = audiocore.Timestamp(at)
	v.podQueueBody, e = readQueue(ctx, q, p.AccountID)
	return v, e == nil, e
}

// finish emits the queue after a library snapshot: its visible episodes follow grants.
func (m *Module) finish(ctx context.Context, q audiocore.RowQueries, p principal) (*audiocore.Change, error) {
	v, ok, e := m.queueState(ctx, q, p)
	if e != nil || !ok {
		return nil, e
	}
	return &audiocore.Change{Kind: "episode_queue", ID: queueID, Item: audiocore.Wrap("episode_queue", "episode_queue", v), Reason: "changed"}, nil
}

// ChangesSince implements audiocore.ChangeFeed.
func (m *Module) ChangesSince(ctx context.Context, p principal, cursor string, limit int) ([]audiocore.Change, string, bool, error) {
	return m.log.ChangesSince(ctx, m.app, p, cursor, limit)
}

// logEpisode records a change of account's view of episode (account "" for
// the catalog).
func (m *Module) logEpisode(ctx context.Context, tx *sql.Tx, account, kind, episode, id string) error {
	var lib string
	if e := tx.QueryRowContext(ctx, "SELECT s.library FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id WHERE e.id=?", episode).Scan(&lib); e != nil {
		return e
	}
	return m.log.LogChange(ctx, tx, lib, account, kind, id)
}

// printSep separates the fields of a fingerprint: the unit separator, which
// no stored text holds (a NUL cannot be in PostgreSQL text).
const printSep = "\x1f"

// catalogPrints fingerprints the shows and episodes selected by where (on
// s and e) as every listener sees them, so a write can log what it changed.
func catalogPrints(ctx context.Context, tx *sql.Tx, where string, args ...any) (map[string]string, error) {
	out := map[string]string{}
	rows, e := tx.QueryContext(ctx, `SELECT 'show',s.id,s.library,s.title||'`+printSep+`'||s.publisher||'`+printSep+`'||s.refreshed||'`+printSep+`'||s.artwork FROM podcast_shows s WHERE s.id IN
 (SELECT s.id FROM podcast_shows s LEFT JOIN podcast_episodes e ON e.show_id=s.id WHERE `+where+`)
 UNION ALL SELECT 'episode',e.id,s.library,e.title||'`+printSep+`'||e.notes||'`+printSep+`'||e.published||'`+printSep+`'||e.status||'`+printSep+`'||coalesce(d.id,'')||'`+printSep+`'||coalesce(d.duration,0)||'`+printSep+`'||coalesce(b.present,-1)||'`+printSep+`'||e.artwork||'`+printSep+`'||s.artwork
 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id LEFT JOIN podcast_editions d ON d.id=e.current_edition LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE `+where, append(args, args...)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	for rows.Next() {
		var kind, id, lib, v string
		if e = rows.Scan(&kind, &id, &lib, &v); e != nil {
			return nil, e
		}
		sum := sha256.Sum256([]byte(v))
		out[kind+"\x00"+lib+"\x00"+id] = hex.EncodeToString(sum[:8])
	}
	return out, rows.Err()
}

// logCatalog logs every show and episode whose fingerprint differs from before.
func (m *Module) logCatalog(ctx context.Context, tx *sql.Tx, before map[string]string, where string, args ...any) error {
	after, e := catalogPrints(ctx, tx, where, args...)
	if e != nil {
		return e
	}
	for key, fp := range after {
		if before[key] == fp {
			continue
		}
		parts := strings.SplitN(key, "\x00", 3)
		if e = m.log.LogChange(ctx, tx, parts[1], "", parts[0], parts[2]); e != nil {
			return e
		}
	}
	return m.log.Prune(ctx, tx)
}

// logShowEpisodes logs account's view of every episode of show (follow
// changes previously_published on all of them).
func (m *Module) logShowEpisodes(ctx context.Context, tx *sql.Tx, account, show string) error {
	if _, e := tx.ExecContext(ctx, `DELETE FROM podcast_changes WHERE account_id=? AND kind='episode' AND item_id IN (SELECT id FROM podcast_episodes WHERE show_id=?)`, account, show); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, `INSERT INTO podcast_changes(library_id,account_id,kind,item_id,at_ns) SELECT s.library,?,'episode',e.id,? FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id WHERE e.show_id=? ORDER BY e.seq`,
		account, nowNS(), show)
	return e
}

// showList returns the granted shows among ids, in no particular order.
func (m *Module) showList(ctx context.Context, q audiocore.RowQueries, p principal, ids []string) ([]podShow, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	in, args := inList(ids)
	rows, e := q.QueryContext(ctx, `SELECT `+showCols+` FROM podcast_shows s JOIN grants g ON g.library_id=s.library AND g.account_id=?
 LEFT JOIN podcast_follows f ON f.show_id=s.id AND f.account=g.account_id WHERE s.id IN (`+in+`)`, append([]any{p.AccountID}, args...)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	var out []podShow
	for rows.Next() {
		s, e := scanShow(rows)
		if e != nil {
			return nil, e
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SearchScope is the podcasts product's search.
func (m *Module) SearchScope() string { return audiocore.ScopePodcasts }

// SearchKinds are the kinds a podcast search returns.
func (m *Module) SearchKinds() []string { return []string{"show", "episode"} }

// Search matches granted shows (title, publisher) and episodes (title) by
// prefix; the query is one phrase. Scores are provisional until the
// module searches an in-memory index: they only restate the database's
// rank order, from 1 down.
func (m *Module) Search(ctx context.Context, p principal, sq audiocore.SearchQuery) ([]audiocore.SearchHit, error) {
	out := []audiocore.SearchHit{}
	q, limit := sq.Text, sq.Limit
	if strings.TrimSpace(q) == "" || !podText(q, 200, false) || limit < 1 {
		return out, nil
	}
	kindCond := ""
	switch {
	case !sq.Wants("show") && !sq.Wants("episode"):
		return out, nil
	case !sq.Wants("show"):
		kindCond = " AND x.kind='episode'"
	case !sq.Wants("episode"):
		kindCond = " AND x.kind='show'"
	}
	db := m.app.Read()
	cond, rank, condArgs, rankArgs := m.app.SearchMatch("podcast_search", "x", q)
	args := append(append(append([]any{p.AccountID}, condArgs...), rankArgs...), limit)
	rows, e := db.QueryContext(ctx, `SELECT x.kind,x.id FROM podcast_search x
 JOIN podcast_shows s ON s.id=CASE x.kind WHEN 'show' THEN x.id ELSE (SELECT show_id FROM podcast_episodes WHERE id=x.id) END
 JOIN grants g ON g.library_id=s.library AND g.account_id=? WHERE `+cond+kindCond+` ORDER BY `+rank+`,x.kind DESC,x.id LIMIT ?`, args...)
	if e != nil {
		return nil, e
	}
	type hit struct{ kind, id string }
	var hits []hit
	var shows, eps []string
	for rows.Next() {
		var h hit
		if e = rows.Scan(&h.kind, &h.id); e != nil {
			rows.Close()
			return nil, e
		}
		hits = append(hits, h)
		if h.kind == "show" {
			shows = append(shows, h.id)
		} else {
			eps = append(eps, h.id)
		}
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return nil, e
	}
	items := map[string]audiocore.SearchHit{}
	showRows, e := m.showList(ctx, db, p, shows)
	if e != nil {
		return nil, e
	}
	for _, s := range showRows {
		items["show"+s.ID] = audiocore.SearchHit{Kind: "show", ID: s.ID, LibraryID: s.Library, Title: s.Title, Subtitle: s.Publisher, Item: audiocore.Wrap("show", "show", s)}
	}
	if len(eps) > 0 {
		in, args := inList(eps)
		epRows, e := m.episodeList(ctx, db, p, " AND e.id IN ("+in+")", args...)
		if e != nil {
			return nil, e
		}
		for _, x := range epRows {
			items["episode"+x.ID] = audiocore.SearchHit{Kind: "episode", ID: x.ID, LibraryID: x.library, Title: x.Title, Subtitle: x.showTitle, Item: audiocore.Wrap("episode", "episode", x)}
		}
	}
	for _, h := range hits {
		if it, ok := items[h.kind+h.id]; ok {
			out = append(out, it)
		}
	}
	for i := range out {
		out[i].Score = float64(len(out)-i) / float64(len(out))
	}
	return out, nil
}

// Home lists unfinished episodes (continue listening, with the edition to
// resume), recently finished ones, and the newest available episodes of
// followed shows that arrived after the follow (recently added).
func (m *Module) Home(ctx context.Context, p principal, limit int) ([]audiocore.HomeItem, error) {
	db := m.app.Read()
	type prog struct {
		ep, edition string
		pos, at     int64
		done        bool
	}
	rows, e := db.QueryContext(ctx, `SELECT * FROM (SELECT p.episode,p.edition,p.position,p.updated,p.completed FROM podcast_progress p JOIN podcast_episodes e ON e.id=p.episode JOIN podcast_shows s ON s.id=e.show_id
 JOIN grants g ON g.library_id=s.library AND g.account_id=p.account WHERE p.account=?1 AND p.completed=0 ORDER BY p.updated DESC LIMIT ?2)
 UNION ALL SELECT * FROM (SELECT p.episode,p.edition,p.position,p.updated,p.completed FROM podcast_progress p JOIN podcast_episodes e ON e.id=p.episode JOIN podcast_shows s ON s.id=e.show_id
 JOIN grants g ON g.library_id=s.library AND g.account_id=p.account WHERE p.account=?1 AND p.completed=1 ORDER BY p.updated DESC LIMIT ?2)`, p.AccountID, limit)
	if e != nil {
		return nil, e
	}
	var progs []prog
	var ids []string
	for rows.Next() {
		var x prog
		if e = rows.Scan(&x.ep, &x.edition, &x.pos, &x.at, &x.done); e != nil {
			rows.Close()
			return nil, e
		}
		progs = append(progs, x)
		ids = append(ids, x.ep)
	}
	rows.Close()
	if e = rows.Err(); e != nil {
		return nil, e
	}
	added, e := queryIDs(ctx, db, `SELECT e.id FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN grants g ON g.library_id=s.library AND g.account_id=?
 JOIN podcast_follows f ON f.show_id=s.id AND f.account=g.account_id JOIN podcast_editions d ON d.id=e.current_edition JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest AND b.present=1
 WHERE e.seq>f.after_seq ORDER BY e.added_ns DESC,e.seq DESC LIMIT ?`, p.AccountID, limit)
	if e != nil {
		return nil, e
	}
	all := append(append([]string{}, ids...), added...)
	byID := map[string]podEpisode{}
	if len(all) > 0 {
		in, args := inList(all)
		eps, e := m.episodeList(ctx, db, p, " AND e.id IN ("+in+")", args...)
		if e != nil {
			return nil, e
		}
		for _, x := range eps {
			byID[x.ID] = x
		}
	}
	out := []audiocore.HomeItem{}
	for _, x := range progs {
		ep, ok := byID[x.ep]
		if !ok {
			continue
		}
		h := audiocore.HomeItem{Kind: "episode", Section: "continue", ID: x.ep, Title: ep.Title, PositionMS: x.pos, UpdatedNS: x.at,
			Available: ep.Availability == "available" && ep.Edition == x.edition, Item: audiocore.Wrap("episode", "episode", ep), EditionID: x.edition}
		if x.done {
			h.Section, h.PositionMS, h.EditionID = "played", 0, ""
		}
		out = append(out, h)
	}
	for _, id := range added {
		if ep, ok := byID[id]; ok {
			out = append(out, audiocore.HomeItem{Kind: "episode", Section: "added", ID: id, Title: ep.Title, UpdatedNS: ep.addedNS, Available: true, Item: audiocore.Wrap("episode", "episode", ep)})
		}
	}
	return out, nil
}

// ArtworkVisible reports whether hash is the image of a show or episode in
// a library granted to p.
func (m *Module) ArtworkVisible(ctx context.Context, p principal, hash string) (bool, error) {
	var one int
	e := m.app.Read().QueryRowContext(ctx, `SELECT 1 FROM podcast_shows s JOIN grants g ON g.library_id=s.library AND g.account_id=?1 WHERE s.artwork=?2
 UNION ALL SELECT 1 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN grants g ON g.library_id=s.library AND g.account_id=?1 WHERE e.artwork=?2 LIMIT 1`, p.AccountID, hash).Scan(&one)
	if errors.Is(e, sql.ErrNoRows) {
		return false, nil
	}
	return e == nil, e
}

func nullable(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}
