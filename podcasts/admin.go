package podcast

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/audiocore"
)

func (m *Module) podSources(w http.ResponseWriter, r *http.Request, p principal) error {
	if _, e := audiocore.StrictQuery(r.URL.RawQuery); e != nil {
		return invalid
	}
	ctx := r.Context()
	out := []map[string]any{}
	for _, s := range m.app.C.Podcasts.Sources {
		if !p.CanView(s.Library, "") {
			continue
		}
		var generation, refreshed, blocked, pending, used int64
		e := m.app.Read().QueryRowContext(ctx, `SELECT coalesce(max(s.generation),0),coalesce(max(s.refreshed),0),
  coalesce(sum(CASE WHEN e.status='blocked' THEN 1 ELSE 0 END),0),coalesce(sum(CASE WHEN e.status='pending' THEN 1 ELSE 0 END),0)
  FROM podcast_shows s LEFT JOIN podcast_episodes e ON e.show_id=s.id WHERE source=?`, s.ID).Scan(&generation, &refreshed, &blocked, &pending)
		if e != nil {
			return e
		}
		if e = m.app.Read().QueryRowContext(ctx, "SELECT coalesce(sum(size),0) FROM podcast_blobs WHERE library=? AND present=1", s.Library).Scan(&used); e != nil {
			return e
		}
		out = append(out, map[string]any{"source_id": s.ID, "library_id": s.Library, "online": s.Online, "generation": generation, "last_success_unix": refreshed, "blocked_episodes": blocked, "pending_episodes": pending, "library_bytes": used, "library_limit_bytes": m.app.C.Podcasts.MaxBytes})
	}
	audiocore.JSON(w, 200, map[string]any{"sources": out})
	return nil
}
func (m *Module) podRuns(w http.ResponseWriter, r *http.Request, p principal) error {
	if _, e := audiocore.StrictQuery(r.URL.RawQuery); e != nil {
		return invalid
	}
	rows, e := m.app.Read().QueryContext(r.Context(), "SELECT source,batch,generation,committed FROM podcast_receipts WHERE source IN (SELECT source FROM podcast_shows WHERE "+p.VisibleSQL("library", "NULL")+") ORDER BY committed DESC,source,generation DESC LIMIT 100", p.VisibleArgs()...)
	if e != nil {
		return e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var source, batch string
		var gen, t int64
		if e = rows.Scan(&source, &batch, &gen, &t); e != nil {
			return e
		}
		out = append(out, map[string]any{"source_id": source, "batch_id": batch, "generation": gen, "committed_unix": t})
	}
	if e = rows.Err(); e != nil {
		return e
	}
	audiocore.JSON(w, 200, map[string]any{"runs": out})
	return nil
}
func (m *Module) podApproveEdition(w http.ResponseWriter, r *http.Request, p principal) error {
	var v struct {
		Edition string `json:"edition_id"`
	}
	if e := audiocore.DecodeBody(r, &v); e != nil {
		return e
	}
	if !audiocore.ValidID(v.Edition) {
		return invalid
	}
	ctx, ep, audit := r.Context(), r.PathValue("id"), audiocore.NewID()
	e := m.app.Write(ctx, func(tx *sql.Tx) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		var n int
		e := tx.QueryRowContext(ctx, `SELECT 1 FROM podcast_editions d JOIN podcast_episodes e ON e.id=d.episode JOIN podcast_shows s ON s.id=e.show_id JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE `+p.VisibleSQL("s.library", "s.id")+` AND d.id=? AND d.episode=? AND b.present=1`, p.VisibleArgs(v.Edition, ep)...).Scan(&n)
		if e != nil {
			return e
		}
		before, e := catalogPrints(ctx, tx, "e.id=?", ep)
		if e != nil {
			return e
		}
		if _, e = tx.ExecContext(ctx, "UPDATE podcast_episodes SET current_edition=?,status='available' WHERE id=?", v.Edition, ep); e != nil {
			return e
		}
		if e = m.logCatalog(ctx, tx, before, "e.id=?", ep); e != nil {
			return e
		}
		_, e = tx.ExecContext(ctx, "INSERT INTO audit(id,actor,operation,target,created) VALUES(?,?,?,?,?)", audit, p.AccountID, "approve-podcast-edition", v.Edition, time.Now().Unix())
		return e
	})
	if e != nil {
		return e
	}
	audiocore.JSON(w, 200, map[string]string{"audit_id": audit})
	return nil
}

type podBookmark struct {
	ID      string `json:"id,omitempty"`
	Episode string `json:"episode_id"`
	Edition string `json:"edition_id"`
	Label   string `json:"label"`
	MS      int64  `json:"position_ms"`
}

