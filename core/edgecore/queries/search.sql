-- The libraries named by id or of the given kinds: a search pass keeps
-- those of its service, and the search link picks the ones an edge
-- indexes (a native one only when a placement names it).
-- name: ListLibrariesOf :many
SELECT id, kind, source_mode FROM libraries
WHERE id IN (SELECT value FROM json_each(sqlc.arg(ids)))
    OR kind IN (SELECT value FROM json_each(sqlc.arg(kinds)))
ORDER BY id;

-- Every index's changes after a position, up to the core's own: the
-- other indexes' rows show which numbers are taken, so a missing one is
-- a transaction that may still commit.
-- name: SearchChangesAfter :many
SELECT seq, index_name, kind, ref_id, at FROM search_changes
WHERE seq > @after AND seq <= @upto
ORDER BY seq LIMIT @lim;

-- The oldest change kept: one after a position was pruned when it is
-- more than one past it.
-- name: FirstSearchChange :one
SELECT CAST(coalesce(min(seq), 0) AS INTEGER) FROM search_changes;
