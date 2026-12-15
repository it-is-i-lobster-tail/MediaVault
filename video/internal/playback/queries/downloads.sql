-- name: InsertDownload :exec
INSERT INTO downloads (id, user_id, device_id, auth_session_id, item_id, media_file_id, file_size, file_mtime,
                       level, audio_mode, dynamic_range, capabilities, plan, state, total_segments,
                       estimated_bytes, created_at, expires_at)
VALUES (sqlc.arg(id), sqlc.arg(user_id), sqlc.arg(device_id), sqlc.arg(auth_session_id), sqlc.arg(item_id),
        sqlc.arg(media_file_id), sqlc.arg(file_size), sqlc.arg(file_mtime), sqlc.arg(level), sqlc.arg(audio_mode),
        sqlc.arg(dynamic_range), sqlc.arg(capabilities), sqlc.arg(plan), sqlc.arg(state), sqlc.narg(total_segments),
        sqlc.arg(estimated_bytes), sqlc.arg(now), sqlc.arg(expires_at));

-- name: CountDeviceLiveDownloads :one
SELECT COUNT(*) FROM downloads
WHERE device_id = sqlc.arg(device_id) AND state IN ('preparing', 'ready') AND expires_at > sqlc.arg(now);

-- name: GetDeviceDownload :one
SELECT * FROM downloads WHERE id = sqlc.arg(id) AND device_id = sqlc.arg(device_id);

-- name: GetDownload :one
SELECT * FROM downloads WHERE id = sqlc.arg(id);

-- name: ListDeviceDownloads :many
-- A device's grants, newest first, after the keyset (after_created_at,
-- after_id); ended ones only while their retention lasts.
SELECT * FROM downloads
WHERE device_id = sqlc.arg(device_id)
  AND (ended_at IS NULL OR ended_at >= sqlc.arg(ended_after))
  AND (created_at < sqlc.arg(after_created_at) OR (created_at = sqlc.arg(after_created_at) AND id < sqlc.arg(after_id)))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(lim);

-- name: DeleteDeviceDownload :one
DELETE FROM downloads WHERE id = sqlc.arg(id) AND device_id = sqlc.arg(device_id)
RETURNING plan;

-- name: RenewDownload :execrows
UPDATE downloads SET expires_at = sqlc.arg(expires_at)
WHERE id = sqlc.arg(id) AND state IN ('preparing', 'ready') AND expires_at > sqlc.arg(now);

-- name: DownloadUser :one
-- What a download operation needs to know about the caller's account.
SELECT may_download, disabled FROM users WHERE id = sqlc.arg(id);

-- name: ResolveDownload :one
-- A grant named by a signed URL, with every condition it must meet to
-- resolve: the grant itself live, its sign-in session alive, its user
-- enabled and allowed to download, its item and media file present and
-- its item's library still visible to the user.
SELECT d.*,
       CAST(CASE WHEN s.id IS NOT NULL AND s.user_id = d.user_id AND s.refresh_expires_at > sqlc.arg(now) THEN 1 ELSE 0 END AS INTEGER) AS session_ok,
       CAST(CASE WHEN u.disabled = 0 THEN 1 ELSE 0 END AS INTEGER) AS user_ok,
       u.may_download AS may_download,
       CAST(CASE WHEN i.id IS NOT NULL AND m.id IS NOT NULL THEN 1 ELSE 0 END AS INTEGER) AS file_ok,
       CAST(CASE WHEN u.all_libraries = 1
              OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = d.user_id AND a.library_id = i.library_id)
            THEN 1 ELSE 0 END AS INTEGER) AS access_ok
FROM downloads d
JOIN users u ON u.id = d.user_id
LEFT JOIN sessions s ON s.id = d.auth_session_id
LEFT JOIN items i ON i.id = d.item_id
LEFT JOIN media_files m ON m.id = d.media_file_id
WHERE d.id = sqlc.arg(id);

-- name: SetDownloadReady :execrows
-- The plan is final: the grant can be fetched.
UPDATE downloads SET plan = sqlc.arg(plan), state = 'ready', total_segments = sqlc.arg(total_segments),
                     estimated_bytes = sqlc.arg(estimated_bytes)
WHERE id = sqlc.arg(id) AND state = 'preparing';

-- name: FailDownload :execrows
UPDATE downloads SET state = 'failed', failure_code = sqlc.arg(failure_code), ended_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state IN ('preparing', 'ready');

