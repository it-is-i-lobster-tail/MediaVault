package audiocore

import (
	"database/sql"
	"encoding/base64"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/it-is-i-lobster-tail/mediavault/core/access"
	"github.com/it-is-i-lobster-tail/mediavault/core/db"
)

func (a *App) scans(w http.ResponseWriter, r *http.Request, p Principal) error {
	a.scanMu.Lock()
	defer a.scanMu.Unlock()
	out := []map[string]any{}
	for _, lib := range slices.Sorted(maps.Keys(a.Folders())) {
		if a.Folders()[lib].Root == "" || !p.Scope.Can(access.View, access.Ref{LibraryID: lib}) {
			continue
		}
		var generation, at int64
		var digest string
		var files, errs int
		e := a.db.QueryRowContext(r.Context(), "SELECT generation,digest,accepted_ns,files,errors FROM audio_scans WHERE library_id=?", lib).Scan(&generation, &digest, &at, &files, &errs)
		if e != nil && !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		report := func(kind string) (ScanStatus, error) {
			for _, m := range a.modules {
				if imp, ok := m.(ScanImporter); ok && enabled(m) && imp.MediaKind() == kind {
					if rep, ok := m.(ScanReporter); ok {
						s, _, e := rep.ScanStatus(r.Context(), lib, kind)
						return s, e
					}
				}
			}
			return ScanStatus{}, nil
		}
		row := func(kind, root string, s ScanStatus, failure string) map[string]any {
			codes := s.ErrorCodes
			if codes == nil {
				codes = map[string]int{}
			}
			return map[string]any{"library_id": lib, "media_kind": kind, "root": root, "last_generation": s.Generation, "accepted_at_ns": s.AcceptedNS,
				"files": s.Files, "file_errors": s.Errors, "file_error_codes": codes, "overflow_files": s.Overflow, "failure_code": failure}
		}
		// The primary root's counts come from the core scan record; a
		// module reporting its kind adds the details.
		primary, e := report(a.Folders()[lib].Kind)
		if e != nil {
			return e
		}
		primary.Generation, primary.AcceptedNS, primary.Files, primary.Errors = generation, at, files, errs
		out = append(out, row(a.Folders()[lib].Kind, "primary", primary, a.scanFailure[lib]))

	}
	JSON(w, 200, map[string]any{"scans": out})
	return nil
}
func (a *App) status(w http.ResponseWriter, r *http.Request, p Principal) error {
	a.streams.Lock()
	n := a.streamCount
	a.streams.Unlock()
	JSON(w, 200, map[string]any{"state_free_bytes": FreeBytes(a.C.StateDir), "denied_requests": a.Metrics.Denied.Load(), "progress_conflicts": a.Metrics.Conflicts.Load(), "stream_write_failures": a.Metrics.StreamStalls.Load(), "active_streams": n})
	return nil
}

func (a *App) libraries(w http.ResponseWriter, r *http.Request, p Principal) error {
	out, e := a.libraryList(r, p)
	if e != nil {
		return e
	}
	JSON(w, 200, map[string]any{"libraries": out})
	return nil
}
func (a *App) metrics(w http.ResponseWriter, r *http.Request, p Principal) error {
	snap := a.Metrics.Snapshot()
	snap["gauges"] = a.searchGauges()
	JSON(w, 200, snap)
	return nil
}
func (a *App) registerCore(rt *Router) {
	rt.Handle("GET", "/libraries", Listener, a.libraries)
	rt.Handle("GET", "/me", Listener, a.me)
	rt.Handle("GET", "/me/continue", Listener, a.continueList)
	rt.Handle("GET", "/me/bookmarks", Listener, a.bookmarks)
	rt.Handle("POST", "/me/bookmarks", Listener, a.Idempotent(a.addBookmark))
	rt.Handle("POST", "/me/durable/bookmarks", Listener, a.DurableCreate(a.addBookmark))
	rt.Handle("DELETE", "/me/bookmarks/{id}", Listener, a.Idempotent(a.deleteBookmark))
	rt.Handle("GET", "/search", Listener, a.search)
	rt.Handle("GET", "/sync", Listener, a.sync)
	rt.Handle("GET", "/me/home", Listener, a.home)
	rt.Handle("GET", "/artwork/{hash}", Listener, a.artwork)
	rt.Handle("POST", "/artwork/objects", Listener, NotBuilt)
	rt.Handle("GET", "/admin/scans", AdminOnly, a.scans)
	rt.Handle("GET", "/admin/status", AdminOnly, a.status)
	rt.Handle("GET", "/admin/metrics", AdminOnly, a.metrics)
	rt.Handle("GET", "/admin/system", AdminOnly, a.system)
	rt.Handle("GET", "/admin/system/search-indexes", AdminOnly, a.searchIndexes)
	rt.Handle("POST", "/admin/system/search-indexes/{index}/rebuild", AdminOnly, a.rebuildSearchIndex)
	rt.Handle("GET", "/admin/audit", AdminOnly, a.audit)
}

