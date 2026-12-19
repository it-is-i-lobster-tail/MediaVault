package podcast

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/core/httprange"
	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

// podPage parses a list query strictly: cursor, limit and the extra
// parameters allowed; anything else (unknown, repeated, malformed) is 400.
func podPage(r *http.Request, extra ...string) (string, int, url.Values, error) {
	qv, e := audiocore.StrictQuery(r.URL.RawQuery, append([]string{"cursor", "limit"}, extra...)...)
	if e != nil {
		return "", 0, nil, invalid
	}
	c := qv.Get("cursor")
	limit := 50
	if c != "" && !audiocore.ValidID(c) {
		return "", 0, nil, invalid
	}
	if v := qv.Get("limit"); v != "" {
		n, e := strconv.Atoi(v)
		if e != nil || n < 1 || n > 100 {
			return "", 0, nil, invalid
		}
		limit = n
	}
	return c, limit, qv, nil
}

type podShow struct {
	ID        string       `json:"id"`
	Library   string       `json:"library_id"`
	Title     string       `json:"title"`
	Publisher string       `json:"publisher"`
	Followed  bool         `json:"followed"`
	Refreshed int64        `json:"refreshed_unix"`
	Artwork   *string      `json:"artwork_hash"`
	CatchUp   []podEpisode `json:"catch_up,omitempty"`
}

const showCols = "s.id,s.library,s.title,s.publisher,(f.account IS NOT NULL),s.refreshed,s.artwork"

func scanShow(row interface{ Scan(...any) error }) (s podShow, e error) {
	var art string
	if e = row.Scan(&s.ID, &s.Library, &s.Title, &s.Publisher, &s.Followed, &s.Refreshed, &art); e == nil {
		s.Artwork = nullable(art)
	}
	return
}

