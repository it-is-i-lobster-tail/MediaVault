-- name: InsertStaging :exec
INSERT INTO blobs (id, library_id, kind, state, plain_size, cipher_size,
    kek_generation, wrapped_dek, created_at, expires_at)
VALUES (?, ?, ?, 'staging', ?, ?, ?, ?, ?, ?);

-- name: RenewStaging :execrows
UPDATE blobs SET expires_at = ? WHERE id = ? AND state = 'staging';

-- name: SetSums :execrows
UPDATE blobs SET plain_sha384 = ?, cipher_sha384 = ?
WHERE id = ? AND state = 'staging' AND plain_sha384 IS NULL;

-- name: Commit :execrows
UPDATE blobs SET state = 'committed', expires_at = NULL
WHERE id = ? AND library_id = ? AND state = 'staging' AND cipher_sha384 IS NOT NULL;

-- name: Retire :execrows
UPDATE blobs SET state = 'retired', expires_at = ?
WHERE id = ? AND state <> 'retired';

-- name: SetDamaged :execrows
UPDATE blobs SET damaged_at = COALESCE(damaged_at, ?) WHERE id = ?;

-- name: GetBlob :one
SELECT id, library_id, kind, state, plain_size, plain_sha384, cipher_size,
    cipher_sha384, kek_generation, wrapped_dek, created_at, expires_at, damaged_at
FROM blobs WHERE id = ?;

-- name: UpsertHold :exec
INSERT INTO blob_holds (blob_id, holder, until) VALUES (?, ?, ?)
ON CONFLICT (blob_id, holder) DO UPDATE SET until = excluded.until;

-- name: DeleteHold :exec
DELETE FROM blob_holds WHERE blob_id = ? AND holder = ?;

-- name: CountHolds :one
SELECT COUNT(*) FROM blob_holds WHERE blob_id = ? AND until > ?;

-- One library's committed, sound blobs of the chosen kinds, in id order.
-- blobs_library (library_id, state, id) serves the range and the order on
-- both databases, so paging a library is linear in what it lists. The
-- kinds are flags, not a list: Postgres turns a list subquery into a hash
-- join and sorts, where plain filters keep the index walk.
-- name: ListSound :many
SELECT id, kind, cipher_size, cipher_sha384 FROM blobs
WHERE library_id = sqlc.arg(library_id) AND state = 'committed' AND id > sqlc.arg(after)
  AND damaged_at IS NULL
  AND ((CAST(sqlc.arg(originals) AS INTEGER) = 1 AND kind IN ('original', 'podcast'))
    OR (CAST(sqlc.arg(derived) AS INTEGER) = 1 AND kind IN ('rendition', 'subtitle'))
    OR (CAST(sqlc.arg(artwork) AS INTEGER) = 1 AND kind = 'artwork'))
ORDER BY id
LIMIT sqlc.arg(lim);

-- The vault libraries named or of the given kinds. Native libraries are
-- left out: their blobs are publications, and which of them may leave
-- the core is not known here (hybrid H10.1).
-- name: ListVaultLibraries :many
SELECT id, kind FROM libraries
WHERE source_mode = 'vault' AND (id IN (SELECT value FROM json_each(sqlc.arg(ids)))
    OR kind IN (SELECT value FROM json_each(sqlc.arg(kinds))))
ORDER BY id;
