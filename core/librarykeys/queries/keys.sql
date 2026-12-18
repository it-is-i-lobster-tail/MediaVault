-- name: CountKeys :one
SELECT COUNT(*) FROM library_keys WHERE library_id = ?;

-- name: InsertKey :exec
INSERT INTO library_keys (library_id, generation, wrapped_kek, root_key_id, created_at)
VALUES (?, ?, ?, ?, ?);

-- name: CurrentKey :one
SELECT generation, wrapped_kek FROM library_keys
WHERE library_id = ? ORDER BY generation DESC LIMIT 1;

-- name: GetKey :one
SELECT wrapped_kek, root_key_id FROM library_keys
WHERE library_id = ? AND generation = ?;

-- name: ListKeys :many
SELECT library_id, generation, wrapped_kek, root_key_id FROM library_keys
ORDER BY library_id, generation;

-- name: KeysNotUnderRoot :many
SELECT library_id, generation, wrapped_kek, root_key_id FROM library_keys
WHERE root_key_id <> ? ORDER BY library_id, generation LIMIT ?;

-- name: RewrapKey :exec
UPDATE library_keys SET wrapped_kek = ?, root_key_id = ?
WHERE library_id = ? AND generation = ? AND root_key_id = ?;

-- name: CountKeysNotUnderRoot :many
SELECT root_key_id, COUNT(*) AS n FROM library_keys
WHERE root_key_id <> ? GROUP BY root_key_id ORDER BY root_key_id;