func (m *Module) podShows(w http.ResponseWriter, r *http.Request, p principal) error {
	// GET /shows/{id} shares this query but takes no list parameters: a q,
	// cursor or limit must not hide (or 400) an existing show.
	sid := r.PathValue("id")
	c, limit, q := "", 1, ""
	if sid == "" {
		var e error
		var qv url.Values
		if c, limit, qv, e = podPage(r, "q"); e != nil {
			return e
		}
		if q = qv.Get("q"); !podText(q, 200, false) {
			return invalid
		}
	}
	rows, e := m.app.Read().QueryContext(r.Context(), `SELECT `+showCols+` FROM podcast_shows s JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON `+p.VisibleSQL("s.library", "s.id")+`
 LEFT JOIN podcast_follows f ON f.show_id=s.id AND f.account=g.account_id
 WHERE s.id>? AND (?='' OR s.id=?) AND (?='' OR instr(lower(s.title),lower(?))>0 OR instr(lower(s.publisher),lower(?))>0)
 ORDER BY s.id LIMIT ?`, p.AccountID, c, sid, sid, q, q, q, limit+1)
	if e != nil {
		return e
	}
	defer rows.Close()
	out := []podShow{}
	for rows.Next() {
		s, e := scanShow(rows)
		if e != nil {
			return e
		}
		out = append(out, s)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	rows.Close()
	if sid != "" {
		if len(out) == 0 {
			return missing
		}
		v := out[0]
		if v.Followed {
			v.CatchUp, e = m.podEpisodeList(r.Context(), p, ` AND e.show_id=? AND e.seq<=f.after_seq AND b.present=1 ORDER BY e.published DESC,e.seq DESC LIMIT 10`, v.ID)
			if e != nil {
				return e
			}
		}
		audiocore.JSON(w, 200, v)
		return nil
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		next = out[len(out)-1].ID
	}
	audiocore.JSON(w, 200, map[string]any{"shows": out, "next_cursor": next})
	return nil
}

type podEpisode struct {
	ID                  string  `json:"id"`
	ShowID              string  `json:"show_id"`
	Title               string  `json:"title"`
	Notes               string  `json:"notes"`
	Published           string  `json:"published_at"`
	Edition             string  `json:"edition_id,omitempty"`
	Duration            int64   `json:"duration_ms"`
	Availability        string  `json:"availability"`
	Action              string  `json:"recovery_action,omitempty"`
	Read                bool    `json:"read"`
	Pin                 bool    `json:"pin"`
	Completed           bool    `json:"completed"`
	Queued              bool    `json:"queued"`
	PreviouslyPublished bool    `json:"previously_published"`
	Artwork             *string `json:"artwork_hash"`
	library, showTitle  string
	addedNS             int64
}

func podEpisodeQuery(p audiocore.Principal) string {
	return `SELECT e.id,s.id,e.title,e.notes,e.published,coalesce(d.id,''),coalesce(d.duration,0),
 CASE WHEN b.present=1 THEN 'available' WHEN e.current_edition IS NOT NULL THEN 'missing_or_evicted' ELSE e.status END,
 coalesce(st.read,0),coalesce(st.pin,0),coalesce(st.played,0),(q.account IS NOT NULL),CASE WHEN e.seq<=f.after_seq THEN 1 ELSE 0 END,
 CASE WHEN e.artwork<>'' THEN e.artwork ELSE s.artwork END,s.library,s.title,e.added_ns
 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON ` + p.VisibleSQL("s.library", "s.id") + `
 LEFT JOIN podcast_editions d ON d.id=e.current_edition LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest
 LEFT JOIN podcast_states st ON st.episode=e.id AND st.account=g.account_id
 LEFT JOIN podcast_queue q ON q.episode=e.id AND q.account=g.account_id
 LEFT JOIN podcast_follows f ON f.show_id=s.id AND f.account=g.account_id
 WHERE 1=1`
}

func (m *Module) podEpisodeList(ctx context.Context, p principal, where string, args ...any) ([]podEpisode, error) {
	return m.episodeList(ctx, m.app.Read(), p, where, args...)
}

func (m *Module) episodeList(ctx context.Context, q audiocore.RowQueries, p principal, where string, args ...any) ([]podEpisode, error) {
	rows, e := q.QueryContext(ctx, podEpisodeQuery(p)+where, append([]any{p.AccountID}, args...)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []podEpisode{}
	for rows.Next() {
		var x podEpisode
		var art string
		if e = rows.Scan(&x.ID, &x.ShowID, &x.Title, &x.Notes, &x.Published, &x.Edition, &x.Duration, &x.Availability, &x.Read, &x.Pin, &x.Completed, &x.Queued, &x.PreviouslyPublished,
			&art, &x.library, &x.showTitle, &x.addedNS); e != nil {
			return nil, e
		}
		x.Artwork = nullable(art)
		switch x.Availability {
		case "blocked":
			x.Action = "ask_operator_to_review_source"
		case "unsupported":
			x.Action = "import_supported_audio"
		case "pending":
			x.Action = "retry_after_collection"
		case "missing_or_evicted":
			x.Action = "request_or_restore_audio"
		}
		out = append(out, x)
	}
	return out, rows.Err()
}
func (m *Module) podEpisodes(w http.ResponseWriter, r *http.Request, p principal) error {
	ctx := r.Context()
	idv := r.PathValue("id")
	endpoint := r.Pattern
	if endpoint == "GET /v1/episodes/{id}" {
		v, e := m.podEpisodeList(ctx, p, " AND e.id=?", idv)
		if e != nil {
			return e
		}
		if len(v) == 0 {
			return missing
		}
		audiocore.JSON(w, 200, v[0])
		return nil
	}
	extra := []string{}
	if endpoint == "GET /v1/me/inbox" {
		extra = append(extra, "state")
	}
	c, limit, qv, e := podPage(r, extra...)
	if e != nil {
		return e
	}
	if idv != "" {
		var n int
		if e = m.app.Read().QueryRowContext(ctx, "SELECT 1 FROM podcast_shows s JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON "+p.VisibleSQL("s.library", "s.id")+" WHERE s.id=?", p.AccountID, idv).Scan(&n); e != nil {
			return e
		}
	}
	var display string
	var seq int64
	if c != "" {
		// A cursor that names no visible episode (of this show) is a bad
		// parameter, not a missing resource.
		if e = m.app.Read().QueryRowContext(ctx, `SELECT e.seq,e.published FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON `+p.VisibleSQL("s.library", "s.id")+` WHERE e.id=? AND (?='' OR e.show_id=?)`, p.AccountID, c, idv, idv).Scan(&seq, &display); errors.Is(e, sql.ErrNoRows) {
			return invalid
		} else if e != nil {
			return e
		}
	}
	var v []podEpisode
	if endpoint == "GET /v1/me/inbox" {
		filt := " AND f.account IS NOT NULL AND e.seq>f.after_seq "
		switch qv.Get("state") {
		case "", "new":
			filt += " AND coalesce(st.read,0)=0"
		case "unfinished":
			filt = " AND coalesce(st.played,0)=0 AND EXISTS(SELECT 1 FROM podcast_progress pp WHERE pp.account=g.account_id AND pp.episode=e.id AND pp.completed=0)"
		case "played":
			filt = " AND st.played=1"
		default:
			return invalid
		}
		v, e = m.podEpisodeList(ctx, p, filt+" AND (?='' OR e.seq<?) ORDER BY e.seq DESC LIMIT ?", c, seq, limit+1)
	} else {
		v, e = m.podEpisodeList(ctx, p, " AND e.show_id=? AND (?='' OR e.published<? OR (e.published=? AND e.seq<?)) ORDER BY e.published DESC,e.seq DESC LIMIT ?", idv, c, display, display, seq, limit+1)
	}
	if e != nil {
		return e
	}
	next := ""
	if len(v) > limit {
		v = v[:limit]
		next = v[len(v)-1].ID
	}
	audiocore.JSON(w, 200, map[string]any{"episodes": v, "next_cursor": next})
	return nil
}
func (m *Module) podFollow(w http.ResponseWriter, r *http.Request, p principal) error {
	ctx := r.Context()
	show := r.PathValue("id")
	if e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		var n int
		if e := tx.QueryRowContext(ctx, "SELECT 1 FROM podcast_shows s JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON "+p.VisibleSQL("s.library", "s.id")+" WHERE s.id=?", p.AccountID, show).Scan(&n); e != nil {
			return e
		}
		var res sql.Result
		var e error
		if r.Method == "DELETE" {
			res, e = tx.ExecContext(ctx, "DELETE FROM podcast_follows WHERE account=? AND show_id=?", p.AccountID, show)
		} else {
			res, e = tx.ExecContext(ctx, `INSERT INTO podcast_follows SELECT ?,?,coalesce(max(seq),0) FROM podcast_episodes WHERE show_id=?
  ON CONFLICT(account,show_id) DO NOTHING`, p.AccountID, show, show)
		}
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		// The show's followed flag and its episodes' previously_published change.
		var lib string
		if e = tx.QueryRowContext(ctx, "SELECT library FROM podcast_shows WHERE id=?", show).Scan(&lib); e != nil {
			return e
		}
		if e = m.log.LogChange(ctx, tx, lib, show, p.AccountID, "show", show); e != nil {
			return e
		}
		return m.logShowEpisodes(ctx, tx, p.AccountID, show)
	}); e != nil {
		return e
	}
	w.WriteHeader(204)
	return nil
}

