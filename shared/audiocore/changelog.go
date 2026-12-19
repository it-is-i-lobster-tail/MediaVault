package audiocore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"strings"
	"time"
)

// ChangeLog snapshots visible scopes, then account state, then replays
// changes from the watermark captured before the first snapshot page.
type ChangeLog struct {
	Table string
	// Kinds are the snapshot kinds, in snapshot order.
	Kinds []string
	// AccountKinds are paged once after all scope snapshots.
	AccountKinds []string
	Snapshot     func(ctx context.Context, q RowQueries, p Principal, scope, kind, after string, limit int) ([]string, error)
	// CatalogSQL optionally distinguishes library and title copies of a change.
	CatalogSQL func(Principal) string
	// Resolve returns the CatalogItem-style wrapper of every id p can still
	// see; ids left out are emitted as removals.
	Resolve func(ctx context.Context, q RowQueries, p Principal, kind string, ids []string) (map[string]any, error)
	// Finish emits a final account object, such as a queue, once per snapshot.
	Finish func(ctx context.Context, q RowQueries, p Principal) (*Change, error)
}

// RowQueries is the read side of *sql.DB and *sql.Tx.
type RowQueries interface {
	RowQuery
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// ChangeRetention is how long change-log rows are kept; an older cursor is
// 410 cursor_expired.
const ChangeRetention = 180 * 24 * time.Hour

// LogChange records that (kind, id) changed, replacing the key's older row.
func (l *ChangeLog) LogChange(ctx context.Context, tx *sql.Tx, library, title, account, kind, id string) error {
	if _, e := tx.ExecContext(ctx, "DELETE FROM "+l.Table+" WHERE library_id=? AND title_id=? AND account_id=? AND kind=? AND item_id=?", library, title, account, kind, id); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, "INSERT INTO "+l.Table+"(title_id,library_id,account_id,kind,item_id,at_ns) VALUES(?,?,?,?,?,?)", title, library, account, kind, id, time.Now().UnixNano())
	return e
}

// Prune drops rows older than ChangeRetention and advances the prune point.
func (l *ChangeLog) Prune(ctx context.Context, tx *sql.Tx) error {
	var through sql.NullInt64
	if e := tx.QueryRowContext(ctx, "SELECT max(seq) FROM "+l.Table+" WHERE at_ns<?", time.Now().Add(-ChangeRetention).UnixNano()).Scan(&through); e != nil || !through.Valid {
		return e
	}
	if _, e := tx.ExecContext(ctx, "DELETE FROM "+l.Table+" WHERE seq<=?", through.Int64); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, "UPDATE "+l.Table+"_feed SET pruned_through=CASE WHEN pruned_through>? THEN pruned_through ELSE ? END", through.Int64, through.Int64)
	return e
}

type logSnapshot struct {
	Scope int    `json:"s"`
	Kind  int    `json:"k"`
	After string `json:"a,omitempty"`
}
type logCursor struct {
	Seq  int64        `json:"s"`
	Snap *logSnapshot `json:"p,omitempty"`
}

func (l *ChangeLog) resolve(ctx context.Context, q RowQueries, p Principal, kind string, ids []string, snapshot bool) ([]Change, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	items, err := l.Resolve(ctx, q, p, kind, ids)
	if err != nil {
		return nil, err
	}
	var out []Change
	for _, id := range ids {
		c := Change{Kind: kind, ID: id, Item: items[id], Reason: "changed"}
		if c.Item == nil {
			if snapshot {
				continue
			}
			c.Removed, c.Reason = true, "deleted"
		} else if kind == "favourite" {
			c.Member = kind
		}
		out = append(out, c)
	}
	return out, nil
}

// FeedHead reads a cursor watermark from the same snapshot as the page: the
// highest sequence number committed or pruned. It reads rows, never the
// counter behind seq, which on PostgreSQL advances before a commit.
func (a *App) FeedHead(ctx context.Context, tx *sql.Tx, table string) (int64, int64, error) {
	feed := table + "_feed"
	switch table {
	case "music_changes":
		feed = "music_feed"
	case "book_changes", "podcast_changes":
	default:
		return 0, 0, ErrInvalid
	}
	var head, pruned int64
	err := tx.QueryRowContext(ctx, "SELECT coalesce((SELECT max(seq) FROM "+table+"),0),pruned_through FROM "+feed).Scan(&head, &pruned)
	if err != nil {
		return 0, 0, err
	}
	// Pruning can empty the log; its mark keeps the head from going back.
	return max(head, pruned), pruned, nil
}

