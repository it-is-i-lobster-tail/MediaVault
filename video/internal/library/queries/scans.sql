-- name: ActiveScanCount :one
SELECT COUNT(*) FROM scans WHERE library_id = ? AND state IN ('queued', 'running');

-- name: InsertScan :exec
INSERT INTO scans (id, library_id, state, triggered_by, created_at) VALUES (?, ?, 'queued', ?, ?);

-- name: LastScanTimes :many
-- When each library's newest scan that counts as having run was created:
-- done, or still queued or running. Failed and cancelled scans do not count,
-- so the schedule tries again.
SELECT library_id, CAST(MAX(created_at) AS INTEGER) AS created_at FROM scans
WHERE state IN ('queued', 'running', 'done')
GROUP BY library_id;

-- name: MarkScanRunning :execrows
UPDATE scans SET state = 'running', started_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state = 'queued';

-- name: MarkScanFinished :execrows
UPDATE scans SET
    state = sqlc.arg(state), finished_at = sqlc.arg(now),
    files_seen = sqlc.arg(files_seen), files_added = sqlc.arg(files_added),
    files_changed = sqlc.arg(files_changed), files_removed = sqlc.arg(files_removed),
    items_added = sqlc.arg(items_added), items_removed = sqlc.arg(items_removed),
    error = sqlc.arg(error)
WHERE id = sqlc.arg(id) AND state IN ('queued', 'running');

-- name: FailInterruptedScans :execrows
UPDATE scans SET state = 'failed', finished_at = sqlc.arg(now), error = 'interrupted by a server restart'
WHERE state IN ('queued', 'running');

-- name: GetScan :one
SELECT * FROM scans WHERE id = ?;

-- name: ListScans :many
SELECT * FROM scans
WHERE (sqlc.arg(library_id) = '' OR library_id = sqlc.arg(library_id))
  AND (sqlc.arg(after_id) = '' OR created_at < sqlc.arg(after_created) OR (created_at = sqlc.arg(after_created) AND id < sqlc.arg(after_id)))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(lim);

-- name: InsertScanEntry :exec
INSERT INTO scan_entries (scan_id, severity, code, rel_path, message) VALUES (?, ?, ?, ?, ?);

-- name: ListScanEntries :many
SELECT id, severity, code, rel_path, message FROM scan_entries
WHERE scan_id = sqlc.arg(scan_id)
  AND (sqlc.arg(severity) = '' OR severity = sqlc.arg(severity))
  AND id > sqlc.arg(after_id)
ORDER BY id
LIMIT sqlc.arg(lim);

-- name: LibrarySourceMode :one
SELECT source_mode FROM libraries WHERE id = ?;
