-- name: GetUser :one
SELECT * FROM users WHERE id = ?;

-- name: InsertUser :exec
INSERT INTO users (id, display_name, email, is_admin, all_libraries, may_download, disabled, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, 0, ?, ?);

-- name: UpdateUser :exec
UPDATE users
SET display_name = ?, email = ?, is_admin = ?, all_libraries = ?, may_download = ?, disabled = ?, updated_at = ?
WHERE id = ?;

-- name: SetUserAdmin :exec
UPDATE users SET is_admin = ?, updated_at = ? WHERE id = ?;

-- name: DeleteUser :execrows
DELETE FROM users WHERE id = ?;

-- name: CountActiveAdmins :one
SELECT COUNT(*) FROM users WHERE is_admin = 1 AND disabled = 0;

-- name: EmailTaken :one
SELECT COUNT(*) FROM users WHERE email = ?;

-- name: ListUsersFirst :many
SELECT * FROM users ORDER BY display_name, id LIMIT ?;

-- name: ListUsersAfter :many
SELECT * FROM users
WHERE display_name > sqlc.arg(display_name) OR (display_name = sqlc.arg(display_name) AND id > sqlc.arg(id))
ORDER BY display_name, id LIMIT sqlc.arg(lim);

-- name: GetOIDCLink :one
SELECT user_id FROM oidc_links WHERE issuer = ? AND subject = ?;

-- name: InsertOIDCLink :exec
INSERT INTO oidc_links (issuer, subject, user_id, created_at) VALUES (?, ?, ?, ?);

-- name: DeleteLibraryAccess :exec
DELETE FROM user_library_access WHERE user_id = ?;

-- name: InsertLibraryAccess :exec
INSERT INTO user_library_access (user_id, library_id) VALUES (?, ?);

-- name: SetAllLibraries :exec
UPDATE users SET all_libraries = ?, updated_at = ? WHERE id = ?;

-- name: ListLibraryAccess :many
SELECT library_id FROM user_library_access WHERE user_id = ? ORDER BY library_id;

-- name: CountUsers :one
SELECT COUNT(*) FROM users;

-- name: ListUserOIDCLinks :many
SELECT issuer, subject FROM oidc_links WHERE user_id = ? ORDER BY issuer, subject;

-- name: ListUsersWithLibraryAccess :many
SELECT u.id FROM users u
WHERE u.disabled = 0
  AND (u.all_libraries = 1
    OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = u.id AND a.library_id = sqlc.arg(library_id)))
ORDER BY u.id;

-- name: CountOwnedLibraries :one
SELECT COUNT(*) FROM libraries WHERE owner_id = ?;
