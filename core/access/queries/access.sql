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
SELECT id, kind, owner_id, name FROM libraries WHERE id = ?;

-- name: GetUserDisabled :one
SELECT disabled FROM users WHERE id = ?;

-- name: InsertShare :exec
INSERT INTO shares (id, library_id, resource_kind, resource_id, grantee_id, action, expires_at,
                    revision, created_by, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, 1, ?, ?, ?);

-- name: GetShare :one
SELECT s.id, s.library_id, s.resource_kind, s.resource_id, s.grantee_id, s.action, s.expires_at,
       s.revision, s.created_by, s.created_at, s.updated_at, l.owner_id,
       COALESCE(g.display_name, '') AS grantee_name
FROM shares s JOIN libraries l ON l.id = s.library_id
LEFT JOIN users g ON g.id = s.grantee_id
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

-- name: GetLibraryInfo :one
SELECT l.id, l.name, l.kind, l.source_mode, l.owner_id, COALESCE(u.display_name, '') AS owner_name,
       l.created_at, l.updated_at
FROM libraries l LEFT JOIN users u ON u.id = l.owner_id
WHERE l.id = ?;

-- name: ListLibraryInfo :many
SELECT l.id, l.name, l.kind, l.source_mode, l.owner_id, COALESCE(u.display_name, '') AS owner_name,
       l.created_at, l.updated_at
FROM libraries l LEFT JOIN users u ON u.id = l.owner_id
ORDER BY l.name, l.id;

-- name: GetActor :one
SELECT disabled, is_admin, may_create_libraries FROM users WHERE id = ?;

-- name: InsertLibrary :exec
INSERT INTO libraries (id, name, kind, created_at, updated_at, owner_id, source_mode)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: RenameLibrary :execrows
UPDATE libraries SET name = ?, updated_at = ? WHERE id = ?;

-- name: RemoveLibrary :execrows
DELETE FROM libraries WHERE id = ?;

-- name: ListAllShares :many
SELECT s.id, s.library_id, s.resource_kind, s.resource_id, s.grantee_id, s.action, s.expires_at,
       s.revision, s.created_by, s.created_at, s.updated_at, l.owner_id,
       COALESCE(g.display_name, '') AS grantee_name
FROM shares s JOIN libraries l ON l.id = s.library_id
LEFT JOIN users g ON g.id = s.grantee_id
ORDER BY s.created_at, s.id;

-- name: ListOwnedShares :many
SELECT s.id, s.library_id, s.resource_kind, s.resource_id, s.grantee_id, s.action, s.expires_at,
       s.revision, s.created_by, s.created_at, s.updated_at, l.owner_id,
       COALESCE(g.display_name, '') AS grantee_name
FROM shares s JOIN libraries l ON l.id = s.library_id
LEFT JOIN users g ON g.id = s.grantee_id
WHERE l.owner_id = ?
ORDER BY s.created_at, s.id;

-- Live shares to the user or to everyone, on libraries the user does not own.
-- name: ListSharedWith :many
SELECT s.id, s.library_id, s.resource_kind, s.resource_id, s.action, s.expires_at, s.created_at,
       l.name AS library_name, l.kind AS library_kind, l.owner_id, COALESCE(u.display_name, '') AS owner_name
FROM shares s
JOIN libraries l ON l.id = s.library_id
LEFT JOIN users u ON u.id = l.owner_id
WHERE (s.grantee_id = sqlc.arg(user_id) OR s.grantee_id IS NULL)
  AND (s.expires_at IS NULL OR s.expires_at > CAST(sqlc.arg(now) AS INTEGER))
  AND (l.owner_id IS NULL OR l.owner_id <> sqlc.arg(user_id))
ORDER BY s.created_at DESC, s.id DESC;

-- name: CountOwned :one
SELECT COUNT(*) FROM libraries WHERE owner_id = ?;

-- name: ListEnabledUsers :many
SELECT id, display_name FROM users WHERE disabled = 0 AND id <> ? ORDER BY display_name, id;
