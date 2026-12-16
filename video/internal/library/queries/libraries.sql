-- name: ListVisibleLibraries :many
SELECT l.id, l.name, l.kind, l.created_at, l.updated_at FROM libraries l
WHERE (CAST(sqlc.arg(all_libraries) AS INTEGER) = 1
    OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = sqlc.arg(user_id) AND a.library_id = l.id))
ORDER BY l.name, l.id;

-- name: GetVisibleLibrary :one
SELECT l.id, l.name, l.kind, l.created_at, l.updated_at FROM libraries l
WHERE l.id = sqlc.arg(id)
  AND (CAST(sqlc.arg(all_libraries) AS INTEGER) = 1
    OR EXISTS (SELECT 1 FROM user_library_access a WHERE a.user_id = sqlc.arg(user_id) AND a.library_id = l.id));

-- name: GetLibraryByID :one
SELECT id, name, kind, created_at, updated_at FROM libraries WHERE id = ?;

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

-- name: InsertLibrary :exec
INSERT INTO libraries (id, name, kind, created_at, updated_at) VALUES (?, ?, ?, ?, ?);

-- name: UpdateLibrary :execrows
UPDATE libraries SET name = ?, updated_at = ? WHERE id = ?;

-- name: DeleteLibrary :execrows
DELETE FROM libraries WHERE id = ?;

-- name: LibraryNameTaken :one
SELECT COUNT(*) FROM libraries WHERE name = sqlc.arg(name) AND id <> sqlc.arg(id);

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
