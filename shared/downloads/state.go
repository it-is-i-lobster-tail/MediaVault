package downloads

import (
	"context"
	"database/sql"
	"slices"
	"time"

	"github.com/it-is-i-lobster-tail/mediavault/audio/core"
	"github.com/it-is-i-lobster-tail/mediavault/media/audiotranscode"
)

func (m *Module) hold(file string, release func()) {
	m.mu.Lock()
	old := m.holds[file]
	m.holds[file] = release
	m.mu.Unlock()
	if old != nil {
		old()
	}
}

func (m *Module) held(file string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.holds[file]
	return ok
}

func (m *Module) forgetHold(file string) {
	m.mu.Lock()
	release := m.holds[file]
	delete(m.holds, file)
	m.mu.Unlock()
	if release != nil {
		release()
	}
}

// Update the file map and the cache count under the same lock. A concurrent
// confirm or delete must never release a pin before the cache acquired it.
func (m *Module) pin(file, key string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, had := m.pins[file]; had {
		return false
	}
	if !m.svc.Cache.Pin(key, true) {
		return false
	}
	m.pins[file] = key
	return true
}

func (m *Module) unpin(file string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if key, had := m.pins[file]; had {
		delete(m.pins, file)
		m.svc.Cache.Pin(key, false)
	}
}

func (m *Module) forgetFile(file string) {
	m.forgetHold(file)
	m.unpin(file)
}

// broadcast wakes long-polls.
func (m *Module) broadcast() {
	m.mu.Lock()
	close(m.changed)
	m.changed = make(chan struct{})
	m.mu.Unlock()
}

func (m *Module) waitChan() <-chan struct{} {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.changed
}

// aggregateSQL derives a download's state from its files: stale wins; failed
// when a file failed and none is in progress; transcoding while any file is
// in progress (or some are ready and others queued); queued when nothing
// started; otherwise ready.
const aggregateSQL = `SELECT CASE
 WHEN sum(state='stale')>0 THEN 'stale'
 WHEN sum(state='failed')>0 AND sum(state IN ('queued','transcoding'))=0 THEN 'failed'
 WHEN sum(state='transcoding')>0 OR (sum(state='queued')>0 AND sum(state IN ('ready','failed'))>0) THEN 'transcoding'
 WHEN sum(state='queued')>0 THEN 'queued'
 ELSE 'ready' END FROM download_files WHERE download_id=?`

// refresh recomputes a download's state and gives it a new revision.
func refresh(ctx context.Context, tx *sql.Tx, id string) error {
	var state string
	if e := tx.QueryRowContext(ctx, aggregateSQL, id).Scan(&state); e != nil {
		return e
	}
	_, e := tx.ExecContext(ctx, "UPDATE downloads SET state=?,revision=?,updated_ns=? WHERE id=?", state, core.NewID(), time.Now().UnixNano(), id)
	return e
}

// Ignore late notifications after a file has been confirmed, deleted or
// marked stale, or a newer worker has already published a ready file.
const pendingFile = "state IN ('queued','transcoding') AND confirmed_ns=0"

// setFile changes one file's persisted state (only when it differs) and
// refreshes its download. where limits the transition (e.g. "state='queued'").
func (m *Module) setFile(ctx context.Context, file, state, code string, ent *audiotranscode.Entry, where string) {
	ctx = context.WithoutCancel(ctx)
	changed, pinned := false, false
	err := m.app.Write(ctx, func(tx *sql.Tx) error {
		size, sum := int64(0), ""
		if ent != nil {
			size, sum = ent.Size, ent.SHA256
		}
		q := "UPDATE download_files SET state=?,failure_code=?,bytes=?,sha256=? WHERE id=? AND NOT (state=? AND failure_code=? AND bytes=? AND sha256=?)"
		if where != "" {
			q += " AND " + where
		}
		res, e := tx.ExecContext(ctx, q, state, code, size, sum, file, state, code, size, sum)
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return nil
		}
		changed = true
		var id string
		var confirmed int64
		if e := tx.QueryRowContext(ctx, "SELECT download_id,confirmed_ns FROM download_files WHERE id=?", file).Scan(&id, &confirmed); e != nil {
			return e
		}
		if e := refresh(ctx, tx, id); e != nil {
			return e
		}
		// The ready row becomes visible at commit. Reserve its cache pin
		// first, while the writer still excludes confirmation and deletion.
		// Confirmation or deletion on a peer cannot release local pins.
		if ent != nil && confirmed == 0 && !m.svc.Replicated() {
			pinned = m.pin(file, ent.Key)
		}
		return nil
	})
	if err != nil {
		if pinned {
			m.unpin(file)
		}
		m.app.Log.Warn("download_state_write_failed")
		return
	}
	if changed {
		m.broadcast()
	}
}