func episodeGrant(p audiocore.Principal) string {
	return ` FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON ` + p.VisibleSQL("s.library", "s.id") + ` WHERE e.id=?`
}

func podGrant(ctx context.Context, q audiocore.RowQuery, p principal, ep string) error {
	var n int
	return q.QueryRowContext(ctx, "SELECT 1"+episodeGrant(p), p.AccountID, ep).Scan(&n)
}
func nowNS() int64 { return time.Now().UnixNano() }

func podCondition(r *http.Request) (string, bool, error) {
	m, n := r.Header.Get("If-Match"), r.Header.Get("If-None-Match")
	if m == "" && n == "" {
		return "", false, problem{Status: 428, Code: "precondition_required"}
	}
	if n == "*" && m == "" {
		return "", true, nil
	}
	if n != "" || len(m) != 34 || m[0] != '"' || m[33] != '"' || !audiocore.ValidID(m[1:33]) {
		return "", false, invalid
	}
	return m[1:33], false, nil
}
func (m *Module) podState(w http.ResponseWriter, r *http.Request, p principal) error {
	var patch struct {
		Read      *bool `json:"read"`
		Pin       *bool `json:"pin"`
		Completed *bool `json:"completed"`
	}
	if e := audiocore.DecodeBody(r, &patch); e != nil {
		return e
	}
	if patch.Read == nil && patch.Pin == nil && patch.Completed == nil {
		return invalid
	}
	ctx, ep := r.Context(), r.PathValue("id")
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		if e := podGrant(ctx, tx, p, ep); e != nil {
			return e
		}
		if patch.Pin != nil && *patch.Pin {
			var n int
			if e := tx.QueryRowContext(ctx, "SELECT count(*) FROM podcast_states WHERE account=? AND episode<>? AND pin=1", p.AccountID, ep).Scan(&n); e != nil {
				return e
			}
			if n >= 100 {
				return problem{Status: 409, Code: "pin_limit"}
			}
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO podcast_states(account,episode,read,pin,played,played_at) VALUES(?,?,coalesce(?,0),coalesce(?,0),coalesce(?,0),CASE WHEN CAST(? AS INTEGER)=1 THEN CAST(? AS INTEGER) ELSE 0 END)
  ON CONFLICT(account,episode) DO UPDATE SET read=coalesce(?,podcast_states.read),pin=coalesce(?,podcast_states.pin),played=coalesce(?,podcast_states.played),played_at=CASE WHEN CAST(? AS INTEGER) IS NULL THEN podcast_states.played_at WHEN CAST(? AS INTEGER)=1 THEN CAST(? AS INTEGER) ELSE 0 END`,
			p.AccountID, ep, patch.Read, patch.Pin, patch.Completed, patch.Completed, time.Now().Unix(), patch.Read, patch.Pin, patch.Completed, patch.Completed, patch.Completed, time.Now().Unix()); e != nil {
			return e
		}
		if e := m.logEpisode(ctx, tx, p.AccountID, "episode", ep, ep); e != nil {
			return e
		}
		if patch.Completed != nil {
			res, e := tx.ExecContext(ctx, "UPDATE podcast_progress SET completed=?,revision=?,updated=? WHERE account=? AND episode=?", *patch.Completed, audiocore.NewID(), time.Now().UnixNano(), p.AccountID, ep)
			if e != nil {
				return e
			}
			if n, _ := res.RowsAffected(); n > 0 {
				return m.logEpisode(ctx, tx, p.AccountID, "episode_progress", ep, ep)
			}
		}
		return nil
	})
	if e != nil {
		return e
	}
	w.WriteHeader(204)
	return nil
}

type podPosition struct {
	Edition   string `json:"edition_id"`
	MS        int64  `json:"position_ms"`
	Completed bool   `json:"completed"`
	Revision  string `json:"revision,omitempty"`
	Accept    bool   `json:"accept_edition_change,omitempty"`
}

func (m *Module) podGetProgress(w http.ResponseWriter, r *http.Request, p principal) error {
	var x podPosition
	e := m.app.Read().QueryRowContext(r.Context(), `SELECT p.edition,p.position,p.completed,p.revision FROM podcast_progress p JOIN podcast_episodes e ON e.id=p.episode JOIN podcast_shows s ON s.id=e.show_id WHERE `+p.VisibleSQL("s.library", "s.id")+` AND p.account=? AND p.episode=?`, p.AccountID, r.PathValue("id")).Scan(&x.Edition, &x.MS, &x.Completed, &x.Revision)
	if e != nil {
		return e
	}
	w.Header().Set("ETag", httprange.ETag(x.Revision))
	audiocore.JSON(w, 200, x)
	return nil
}
func podEdition(ctx context.Context, q audiocore.RowQuery, p principal, ep, edition string, ms int64) error {
	var ed sql.NullString
	var duration int64
	var present bool
	e := q.QueryRowContext(ctx, `SELECT e.current_edition,coalesce(d.duration,0),coalesce(b.present,0) FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON `+p.VisibleSQL("s.library", "s.id")+`
 LEFT JOIN podcast_editions d ON d.id=e.current_edition LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE e.id=?`, p.AccountID, ep).Scan(&ed, &duration, &present)
	if e != nil {
		return e
	}
	if !ed.Valid || ed.String != edition || !present {
		return problem{Status: 409, Code: "episode_edition_unavailable"}
	}
	if ms < 0 || ms > duration {
		return invalid
	}
	return nil
}
func (m *Module) podPutProgress(w http.ResponseWriter, r *http.Request, p principal) error {
	old, create, e := podCondition(r)
	if e != nil {
		return e
	}
	var x podPosition
	if e := audiocore.DecodeBody(r, &x); e != nil {
		return e
	}
	if x.Revision != "" || !audiocore.ValidID(x.Edition) {
		return invalid
	}
	ctx, ep := r.Context(), r.PathValue("id")
	rev := audiocore.NewID()
	e = m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		if e := podEdition(ctx, tx, p, ep, x.Edition, x.MS); e != nil {
			return e
		}
		var edition, prior string
		err := tx.QueryRowContext(ctx, "SELECT edition,revision FROM podcast_progress WHERE account=? AND episode=?", p.AccountID, ep).Scan(&edition, &prior)
		exists := err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if (create && exists) || (!create && (!exists || prior != old)) {
			m.app.Metrics.Conflicts.Add(1)
			return problem{Status: 412, Code: "stale_revision"}
		}
		if exists && edition != x.Edition && !x.Accept {
			return problem{Status: 409, Code: "edition_confirmation_required"}
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO podcast_progress VALUES(?,?,?,?,?,?,?) ON CONFLICT(account,episode) DO UPDATE SET edition=excluded.edition,position=excluded.position,completed=excluded.completed,revision=excluded.revision,updated=excluded.updated`, p.AccountID, ep, x.Edition, x.MS, x.Completed, rev, time.Now().UnixNano()); e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, `INSERT INTO podcast_states(account,episode,played,played_at) VALUES(?,?,?,?) ON CONFLICT(account,episode) DO UPDATE SET played=excluded.played,played_at=excluded.played_at`, p.AccountID, ep, x.Completed, time.Now().Unix()); e != nil {
			return e
		}
		if e := m.logEpisode(ctx, tx, p.AccountID, "episode_progress", ep, ep); e != nil {
			return e
		}
		return m.logEpisode(ctx, tx, p.AccountID, "episode", ep, ep)
	})
	if e != nil {
		return e
	}
	x.Revision = rev
	x.Accept = false
	w.Header().Set("ETag", httprange.ETag(rev))
	audiocore.JSON(w, 200, x)
	return nil
}

