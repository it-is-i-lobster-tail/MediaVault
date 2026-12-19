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

-- name: UpsertHold :execrows
INSERT INTO blob_holds (blob_id, holder, until)
SELECT id, CAST(sqlc.arg(holder) AS TEXT), CAST(sqlc.arg(until) AS INTEGER) FROM blobs
WHERE id = sqlc.arg(blob_id) AND state = 'committed'
ON CONFLICT (blob_id, holder) DO UPDATE SET until = excluded.until;

-- name: DeleteHold :exec
DELETE FROM blob_holds WHERE blob_id = ? AND holder = ?;

-- name: CountHolds :one
SELECT COUNT(*) FROM blob_holds WHERE blob_id = ? AND until > ?;

-- name: RetireLibrary :execrows
UPDATE blobs SET state = 'retired', expires_at = ?
WHERE library_id = ? AND state <> 'retired';

-- name: LibraryExists :one
SELECT COUNT(*) FROM libraries WHERE id = ?;

-- name: RetireExpiredStaging :execrows
UPDATE blobs SET state = 'retired'
WHERE state = 'staging' AND expires_at <= CAST(sqlc.arg(now) AS INTEGER);

-- name: ExpiredRetired :many
SELECT id, CAST(expires_at AS INTEGER) AS expires_at FROM blobs
WHERE state = 'retired' AND expires_at <= CAST(sqlc.arg(now) AS INTEGER)
    AND (expires_at > CAST(sqlc.arg(after_at) AS INTEGER)
        OR (expires_at = CAST(sqlc.arg(after_at) AS INTEGER) AND id > CAST(sqlc.arg(after_id) AS TEXT)))
ORDER BY expires_at, id
LIMIT CAST(sqlc.arg(lim) AS INTEGER);

-- name: DeleteRetired :execrows
DELETE FROM blobs
WHERE id = sqlc.arg(id) AND state = 'retired' AND expires_at <= CAST(sqlc.arg(now) AS INTEGER);

-- name: KnownBlobs :many
SELECT id FROM blobs WHERE id IN (SELECT value FROM json_each(CAST(sqlc.arg(ids) AS TEXT)));

-- name: KnownLibraries :many
SELECT id FROM libraries WHERE id IN (SELECT value FROM json_each(CAST(sqlc.arg(ids) AS TEXT)));