func (m *Module) podBookmarks(ctx context.Context, p principal) ([]podBookmark, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT n.id,n.episode,n.edition,n.label,n.position FROM podcast_bookmarks n JOIN podcast_episodes e ON e.id=n.episode
 JOIN podcast_shows s ON s.id=e.show_id WHERE `+p.VisibleSQL("s.library", "s.id")+` AND n.account=? ORDER BY n.created_seq,n.id LIMIT 500`, p.VisibleArgs(p.AccountID)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []podBookmark{}
	for rows.Next() {
		var v podBookmark
		if e = rows.Scan(&v.ID, &v.Episode, &v.Edition, &v.Label, &v.MS); e != nil {
			return nil, e
		}
		out = append(out, v)
	}
	return out, rows.Err()
}
func (m *Module) addPodBookmark(w http.ResponseWriter, r *http.Request, p principal, v podBookmark) error {
	ctx := r.Context()
	v.ID = audiocore.NewID()
	return m.app.WriteCreation(ctx, w, m.Name(), v.ID, func(tx *sql.Tx, w http.ResponseWriter) error {
		if e := audiocore.Alive(ctx, tx, p); e != nil {
			return e
		}
		if e := podEdition(ctx, tx, p, v.Episode, v.Edition, v.MS); e != nil {
			return e
		}
		// The 500 limit applies per kind, as for audiobook bookmarks.
		n, e := m.CountBookmarks(ctx, tx, p.AccountID)
		if e != nil {
			return e
		}
		if n >= 500 {
			return problem{Status: 409, Code: "bookmark_limit"}
		}
		if _, e = tx.ExecContext(ctx, `INSERT INTO podcast_bookmarks(id,account,episode,edition,position,label,created_seq)
 SELECT ?,?,?,?,?,?,coalesce(max(created_seq),0)+1 FROM podcast_bookmarks`, v.ID, p.AccountID, v.Episode, v.Edition, v.MS, v.Label); e != nil {
			return e
		}
		if err := m.logEpisode(ctx, tx, p.AccountID, "episode_bookmark", v.Episode, v.ID); err != nil {
			return err
		}
		audiocore.JSON(w, 201, v)
		return nil
	})
}
func (m *Module) podContinue(ctx context.Context, p principal) ([]map[string]any, error) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT e.id,e.title,s.id,p.edition,p.position,p.revision,(coalesce(b.present,0)=1 AND p.edition=e.current_edition)
 FROM podcast_progress p JOIN podcast_episodes e ON e.id=p.episode JOIN podcast_shows s ON s.id=e.show_id
 AND `+p.VisibleSQL("s.library", "s.id")+` LEFT JOIN podcast_editions d ON d.id=e.current_edition
 LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE p.account=? AND p.completed=0 ORDER BY p.updated DESC LIMIT 100`, p.VisibleArgs(p.AccountID)...)
	if e != nil {
		return nil, e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var ep, title, show string
		var pos podPosition
		var avail bool
		if e = rows.Scan(&ep, &title, &show, &pos.Edition, &pos.MS, &pos.Revision, &avail); e != nil {
			return nil, e
		}
		out = append(out, map[string]any{"episode_id": ep, "title": title, "show_id": show, "position": pos, "available": avail})
	}
	return out, rows.Err()
}

func (m *Module) podEditions(w http.ResponseWriter, r *http.Request, p principal) error {
	if _, e := audiocore.StrictQuery(r.URL.RawQuery); e != nil {
		return invalid
	}
	tx, e := m.app.ReadTx(r.Context())
	if e != nil {
		return e
	}
	defer tx.Rollback()
	var n int
	if e = tx.QueryRowContext(r.Context(), "SELECT 1 FROM podcast_episodes e JOIN podcast_shows s ON s.id=e.show_id WHERE "+p.VisibleSQL("s.library", "s.id")+" AND e.id=?", p.VisibleArgs(r.PathValue("id"))...).Scan(&n); e != nil {
		return e // sql.ErrNoRows: 404
	}
	rows, e := tx.QueryContext(r.Context(), `SELECT d.id,d.codec,d.duration,coalesce(b.present,0),CASE WHEN d.id=e.current_edition THEN 1 ELSE 0 END
 FROM podcast_editions d JOIN podcast_episodes e ON e.id=d.episode JOIN podcast_shows s ON s.id=e.show_id
 LEFT JOIN podcast_blobs b ON b.library=s.library AND b.digest=d.digest WHERE d.episode=? ORDER BY d.id LIMIT 100`, r.PathValue("id"))
	if e != nil {
		return e
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var id, codec string
		var d int64
		var available, current bool
		if e = rows.Scan(&id, &codec, &d, &available, &current); e != nil {
			return e
		}
		out = append(out, map[string]any{"edition_id": id, "codec": codec, "duration_ms": d, "available": available, "current": current})
	}
	if e = rows.Err(); e != nil {
		return e
	}
	audiocore.JSON(w, 200, map[string]any{"editions": out})
	return nil
}

// ReplayCreation rechecks the library grant so a historic receipt cannot
// disclose a bookmark after access to its library is removed.
func (m *Module) ReplayCreation(ctx context.Context, tx *sql.Tx, w http.ResponseWriter, p audiocore.Principal, id string) error {
	var v podBookmark
	var granted bool
	err := tx.QueryRowContext(ctx, "SELECT n.id,n.episode,n.edition,n.label,n.position,"+p.VisibleSQL("s.library", "s.id")+" FROM podcast_bookmarks n JOIN podcast_episodes e ON e.id=n.episode JOIN podcast_shows s ON s.id=e.show_id  WHERE n.account=? AND n.id=?", p.VisibleArgs(p.AccountID, id)...).Scan(&v.ID, &v.Episode, &v.Edition, &v.Label, &v.MS, &granted)
	if err != nil {
		return err
	}
	if !granted {
		return audiocore.ErrNotFound
	}
	audiocore.JSON(w, 201, v)
	return nil
}
