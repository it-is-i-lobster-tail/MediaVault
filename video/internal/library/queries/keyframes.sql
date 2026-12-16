-- name: GetKeyframes :one
SELECT size, mtime, times, duration_ms, gop_bytes FROM media_keyframes
WHERE media_file_id = sqlc.arg(media_file_id) AND stream = sqlc.arg(stream);

-- name: UpsertKeyframes :exec
INSERT INTO media_keyframes (media_file_id, stream, size, mtime, times, duration_ms, gop_bytes, created_at)
VALUES (sqlc.arg(media_file_id), sqlc.arg(stream), sqlc.arg(size), sqlc.arg(mtime), sqlc.arg(times),
        sqlc.arg(duration_ms), sqlc.narg(gop_bytes), sqlc.arg(now))
ON CONFLICT (media_file_id, stream) DO UPDATE SET
    size = excluded.size, mtime = excluded.mtime, times = excluded.times,
    duration_ms = excluded.duration_ms, gop_bytes = excluded.gop_bytes, created_at = excluded.created_at;

-- name: ListKeyframesWithoutBytes :many
-- Present files of a library whose stored keyframe index is current but
-- was built before byte counts were recorded (migration 0004).
SELECT m.id, m.folder_id, m.rel_path, m.item_id, m.size, m.mtime, k.stream
FROM media_files m
JOIN media_keyframes k ON k.media_file_id = m.id AND k.size = m.size AND k.mtime = m.mtime
WHERE m.library_id = ? AND m.missing_since IS NULL AND m.item_id IS NOT NULL AND k.gop_bytes IS NULL
ORDER BY m.folder_id, m.rel_path;
