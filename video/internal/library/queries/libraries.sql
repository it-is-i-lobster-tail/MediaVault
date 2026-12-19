-- name: ListVisibleLibraries :many
SELECT l.id, l.name, l.kind, l.created_at, l.updated_at, l.owner_id, u.display_name AS owner_name
FROM libraries l JOIN users u ON u.id = l.owner_id
WHERE l.kind IN ('movies','shows','youtube') AND (CAST(sqlc.arg(system) AS INTEGER) = 1 OR l.id IN (SELECT value FROM json_each(sqlc.arg(libs))))
ORDER BY l.name, l.id;

-- name: GetLibraryWithOwner :one
SELECT l.id, l.name, l.kind, l.created_at, l.updated_at, l.owner_id, u.display_name AS owner_name
FROM libraries l JOIN users u ON u.id = l.owner_id
WHERE l.kind IN ('movies','shows','youtube') AND l.id = sqlc.arg(id);

-- name: GetLibraryByID :one
SELECT id, name, kind, created_at, updated_at FROM libraries WHERE kind IN ('movies','shows','youtube') AND id = ?;

-- name: ListFoldersByLibraries :many
SELECT id, library_id, root, path FROM library_folders
WHERE library_id IN (SELECT value FROM json_each(sqlc.arg(library_ids)))
ORDER BY library_id, root, path;

-- name: CountItemsByLibraries :many
SELECT library_id, kind, COUNT(*) AS n FROM items
WHERE library_id IN (SELECT value FROM json_each(sqlc.arg(library_ids)))
GROUP BY library_id, kind;

-- name: ListOtherFolders :many
SELECT id, library_id, root, path FROM library_folders WHERE library_id <> sqlc.arg(library_id);

-- name: ListFolders :many
SELECT id, library_id, root, path FROM library_folders WHERE library_id = ? ORDER BY root, path;

-- name: DeleteLibrary :execrows
DELETE FROM libraries WHERE kind IN ('movies','shows','youtube') AND id = ?;

-- name: InsertFolder :exec
INSERT INTO library_folders (id, library_id, root, path) VALUES (?, ?, ?, ?);

-- name: DeleteFolder :exec
DELETE FROM library_folders WHERE id = ?;

-- name: CountLibraries :one
SELECT COUNT(*) FROM libraries;

-- name: CountItemsByKind :many
SELECT kind, COUNT(*) AS n FROM items GROUP BY kind;

-- name: CountFiles :one
SELECT COUNT(*) AS files, COUNT(missing_since) AS missing FROM media_files;

-- name: ListLibraryArtworkIDs :many
SELECT a.id FROM artwork a JOIN items i ON i.id = a.item_id WHERE i.library_id = ?;