var auditCursor = regexp.MustCompile(`^[A-Za-z0-9_-]{1,512}$`)

// audit lists audit entries newest first (created DESC, id DESC). q is a
// case-insensitive substring of actor, operation or target. The opaque cursor
// is base64url("<created>.<id>") of the last entry of the previous page.
func (a *App) audit(w http.ResponseWriter, r *http.Request, p Principal) error {
	// Strict: a malformed escape is a 400, never a silently dropped filter.
	qv, e := StrictQuery(r.URL.RawQuery, "q", "cursor", "limit")
	if e != nil {
		return e
	}
	q := qv.Get("q")
	if !utf8.ValidString(q) || utf8.RuneCountInString(q) > 200 || strings.ContainsFunc(q, func(c rune) bool { return c < 0x20 || c == 0x7f }) {
		return ErrInvalid
	}
	q = Fold(q)
	limit := 50
	if s, ok := qv["limit"]; ok {
		n, e := strconv.Atoi(s[0])
		if e != nil || n < 1 || n > 100 || s[0] != strconv.Itoa(n) {
			return ErrInvalid
		}
		limit = n
	}
	afterAt, afterID := int64(1<<62), ""
	if c, ok := qv["cursor"]; ok {
		raw, e := base64.RawURLEncoding.DecodeString(c[0])
		at, id, found := strings.Cut(string(raw), ".")
		n, e2 := strconv.ParseInt(at, 10, 64)
		if !auditCursor.MatchString(c[0]) || e != nil || !found || e2 != nil || n < 0 || (!ValidID(id) && !db.ValidID(id)) {
			return ErrInvalid
		}
		afterAt, afterID = n, id
	}
	// audit_by_time serves the ordering and the cursor; q is matched with
	// Unicode simple lower-casing on both sides (Fold / mediavault_fold).
	hint := " INDEXED BY audit_by_time"
	if db.DialectOf(a.db) == db.Postgres {
		hint = "" // SQLite's spelling; PostgreSQL picks the index itself
	}
	rows, e := a.db.QueryContext(r.Context(), `SELECT id,actor,operation,target,created FROM audit`+hint+`
 WHERE (created<? OR (created=? AND id<?))
   AND (?='' OR instr(mediavault_fold(actor),?)>0 OR instr(mediavault_fold(operation),?)>0 OR instr(mediavault_fold(target),?)>0)
 ORDER BY created DESC, id DESC LIMIT ?`, afterAt, afterAt, afterID, q, q, q, q, limit+1)
	if e != nil {
		return e
	}
	defer rows.Close()
	type entry struct {
		ID        string `json:"id"`
		Actor     string `json:"actor"`
		Operation string `json:"operation"`
		Target    string `json:"target"`
		CreatedAt string `json:"created_at"`
		created   int64
	}
	out := []entry{}
	for rows.Next() {
		var v entry
		if e = rows.Scan(&v.ID, &v.Actor, &v.Operation, &v.Target, &v.created); e != nil {
			return e
		}
		v.CreatedAt = time.Unix(v.created, 0).UTC().Format(time.RFC3339)
		out = append(out, v)
	}
	if e = rows.Err(); e != nil {
		return e
	}
	next := ""
	if len(out) > limit {
		out = out[:limit]
		last := out[limit-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(last.created, 10) + "." + last.ID))
	}
	JSON(w, 200, map[string]any{"entries": out, "next_cursor": next})
	return nil
}
