-- name: GetRevision :one
SELECT revision FROM access_state WHERE id = 1;

-- name: BumpRevision :exec
UPDATE access_state SET revision = revision + 1 WHERE id = 1;

-- One statement, so the rows and the revision come from one snapshot: a
-- set is never stored under a revision newer than its rows. The first row
-- is the revision; the rest are what the user may see, unless disabled.
-- name: AccessRows :many
SELECT 'revision' AS src, '' AS library_id, '' AS resource_kind, '' AS resource_id, '' AS share_action,
       CAST(NULL AS INTEGER) AS expires_at, a.revision AS revision
FROM access_state a WHERE a.id = 1
UNION ALL
SELECT 'share', s.library_id, s.resource_kind, s.resource_id, s.action, s.expires_at, 0
FROM shares s JOIN users u ON u.id = sqlc.arg(user_id)
WHERE u.disabled = 0
  AND (s.grantee_id = sqlc.arg(user_id) OR s.grantee_id IS NULL)
  AND (s.expires_at IS NULL OR s.expires_at > CAST(sqlc.arg(now) AS INTEGER))
UNION ALL
SELECT 'owner', l.id, 'library', l.id, 'download', CAST(NULL AS INTEGER), 0
FROM libraries l JOIN users u ON u.id = l.owner_id
WHERE l.owner_id = sqlc.arg(user_id) AND u.disabled = 0;

-- name: GetLibrary :one
SELECT id, kind, owner_id FROM libraries WHERE id = ?;

-- name: GetUserDisabled :one
SELECT disabled FROM users WHERE id = ?;

-- name: InsertShare :exec
INSERT INTO shares (id, library_id, resource_kind, resource_id, grantee_id, action, expires_at,
                    revision, created_by, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?);

-- name: GetShare :one
SELECT s.id, s.library_id, s.resource_kind, s.resource_id, s.grantee_id, s.action, s.expires_at,
       s.revision, s.created_by, s.created_at, s.updated_at, l.owner_id
FROM shares s JOIN libraries l ON l.id = s.library_id
WHERE s.id = ?;

-- name: EditShare :execrows
UPDATE shares SET action = ?, expires_at = ?, revision = revision + 1, updated_at = ?
WHERE id = ? AND revision = ?;

-- name: DeleteShare :execrows
DELETE FROM shares WHERE id = ?;

-- name: SetLibraryOwner :execrows
UPDATE libraries SET owner_id = ?, updated_at = ? WHERE id = ?;

-- An owner needs no share on its own library.
-- name: DeleteGranteeShares :exec
DELETE FROM shares WHERE library_id = ? AND grantee_id = ?;

-- name: InsertAudit :exec
INSERT INTO audit (id, actor, operation, target, created) VALUES (?, ?, ?, ?, ?);

-- A dead share gives way to a new one for the same resource and grantee:
-- COALESCE matches shares_one's expression, so everyone ('') is one grantee.
-- name: DeleteExpiredShare :execrows
DELETE FROM shares
WHERE resource_kind = sqlc.arg(resource_kind) AND resource_id = sqlc.arg(resource_id)
  AND COALESCE(grantee_id, '') = CAST(sqlc.arg(grantee_id) AS TEXT)
  AND expires_at IS NOT NULL AND expires_at <= CAST(sqlc.arg(now) AS INTEGER);
