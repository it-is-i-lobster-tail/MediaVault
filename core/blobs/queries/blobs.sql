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