// jobChanged runs after a transcode job starts, finishes, fails or is
// cancelled. It records the result for the files waiting on the key.
func (m *Module) jobChanged(key string) {
	ctx := context.Background()
	state, msg := m.svc.JobState(key)
	rows, e := m.app.Read().QueryContext(ctx, `SELECT f.id FROM download_files f WHERE f.cache_key=? AND f.state IN ('queued','transcoding')`, key)
	if e != nil {
		return
	}
	var all []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			all = append(all, id)
		}
	}
	rows.Close()
	for _, id := range all {
		switch state {
		case "ready":
			if ent, ok := m.svc.Cache.Peek(key); ok {
				m.setFile(ctx, id, "ready", "", &ent, pendingFile)
			}
			m.forgetHold(id)
		case "failed":
			m.fail(ctx, id, msg)
			m.forgetHold(id)
		case "running":
			m.setFile(ctx, id, "transcoding", "", nil, pendingFile)
		default: // cancelled or gone: back to queued, requeued on the next read
			m.setFile(ctx, id, "queued", "", nil, pendingFile)
		}
	}
	m.broadcast()
}

// resume runs at startup: pending files take their holds again (their jobs
// are requeued) and ready, unconfirmed files pin their entries.
func (m *Module) resume(ctx context.Context) {
	rows, e := m.app.Read().QueryContext(ctx, `SELECT f.id,d.account,f.media_kind,f.item_id,f.source_digest,f.profile,f.cache_key,f.state,f.confirmed_ns
 FROM download_files f JOIN downloads d ON d.id=f.download_id WHERE f.cache_key!='' AND f.state IN ('queued','transcoding','ready')`)
	if e != nil {
		return
	}
	type row struct {
		file, account, kind, id, digest, profile, key, st string
		confirmed                                         int64
	}
	var all []row
	for rows.Next() {
		var r row
		if rows.Scan(&r.file, &r.account, &r.kind, &r.id, &r.digest, &r.profile, &r.key, &r.st, &r.confirmed) == nil {
			all = append(all, r)
		}
	}
	rows.Close()
	for _, r := range all {
		if r.st == "ready" {
			if r.confirmed == 0 {
				m.pin(r.file, r.key)
			}
			continue
		}
		m.setFile(ctx, r.file, "queued", "", nil, "")
		ref := core.MediaRef{Kind: r.kind, ID: r.id}
		m.ensureFile(ctx, core.Principal{AccountID: r.account}, r.file, ref, r.digest, r.profile, r.key)
	}
}

// ensureFile queues a missing representation and takes a hold only when
// the same server will see confirmations and deletions. A cold replica may
// need to regenerate a ready file, so all transitions require a pending row.
func (m *Module) ensureFile(ctx context.Context, p core.Principal, file string, ref core.MediaRef, digest, profile, key string) error {
	if m.held(file) {
		return nil
	}
	mf, e := m.app.ResolveMedia(ctx, p, ref)
	if e != nil {
		return e
	}
	if mf.Digest != digest {
		return errRevision
	}
	src, plan, e := m.svc.PlanFor(ctx, ref, mf)
	if e != nil {
		return e
	}
	rep, ok := audiotranscode.Find(plan, profile)
	if !ok || m.svc.Key(src, rep) != key {
		m.setFile(ctx, file, "stale", "representation_changed", nil, pendingFile)
		return errRevision
	}
	_, release, e := m.svc.Ensure(ctx, ref, p.AccountID, mf, src, rep, audiotranscode.PriorityDownload, !m.svc.Replicated())
	if e != nil {
		m.fail(ctx, file, errCode(e))
		return e
	}
	// On a replica the scheduler owns this fill until completion. A peer
	// can finish or delete the download without a local callback.
	if !m.svc.Replicated() {
		m.hold(file, release)
	}
	return nil
}

// Download failure codes: a closed set, listed in api/neptone.yaml
// (DownloadFailureCode) and docs/transcoding.md; TestFailureCodesMatchSpec
// keeps them equal.
var (
	// staleCodes: the source changed or went away; final, re-request.
	staleCodes = []string{"item_removed", "access_revoked", "media_revision_changed", "representation_changed", "episode_audio_unavailable"}
	// failedCodes: the file could not be produced.
	failedCodes = []string{"encode_failed", "output_verification_failed", "timeout", "cancelled", "cache_full", "disk_full",
		"transcode_queue_full", "transcode_stopping", "profile_unavailable"}
)

// outcome maps a job or source error code to a file state and a code from
// the closed set. The library no longer offering an item (the scanner
// marked it unavailable, or its library root is gone) is item_removed, the
// same as a deleted row; anything unknown is encode_failed.
func outcome(code string) (state, out string) {
	if code == "media_unavailable" {
		code = "item_removed"
	}
	switch {
	case slices.Contains(staleCodes, code):
		return "stale", code
	case slices.Contains(failedCodes, code):
		return "failed", code
	}
	return "failed", "encode_failed"
}

// sourceGone is the stale code for a 409 from ResolveMedia.
func sourceGone(code string) string {
	if st, c := outcome(code); st == "stale" {
		return c
	}
	return "item_removed"
}

func (m *Module) fail(ctx context.Context, file, code string) {
	// Local resource pressure must not turn another node's in-progress
	// download into a terminal failure. Retry on the next reconciliation.
	if m.svc.Replicated() && code != "encode_failed" && code != "output_verification_failed" {
		return
	}
	st, c := outcome(code)
	m.setFile(ctx, file, st, c, nil, pendingFile)
}