type podQueueBody struct {
	IDs  []string `json:"episode_ids"`
	Next string   `json:"next_playable_id,omitempty"`
}

// readQueue returns the stored queue (visible episodes only) and its first
// available unplayed episode, as GET /me/queue and PUT /me/queue answer.
func readQueue(ctx context.Context, tx audiocore.RowQueries, p principal) (podQueueBody, error) {
	account := p.AccountID
	x := podQueueBody{IDs: []string{}}
	rows, e := tx.QueryContext(ctx, `SELECT q.episode,coalesce(b.present,0),coalesce(st.played,0) FROM podcast_queue q JOIN podcast_episodes e ON e.id=q.episode JOIN podcast_shows s ON s.id=e.show_id
  AND `+p.VisibleSQL("s.library", "s.id")+` LEFT JOIN podcast_editions d ON d.id=e.current_edition
  LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest LEFT JOIN podcast_states st ON st.account=q.account AND st.episode=q.episode WHERE q.account=? ORDER BY q.ordinal LIMIT 100`, account)
	if e != nil {
		return x, e
	}
	defer rows.Close()
	for rows.Next() {
		var ep string
		var ok, played bool
		if e = rows.Scan(&ep, &ok, &played); e != nil {
			return x, e
		}
		x.IDs = append(x.IDs, ep)
		if x.Next == "" && ok && !played {
			x.Next = ep
		}
	}
	return x, rows.Err()
}

