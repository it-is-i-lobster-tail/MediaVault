-- name: AuthenticateAccess :one
SELECT s.id, s.device_id, s.user_id, s.access_hash, s.access_expires_at, s.prev_access_until, s.sign_in_method,
       u.is_admin, u.all_libraries, u.disabled, d.last_seen_at,
       (SELECT revision FROM access_state WHERE id = 1) AS access_revision
FROM sessions s
JOIN users u ON u.id = s.user_id
JOIN devices d ON d.id = s.device_id
WHERE s.access_hash = sqlc.arg(hash) OR s.prev_access_hash = sqlc.arg(hash);

-- name: TouchDevice :exec
UPDATE devices SET last_seen_at = ? WHERE id = ? AND last_seen_at < ?;

-- name: GetSessionByRefresh :one
SELECT s.*, u.disabled FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.refresh_hash = ?;

-- name: GetSessionByPrevRefresh :one
SELECT id, device_id FROM sessions WHERE prev_refresh_hash = ?;

-- name: RotateSession :execrows
UPDATE sessions
SET prev_access_hash = access_hash, prev_access_until = sqlc.arg(prev_access_until),
    access_hash = sqlc.arg(access_hash), access_expires_at = sqlc.arg(access_expires_at),
    refresh_hash = sqlc.arg(refresh_hash), refresh_expires_at = sqlc.arg(refresh_expires_at),
    prev_refresh_hash = refresh_hash, rotated_at = sqlc.arg(rotated_at)
WHERE id = sqlc.arg(id) AND refresh_hash = sqlc.arg(old_refresh_hash);

-- name: InsertSession :exec
INSERT INTO sessions (id, device_id, user_id, access_hash, access_expires_at,
                      refresh_hash, refresh_expires_at, prev_refresh_hash, created_at, rotated_at, sign_in_method)
VALUES (?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, ?);

-- name: DeleteSession :execrows
DELETE FROM sessions WHERE id = ?;

-- name: GetSessionByDevice :one
SELECT id FROM sessions WHERE device_id = ?;

-- name: ListUserSessions :many
SELECT id, device_id FROM sessions WHERE user_id = ?;

-- name: DeleteUserSessions :exec
DELETE FROM sessions WHERE user_id = ?;

-- name: GetDevice :one
SELECT * FROM devices WHERE id = ?;

-- name: InsertDevice :exec
INSERT INTO devices (id, user_id, name, platform, app_version, created_at, last_seen_at, last_ip)
VALUES (?, ?, ?, ?, ?, ?, ?, ?);

-- name: UpdateDeviceSignIn :exec
UPDATE devices SET name = ?, platform = ?, app_version = ?, last_seen_at = ?, last_ip = ? WHERE id = ?;

-- name: UpdateDeviceSeen :exec
UPDATE devices SET last_seen_at = ?, last_ip = ? WHERE id = ?;

-- name: ListDevices :many
SELECT d.*, CASE WHEN EXISTS (SELECT 1 FROM sessions s WHERE s.device_id = d.id) THEN 1 ELSE 0 END AS has_session,
       CAST(COALESCE((SELECT s.sign_in_method FROM sessions s WHERE s.device_id = d.id), '') AS TEXT) AS sign_in_method
FROM devices d WHERE d.user_id = ? ORDER BY d.last_seen_at DESC, d.id;

-- name: DeleteDevice :exec
DELETE FROM devices WHERE id = ?;

-- name: PurgeExpiredSessions :exec
DELETE FROM sessions WHERE refresh_expires_at <= ?;

-- name: SessionActive :one
SELECT COUNT(*) FROM sessions s JOIN users u ON u.id = s.user_id
WHERE s.id = sqlc.arg(id) AND s.refresh_expires_at > sqlc.arg(now) AND u.disabled = 0;

-- name: ListExpiredSessions :many
SELECT id FROM sessions WHERE refresh_expires_at <= ?;