// ChangesSince implements ChangeFeed over the log (see ChangeLog).
func (l *ChangeLog) ChangesSince(ctx context.Context, app *App, p Principal, scopes []string, raw string, limit int) ([]Change, string, bool, error) {
	tx, e := app.ReadTx(ctx)
	if e != nil {
		return nil, "", false, e
	}
	defer tx.Rollback()
	maxSeq, pruned, e := app.FeedHead(ctx, tx, l.Table)
	if e != nil {
		return nil, "", false, e
	}
	c := logCursor{Seq: maxSeq, Snap: &logSnapshot{}}
	if raw != "" {
		c = logCursor{}
		b, err := base64.RawURLEncoding.DecodeString(raw)
		if err != nil || len(raw) > 2048 || Decode(strings.NewReader(string(b)), &c, 2048) != nil || c.Seq < pruned || c.Seq > maxSeq {
			return nil, "", false, ErrCursorExpired
		}
	}
	var out []Change
	// A favourite may have several visible album rows. Resolve its current
	// state once per page, advancing past every row and filling any free slots.
	favourites := map[string]bool{}
	for len(out) < limit {
		room := limit - len(out)
		if s := c.Snap; s != nil {
			if s.Scope < 0 || s.Scope > len(scopes) || s.Kind < 0 || len(s.After) > 80 {
				return nil, "", false, ErrCursorExpired
			}
			kinds, scope := l.AccountKinds, ""
			if s.Scope < len(scopes) {
				kinds, scope = l.Kinds, scopes[s.Scope]
			}
			if s.Kind > len(kinds) {
				return nil, "", false, ErrCursorExpired
			}
			if s.Kind == len(kinds) {
				if s.Scope < len(scopes) {
					s.Scope++
					s.Kind = 0
					continue
				}
				c.Snap = nil
				// Replay on this page reads the same state as the snapshot.
				for _, ch := range out {
					if ch.Kind == "favourite" {
						favourites[ch.ID] = true
					}
				}
				if l.Finish != nil {
					ch, err := l.Finish(ctx, tx, p)
					if err != nil {
						return nil, "", false, err
					}
					if ch != nil {
						out = append(out, *ch)
					}
				}
				continue
			}
			kind := kinds[s.Kind]
			ids, err := l.Snapshot(ctx, tx, p, scope, kind, s.After, room)
			if err != nil {
				return nil, "", false, err
			}
			changes, err := l.resolve(ctx, tx, p, kind, ids, true)
			if err != nil {
				return nil, "", false, err
			}
			out = append(out, changes...)
			if len(ids) == room {
				s.After = ids[len(ids)-1]
			} else {
				s.Kind++
				s.After = ""
			}
			continue
		}
		visible := p.VisibleAfter(2, "library_id", "title_id")
		if l.CatalogSQL != nil {
			visible = l.CatalogSQL(p)
		}
		rows, e := tx.QueryContext(ctx, "SELECT seq,kind,item_id FROM "+l.Table+" WHERE seq>? AND (account_id='' OR account_id=?) AND (library_id='' OR "+visible+") ORDER BY seq LIMIT ?", append([]any{c.Seq, p.AccountID}, p.VisibleArgs(room)...)...)
		if e != nil {
			return nil, "", false, e
		}
		type entry struct{ kind, id string }
		var page []entry
		last := c.Seq
		for rows.Next() {
			var x entry
			if e = rows.Scan(&last, &x.kind, &x.id); e != nil {
				rows.Close()
				return nil, "", false, e
			}
			page = append(page, x)
		}
		rows.Close()
		if e = rows.Err(); e != nil {
			return nil, "", false, e
		}
		c.Seq = last
		for _, x := range page {
			if x.kind == "favourite" {
				if favourites[x.id] {
					continue
				}
				favourites[x.id] = true
			}
			changes, e := l.resolve(ctx, tx, p, x.kind, []string{x.id}, false)
			if e != nil {
				return nil, "", false, e
			}
			out = append(out, changes...)
		}
		if len(page) < room {
			c.Seq = max(c.Seq, maxSeq)
			break
		}
	}
	for i := range out {
		out[i].Generation = c.Seq
	}
	b, _ := json.Marshal(c)
	return out, base64.RawURLEncoding.EncodeToString(b), len(out) >= limit, nil
}