func (m *Module) podQueue(w http.ResponseWriter, r *http.Request, p principal) error {
	ctx := r.Context()
	if r.Method == "GET" {
		tx, e := m.app.ReadTx(ctx)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		var rev string
		e = tx.QueryRowContext(ctx, "SELECT revision FROM podcast_queue_revisions WHERE account=?", p.AccountID).Scan(&rev)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		x, e := readQueue(ctx, tx, p)
		if e != nil {
			return e
		}
		if rev != "" {
			w.Header().Set("ETag", httprange.ETag(rev))
		}
		audiocore.JSON(w, 200, x)
		return nil
	}
	old, create, e := podCondition(r)
	if e != nil {
		return e
	}
	// episode_ids is required: {} or null is not an empty queue.
	var x podQueueBody
	if e := audiocore.DecodeBody(r, &x); e != nil {
		return e
	}
	if x.Next != "" || x.IDs == nil || len(x.IDs) > 100 {
		return invalid
	}
	rev := audiocore.NewID()
	var stored podQueueBody
	e = m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		var prior string
		err := tx.QueryRowContext(ctx, "SELECT revision FROM podcast_queue_revisions WHERE account=?", p.AccountID).Scan(&prior)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if create && err == nil || !create && prior != old {
			return problem{Status: 412, Code: "stale_revision"}
		}
		seen := map[string]bool{}
		for _, ep := range x.IDs {
			if seen[ep] || !audiocore.ValidID(ep) {
				return invalid
			}
			seen[ep] = true
			if e := podGrant(ctx, tx, p, ep); e != nil {
				return e
			}
		}
		before, e := queryIDs(ctx, tx, "SELECT q.episode FROM podcast_queue q JOIN podcast_episodes e ON e.id=q.episode JOIN podcast_shows s ON s.id=e.show_id WHERE q.account=? AND "+p.VisibleSQL("s.library", "s.id"), p.AccountID)
		if e != nil {
			return e
		}
		was := map[string]bool{}
		for _, ep := range before {
			was[ep] = true
		}
		all, e := queryIDs(ctx, tx, "SELECT episode FROM podcast_queue WHERE account=? ORDER BY ordinal", p.AccountID)
		if e != nil {
			return e
		}
		if _, e := tx.ExecContext(ctx, "DELETE FROM podcast_queue WHERE account=?", p.AccountID); e != nil {
			return e
		}
		merged, _ := audiocore.ReplaceVisible(all, was, x.IDs)
		for i, ep := range merged {
			if _, e := tx.ExecContext(ctx, "INSERT INTO podcast_queue VALUES(?,?,?)", p.AccountID, ep, i); e != nil {
				return e
			}
		}
		if _, e := tx.ExecContext(ctx, "INSERT INTO podcast_queue_revisions(account,revision,updated) VALUES(?,?,?) ON CONFLICT(account) DO UPDATE SET revision=excluded.revision,updated=excluded.updated", p.AccountID, rev, nowNS()); e != nil {
			return e
		}
		// Episodes that joined or left the queue change their queued flag.
		for _, ep := range before {
			if !seen[ep] {
				if e := m.logEpisode(ctx, tx, p.AccountID, "episode", ep, ep); e != nil {
					return e
				}
			}
		}
		for _, ep := range x.IDs {
			if !was[ep] {
				if e := m.logEpisode(ctx, tx, p.AccountID, "episode", ep, ep); e != nil {
					return e
				}
			}
		}
		if e := m.log.LogChange(ctx, tx, "", "", p.AccountID, "episode_queue", queueID); e != nil {
			return e
		}
		stored, e = readQueue(ctx, tx, p)
		return e
	})
	if e != nil {
		return e
	}
	w.Header().Set("ETag", httprange.ETag(rev))
	audiocore.JSON(w, 200, stored)
	return nil
}

