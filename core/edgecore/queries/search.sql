-- The libraries named by id or of the given kinds: a search pass keeps
-- those of its service.
-- name: ListLibrariesOf :many
SELECT id, kind, source_mode FROM libraries
WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids)))
    OR kind IN (SELECT value FROM json_each(sqlc.arg(kinds)))
ORDER BY id;
