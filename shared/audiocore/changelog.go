package audiocore

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"slices"

	"strings"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/shared/catalog"
)

// ChangeLog is a reusable ChangeFeed for modules whose items belong to one
// library each (audiobook, podcast). The module owns two tables:
//
//	<Table>(seq INTEGER PRIMARY KEY AUTOINCREMENT, library_id TEXT NOT NULL,
//	        account_id TEXT NOT NULL, kind TEXT NOT NULL, item_id TEXT NOT NULL,
//	        at_ns INTEGER NOT NULL)
//	<Table>_feed(id INTEGER PRIMARY KEY CHECK(id=1), pruned_through INTEGER NOT NULL)
//
// A row with account_id "" is a catalog change seen by every account granted
// its library; a row with an account is that account's own state (progress,
// bookmarks, ...). A row with library_id "" is account state that belongs to
// no library (for example a queue) and is replayed whatever is granted.
// LogChange keeps one row per (library, account, kind, item): emitted items
// are always resolved to their current state, so older rows add nothing.
//
// The cursor follows the music feed's design: the log position S processed
// for the set G of libraries fully synced at S, plus an optional library
// snapshot in progress. Each call first follows grant changes (a lost library
// is paged out as removals, "access_revoked"; a gained one paged in as
// upserts, "access_granted"), then replays the log after S for G. Every item
// is resolved against the account's current grants when it is emitted.
type ChangeLog struct {
	Table string
	// Kinds are the snapshot kinds, in snapshot order.
	Kinds []string
	// Snapshot pages the IDs of kind in library lib after after: the items
	// visible to p for mode "add", every item that ever belonged for "del".
	Snapshot func(ctx context.Context, q RowQueries, p Principal, lib, kind, mode, after string, limit int) ([]string, error)
	// Resolve returns the CatalogItem-style wrapper of every id p can still
	// see; ids left out are emitted as removals.
	Resolve func(ctx context.Context, q RowQueries, p Principal, kind string, ids []string) (map[string]any, error)
	// Finish, when set, returns at most one change emitted whenever a library
	// snapshot completes (account state outside any library, such as a queue,
	// whose visible content follows the grants).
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
	if _, e := tx.ExecContext(ctx, "DELETE FROM "+l.Table+" WHERE library_id=? AND account_id=? AND kind=? AND item_id=?", library, account, kind, id); e != nil {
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
	Library string `json:"l"`
	Mode    string `json:"m"` // "add" or "del"
	Kind    int    `json:"k"` // index in Kinds; len(Kinds) = Finish pending
	After   string `json:"a"`
}

type logCursor struct {
	Seq    int64    `json:"s"`
	Synced []string `json:"g"`
	// All: Synced is the outer sync cursor's grant list (see CompactSynced).
	All  bool         `json:"a,omitempty"`
	Snap *logSnapshot `json:"p,omitempty"`
}

func (l *ChangeLog) decode(ctx context.Context, raw string) (logCursor, error) {
	var c logCursor
	b, e := base64.RawURLEncoding.DecodeString(raw)
	if e != nil || Decode(strings.NewReader(string(b)), &c, 2048) != nil || c.Seq < 0 || len(c.Synced) > 64 {
		return c, ErrCursorExpired
	}
	var ok bool
	if c.Synced, ok = ExpandSynced(ctx, c.Synced, c.All); !ok {
		return c, ErrCursorExpired
	}
	c.All = false
	for _, lib := range c.Synced {
		if !catalog.ValidLibraryID(lib) {
			return c, ErrCursorExpired
		}
	}
	if s := c.Snap; s != nil && (s.Mode != "add" && s.Mode != "del" || s.Kind < 0 || s.Kind > len(l.Kinds) || !catalog.ValidLibraryID(s.Library) || (s.After != "" && !ValidID(s.After))) {
		return c, ErrCursorExpired
	}
	return c, nil
}

func (l *ChangeLog) resolve(ctx context.Context, q RowQueries, p Principal, kind string, ids []string, reason, gone string) ([]Change, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	items, e := l.Resolve(ctx, q, p, kind, ids)
	if e != nil {
		return nil, e
	}
	out := make([]Change, 0, len(ids))
	for _, id := range ids {
		c := Change{Kind: kind, ID: id, Item: items[id], Reason: reason}
		if c.Item == nil {
			c.Removed, c.Reason = true, gone
		}
		out = append(out, c)
	}
	return out, nil
}

// FeedHead reads a cursor watermark from the same snapshot as the page: the
// highest sequence number committed or pruned. It reads rows, never the
// counter behind seq, which on PostgreSQL advances before a commit.
func (a *App) FeedHead(ctx context.Context, tx *sql.Tx, table, account string) (int64, int64, error) {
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
func (l *ChangeLog) ChangesSince(ctx context.Context, app *App, p Principal, raw string, limit int) ([]Change, string, bool, error) {
	tx, e := app.ReadTx(ctx)
	if e != nil {
		return nil, "", false, e
	}
	defer tx.Rollback()
	maxSeq, pruned, e := app.FeedHead(ctx, tx, l.Table, p.AccountID)
	if e != nil {
		return nil, "", false, e
	}
	c := logCursor{Seq: maxSeq, Synced: []string{}}
	if raw != "" {
		if c, e = l.decode(ctx, raw); e != nil {
			return nil, "", false, e
		}
		if c.Seq < pruned || c.Seq > maxSeq {
			return nil, "", false, ErrCursorExpired
		}
	}
	query := "SELECT library_id FROM books WHERE id=?"
	if l.Table == "podcast_changes" {
		query = "SELECT library FROM podcast_shows WHERE id=?"
	}
	granted, e := app.FeedScopes(ctx, tx, p, query)
	if e != nil {
		return nil, "", false, e
	}
	out := []Change{}
	for len(out) < limit {
		room := limit - len(out)
		if s := c.Snap; s != nil {
			if (s.Mode == "add") != slices.Contains(granted, s.Library) {
				// Access changed mid-snapshot: an interrupted add counts as
				// synced so the revoke pass removes what was sent; an
				// interrupted removal restarts as an add.
				if s.Mode == "add" {
					c.Synced = append(c.Synced, s.Library)
					slices.Sort(c.Synced)
				}
				c.Snap = nil
				continue
			}
			if s.Kind == len(l.Kinds) {
				if l.Finish != nil {
					ch, e := l.Finish(ctx, tx, p)
					if e != nil {
						return nil, "", false, e
					}
					if ch != nil {
						out = append(out, *ch)
					}
				}
				if s.Mode == "add" {
					c.Synced = append(c.Synced, s.Library)
				} else {
					c.Synced = slices.DeleteFunc(c.Synced, func(lib string) bool { return lib == s.Library })
				}
				slices.Sort(c.Synced)
				c.Snap = nil
				continue
			}
			kind := l.Kinds[s.Kind]
			var ids []string
			if s.Mode == "del" && TrackedSync(ctx) {
				ids, e = SeenIDs(ctx, tx, p, s.Library, kind, s.After, room)
			} else {
				ids, e = l.Snapshot(ctx, tx, p, s.Library, kind, s.Mode, s.After, room)
			}
			if e != nil {
				return nil, "", false, e
			}
			reason, gone := "access_granted", "deleted"
			if s.Mode == "del" {
				reason, gone = "changed", "access_revoked"
			}
			changes, e := l.resolve(ctx, tx, p, kind, ids, reason, gone)
			if e != nil {
				return nil, "", false, e
			}
			for i := range changes {
				changes[i].Scope = s.Library
			}
			out = append(out, changes...)
			if len(ids) == room {
				s.After = ids[len(ids)-1]
				continue
			}
			s.Kind, s.After = s.Kind+1, ""
			continue
		}
		if i := slices.IndexFunc(c.Synced, func(lib string) bool { return !slices.Contains(granted, lib) }); i >= 0 {
			c.Snap = &logSnapshot{Library: c.Synced[i], Mode: "del"}
			continue
		}
		if i := slices.IndexFunc(granted, func(lib string) bool { return !slices.Contains(c.Synced, lib) }); i >= 0 {
			c.Snap = &logSnapshot{Library: granted[i], Mode: "add"}
			continue
		}
		if len(c.Synced) == 0 {
			c.Seq = maxSeq
			break
		}
		rows, e := tx.QueryContext(ctx, "SELECT seq,kind,item_id,library_id,title_id FROM "+l.Table+" WHERE seq>? AND (account_id='' OR account_id=?) AND (library_id='' OR "+p.VisibleSQL("library_id", "title_id")+") ORDER BY seq LIMIT ?", c.Seq, p.AccountID, room)
		if e != nil {
			return nil, "", false, e
		}
		type entry struct{ kind, id, lib, title string }
		var page []entry
		last := c.Seq
		for rows.Next() {
			var x entry
			if e = rows.Scan(&last, &x.kind, &x.id, &x.lib, &x.title); e != nil {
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
			changes, e := l.resolve(ctx, tx, p, x.kind, []string{x.id}, "changed", "deleted")
			if e != nil {
				return nil, "", false, e
			}
			for i := range changes {
				scope := x.lib
				if x.title != "" && !p.CanView(scope, "") {
					scope = "t-" + x.title
				}
				changes[i].Scope = scope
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
	c.Synced, c.All = CompactSynced(ctx, c.Synced)
	b, _ := json.Marshal(c)
	return out, base64.RawURLEncoding.EncodeToString(b), len(out) >= limit, nil
}

// TrackedSync distinguishes the signed HTTP feed from direct module readers.
func TrackedSync(ctx context.Context) bool { return ctx.Value(syncGrantsKey{}) != nil }

// SeenIDs pages the last known membership even after a library was deleted.
// Resolving these IDs again preserves items still visible under another share.
func SeenIDs(ctx context.Context, q RowQueries, p Principal, scope, kind, after string, limit int) ([]string, error) {
	rows, e := q.QueryContext(ctx, "SELECT item_id FROM audio_sync_seen WHERE account_id=? AND scope=? AND kind=? AND item_id>? ORDER BY item_id LIMIT ?", p.AccountID, scope, kind, after, limit)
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