-- name: RevokeDownload :one
UPDATE downloads SET state = 'revoked', revoked_reason = sqlc.arg(reason), ended_at = sqlc.arg(now)
WHERE id = sqlc.arg(id) AND state IN ('preparing', 'ready')
RETURNING id, user_id, device_id, plan;

-- name: RevokeAuthDownloads :many
-- The grants of a sign-in session that is about to end.
UPDATE downloads SET state = 'revoked', revoked_reason = 'signed_out', ended_at = sqlc.arg(now)
WHERE auth_session_id = sqlc.arg(auth_session_id) AND state IN ('preparing', 'ready')
RETURNING id, user_id, device_id, plan;

-- name: RevokeUserDownloads :many
-- Every live grant of a user (downloads turned off for them).
UPDATE downloads SET state = 'revoked', revoked_reason = sqlc.arg(reason), ended_at = sqlc.arg(now)
WHERE user_id = sqlc.arg(user_id) AND state IN ('preparing', 'ready')
RETURNING id, user_id, device_id, plan;

-- name: RevokeAllDownloads :many
-- Every live grant (downloads turned off for the server).
UPDATE downloads SET state = 'revoked', revoked_reason = sqlc.arg(reason), ended_at = sqlc.arg(now)
WHERE state IN ('preparing', 'ready')
RETURNING id, user_id, device_id, plan;

-- name: ExpireDownloads :many
-- Live grants past expires_at. Expiry is not announced.
UPDATE downloads SET state = 'expired', ended_at = sqlc.arg(now)
WHERE state IN ('preparing', 'ready') AND expires_at <= sqlc.arg(now)
RETURNING id, user_id, device_id, plan;

-- name: RevokeRemovedDownloads :many
-- Live grants whose item or media file a scan deleted.
UPDATE downloads SET state = 'revoked', revoked_reason = 'file_removed', ended_at = sqlc.arg(now)
WHERE state IN ('preparing', 'ready')
  AND (NOT EXISTS (SELECT 1 FROM items i WHERE i.id = downloads.item_id)
    OR NOT EXISTS (SELECT 1 FROM media_files m WHERE m.id = downloads.media_file_id))
RETURNING id, user_id, device_id, plan;

-- name: RevokeHiddenDownloads :many
-- Live grants whose user can no longer see the item's library.
UPDATE downloads SET state = 'revoked', revoked_reason = 'access_removed', ended_at = sqlc.arg(now)
WHERE state IN ('preparing', 'ready')
  AND EXISTS (SELECT 1 FROM items i JOIN users u ON u.id = downloads.user_id
              WHERE i.id = downloads.item_id AND u.all_libraries = 0
                AND NOT EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = u.id AND a.library_id = i.library_id))
RETURNING id, user_id, device_id, plan;

-- name: RevokeNotPermittedDownloads :many
-- Live grants of users who may no longer download.
UPDATE downloads SET state = 'revoked', revoked_reason = 'downloads_disabled', ended_at = sqlc.arg(now)
WHERE state IN ('preparing', 'ready')
  AND EXISTS (SELECT 1 FROM users u WHERE u.id = downloads.user_id AND u.may_download = 0)
RETURNING id, user_id, device_id, plan;

-- name: PurgeEndedDownloads :execrows
DELETE FROM downloads WHERE ended_at IS NOT NULL AND ended_at < sqlc.arg(ended_before);

-- name: ListLiveDownloadsAfter :many
-- Live grants by id after after_id, for the sweep's file checks.
SELECT id, media_file_id, file_size, file_mtime, state FROM downloads
WHERE state IN ('preparing', 'ready') AND id > sqlc.arg(after_id)
ORDER BY id
LIMIT sqlc.arg(lim);

-- name: MarkDownloadMasterServed :one
UPDATE downloads SET master_served = 1
WHERE id = sqlc.arg(id) AND state = 'ready'
RETURNING plan;

-- name: CountLiveDownloads :one
SELECT CAST(COUNT(*) AS INTEGER) AS live,
       CAST(COALESCE(SUM(CASE WHEN state = 'preparing' THEN 1 ELSE 0 END), 0) AS INTEGER) AS preparing
FROM downloads
WHERE state IN ('preparing', 'ready') AND expires_at > sqlc.arg(now);

-- name: MissingMediaFiles :many
-- Of the given media files, those a scan marked missing (not found on
-- disk, not yet removed).
SELECT id FROM media_files
WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids))) AND missing_since IS NOT NULL
ORDER BY id;