func (m *Module) podAudio(w http.ResponseWriter, r *http.Request, p principal) error {
	if audiocore.ProfileRequested(r) {
		// Transcoded profiles keep the edition contract: ?edition= is
		// checked and X-MediaVault-Edition names the edition the bytes derive from.
		var edition string
		var avail bool
		e := m.app.Read().QueryRowContext(r.Context(), `SELECT coalesce(d.id,''),coalesce(b.present,0)
 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON `+p.VisibleSQL("s.library", "s.id")+`
 LEFT JOIN podcast_editions d ON d.id=e.current_edition LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE e.id=?`, p.AccountID, r.PathValue("id")).Scan(&edition, &avail)
		if e != nil {
			return e
		}
		if !avail {
			return problem{Status: 409, Code: "episode_audio_unavailable"}
		}
		if want := r.URL.Query().Get("edition"); want != "" && want != edition {
			return problem{Status: 409, Code: "edition_confirmation_required"}
		}
		w.Header().Set("X-MediaVault-Edition", edition)
		return m.app.ServeProfile(w, r, p, audiocore.MediaRef{Kind: audiocore.KindPodcast, ID: r.PathValue("id")})
	}
	return m.app.ServeAudio(w, r, p, func(ctx context.Context, p audiocore.Principal) (audiocore.Stream, error) {
		var lib, digest, codec, edition string
		var size, mtime int64
		var avail bool
		e := m.app.Read().QueryRowContext(ctx, `SELECT s.library,coalesce(d.digest,''),coalesce(d.codec,''),coalesce(d.id,''),coalesce(b.size,0),coalesce(b.mtime,0),coalesce(b.present,0)
 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id JOIN (SELECT CAST(? AS TEXT) AS account_id) g ON `+p.VisibleSQL("s.library", "s.id")+`
 LEFT JOIN podcast_editions d ON d.id=e.current_edition LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE e.id=?`, p.AccountID, r.PathValue("id")).Scan(&lib, &digest, &codec, &edition, &size, &mtime, &avail)
		if e != nil {
			return audiocore.Stream{}, e
		}
		if !avail {
			return audiocore.Stream{}, problem{Status: 409, Code: "episode_audio_unavailable"}
		}
		if want := r.URL.Query().Get("edition"); want != "" && want != edition {
			return audiocore.Stream{}, problem{Status: 409, Code: "edition_confirmation_required"}
		}
		// Retention skips blobs with active streams; the count changes only under the stream lock.
		if m.podStreams == nil {
			m.podStreams = map[string]int{}
		}
		path := filepath.Join(lib, digest)
		m.podStreams[path]++
		unavailable := problem{Status: 409, Code: "episode_audio_unavailable"}
		return audiocore.Stream{Root: m.app.C.Podcasts.Store, Path: path, Digest: digest, Codec: codec, Size: size, MTimeNS: mtime,
			Header: map[string]string{"X-MediaVault-Edition": edition}, RootFailed: unavailable, OpenFailed: unavailable,
			Release: func() {
				m.podStreams[path]--
				if m.podStreams[path] == 0 {
					delete(m.podStreams, path)
				}
			}}, nil
	})
}
