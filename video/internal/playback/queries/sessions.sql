-- name: InsertPlaySession :exec
INSERT INTO play_sessions (id, user_id, session_id, device_id, item_id, media_file_id, mode, audio_stream,
                           capabilities, plan, position_ms, state, created_at, last_seen_at, last_api_at)
VALUES (sqlc.arg(id), sqlc.arg(user_id), sqlc.arg(session_id), sqlc.arg(device_id), sqlc.arg(item_id),
        sqlc.arg(media_file_id), sqlc.arg(mode), sqlc.narg(audio_stream), sqlc.arg(capabilities), sqlc.arg(plan),
        sqlc.arg(position_ms), 'playing', sqlc.arg(now), sqlc.arg(now), sqlc.arg(now));

-- name: EndDevicePlaySessions :many
UPDATE play_sessions SET ended_at = sqlc.arg(now), state = 'ended'
WHERE device_id = sqlc.arg(device_id) AND ended_at IS NULL
RETURNING id, user_id, device_id, item_id, position_ms, plan;

-- name: EndAuthPlaySessions :many
UPDATE play_sessions SET ended_at = sqlc.arg(now), state = 'ended'
WHERE session_id = sqlc.arg(session_id) AND ended_at IS NULL
RETURNING id, user_id, device_id, item_id, position_ms, plan;

-- name: EndIdlePlaySessions :many
-- Idle, too old, or its item or media file deleted by a scan.
UPDATE play_sessions SET ended_at = sqlc.arg(now), state = 'ended'
WHERE ended_at IS NULL AND (last_seen_at < sqlc.arg(idle_before) OR created_at < sqlc.arg(created_before)
  OR NOT EXISTS (SELECT 1 FROM items i WHERE i.id = play_sessions.item_id)
  OR NOT EXISTS (SELECT 1 FROM media_files m WHERE m.id = play_sessions.media_file_id))
RETURNING id, user_id, device_id, item_id, position_ms, plan;

-- name: EndPlaySession :execrows
UPDATE play_sessions
SET ended_at = sqlc.arg(now), state = 'stopped', position_ms = COALESCE(sqlc.narg(position_ms), position_ms)
WHERE id = sqlc.arg(id) AND ended_at IS NULL;

-- name: PurgeEndedPlaySessions :execrows
DELETE FROM play_sessions WHERE ended_at IS NOT NULL AND ended_at < sqlc.arg(ended_before);

-- name: GetUserPlaySession :one
SELECT * FROM play_sessions WHERE id = sqlc.arg(id) AND user_id = sqlc.arg(user_id);

-- name: ListUserLivePlaySessions :many
-- A user's live play sessions, newest first, after the keyset
-- (after_created_at, after_id); the first page passes after_created_at
-- above every real value.
SELECT * FROM play_sessions
WHERE user_id = sqlc.arg(user_id) AND ended_at IS NULL
  AND EXISTS (SELECT 1 FROM items i WHERE i.id = play_sessions.item_id AND
      (i.library_id IN (SELECT value FROM json_each(sqlc.arg(libs))) OR
       i.title_id IN (SELECT value FROM json_each(sqlc.arg(titles)))))
  AND last_seen_at >= sqlc.arg(idle_before) AND created_at >= sqlc.arg(created_before)
  AND (created_at < sqlc.arg(after_created_at) OR (created_at = sqlc.arg(after_created_at) AND play_sessions.id < sqlc.arg(after_id)))
ORDER BY created_at DESC, play_sessions.id DESC
LIMIT sqlc.arg(lim);

-- name: ResolvePlaySession :one
-- A play session usable by a signed URL: not ended, within its idle and
-- age limits, its auth session alive, its user enabled. The caller checks view access.
SELECT sqlc.embed(ps), i.library_id, COALESCE(i.title_id, '') AS title_id FROM play_sessions ps
JOIN sessions s ON s.id = ps.session_id
JOIN users u ON u.id = ps.user_id
JOIN items i ON i.id = ps.item_id
JOIN media_files m ON m.id = ps.media_file_id
WHERE ps.id = sqlc.arg(id)
  AND ps.ended_at IS NULL
  AND ps.last_seen_at >= sqlc.arg(idle_before)
  AND ps.created_at >= sqlc.arg(created_before)
  AND s.user_id = ps.user_id
  AND s.refresh_expires_at > sqlc.arg(now)
  AND u.disabled = 0;

-- name: ListLiveSessionRefs :many
SELECT ps.id, ps.user_id, i.library_id, COALESCE(i.title_id, '') AS title_id
FROM play_sessions ps JOIN items i ON i.id = ps.item_id
WHERE ps.ended_at IS NULL AND (sqlc.arg(lib) = '' OR i.library_id = sqlc.arg(lib));

-- name: EndHiddenSession :one
UPDATE play_sessions SET state = 'ended', ended_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND ended_at IS NULL
RETURNING id, user_id, device_id, item_id, position_ms, plan;

-- name: TouchPlaySessionMedia :exec
-- A media request: last_seen_at moves to seen, which the caller caps at
-- 2 hours after the last authenticated request.
UPDATE play_sessions SET last_seen_at = sqlc.arg(seen)
WHERE id = sqlc.arg(id) AND ended_at IS NULL AND last_seen_at < sqlc.arg(seen);

-- name: TouchPlaySessionAPI :exec
-- An authenticated request about the session.
UPDATE play_sessions SET last_api_at = sqlc.arg(now), last_seen_at = CASE WHEN last_seen_at > sqlc.arg(now) THEN last_seen_at ELSE sqlc.arg(now) END
WHERE id = sqlc.arg(id) AND ended_at IS NULL;

-- name: UpdatePlayProgress :execrows
UPDATE play_sessions
SET position_ms = sqlc.arg(position_ms), state = sqlc.arg(state), last_seen_at = sqlc.arg(now), last_api_at = sqlc.arg(now),
    progress_written_at = sqlc.arg(now), played_counted = CASE WHEN played_counted > CAST(sqlc.arg(counted) AS INTEGER) THEN played_counted ELSE CAST(sqlc.arg(counted) AS INTEGER) END
WHERE id = sqlc.arg(id) AND ended_at IS NULL;

-- name: MarkMasterServed :one
-- The multivariant playlist is being served: fix the plan and return it,
-- in one statement, so no plan change can slip between the read and the
-- mark.
UPDATE play_sessions SET master_served = 1
WHERE id = sqlc.arg(id) AND ended_at IS NULL
RETURNING plan;

-- name: UpdateUnservedPlan :execrows
-- Changes the plan of a live session whose multivariant playlist has not
-- been served yet.
UPDATE play_sessions SET plan = sqlc.arg(plan)
WHERE id = sqlc.arg(id) AND ended_at IS NULL AND master_served = 0;

-- name: CountLiveGPUPlaySessions :one
-- Live play sessions pinned to a hardware encoder, other than the device's
-- own (which the create about to be made ends): the GPU slots MediaVault has
-- promised. A plan stores its encoder at $.video.encoder, absent for a
-- copy (NULL, which no comparison counts).
SELECT COUNT(*) FROM play_sessions
WHERE ended_at IS NULL
  AND last_seen_at >= sqlc.arg(idle_before) AND created_at >= sqlc.arg(created_before)
  AND device_id != sqlc.arg(device_id)
  AND json_extract(plan, '$.video.encoder') != 'software';

-- name: ItemAccessRef :one
SELECT library_id, COALESCE(title_id, '') AS title_id FROM items WHERE id = ?;
