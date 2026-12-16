-- name: GetUserByEmail :one
SELECT * FROM users WHERE email = ?;

-- name: CountUserOIDCLinks :one
SELECT COUNT(*) FROM oidc_links WHERE user_id = ?;

-- ---------------------------------------------------------------- email codes

-- name: InsertEmailCode :exec
INSERT INTO email_codes (request_hash, email, code_hmac, attempts, dead, created_at, expires_at)
VALUES (?, ?, ?, 0, 0, ?, ?);

-- name: GetEmailCode :one
SELECT * FROM email_codes WHERE request_hash = ?;

-- name: BumpEmailCodeAttempts :exec
UPDATE email_codes SET attempts = attempts + 1 WHERE request_hash = ? AND dead = 0;

-- A dead row stays as a tombstone for the ceilings' counts.
-- name: KillEmailCode :exec
UPDATE email_codes SET dead = 1, code_hmac = x'' WHERE request_hash = ?;

-- name: CountLiveEmailCodesFor :one
SELECT COUNT(*) FROM email_codes WHERE email = ? AND dead = 0 AND expires_at > ?;

-- name: CountLiveEmailCodes :one
SELECT COUNT(*) FROM email_codes WHERE dead = 0 AND expires_at > ?;

-- Rows (dead, expired and live alike) made for an address since a time.
-- name: CountEmailCodesSince :one
SELECT COUNT(*) FROM email_codes WHERE email = ? AND created_at > ?;

-- name: CountAllEmailCodesSince :one
SELECT COUNT(*) FROM email_codes WHERE created_at > ?;

-- name: PurgeOldEmailCodes :exec
DELETE FROM email_codes WHERE created_at <= ?;

-- ---------------------------------------------------------------- passkeys

-- name: InsertPasskey :exec
INSERT INTO passkeys (id, user_id, credential_id, public_key, name, aaguid, sign_count, transports,
                      attestation_format, user_verified, backup_eligible, backup_state, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: ListUserPasskeys :many
SELECT * FROM passkeys WHERE user_id = ? ORDER BY created_at, id;

-- name: CountUserPasskeys :one
SELECT COUNT(*) FROM passkeys WHERE user_id = ?;

-- name: GetPasskeyByCredentialID :one
SELECT * FROM passkeys WHERE credential_id = ?;

-- name: GetPasskey :one
SELECT * FROM passkeys WHERE id = ?;

-- name: RenamePasskey :execrows
UPDATE passkeys SET name = ? WHERE id = ? AND user_id = ?;

-- name: DeletePasskey :execrows
DELETE FROM passkeys WHERE id = ? AND user_id = ?;

-- The counter is compared with the value the sign-in was verified against,
-- so two sign-ins racing with one counter value cannot both pass.
-- name: UsePasskey :execrows
UPDATE passkeys
SET sign_count = sqlc.arg(sign_count), user_verified = sqlc.arg(user_verified),
    backup_state = sqlc.arg(backup_state), last_used_at = sqlc.arg(last_used_at)
WHERE id = sqlc.arg(id) AND sign_count = sqlc.arg(old_sign_count);

-- name: InsertCeremony :exec
INSERT INTO passkey_ceremonies (id, kind, user_id, state, requester, created_at, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?);

-- name: TakeCeremony :one
DELETE FROM passkey_ceremonies WHERE id = ? RETURNING *;

-- name: CountLiveCeremonies :one
SELECT COUNT(*) FROM passkey_ceremonies WHERE kind = ? AND expires_at > ?;

-- name: CountLiveCeremoniesFrom :one
SELECT COUNT(*) FROM passkey_ceremonies WHERE requester = ? AND expires_at > ?;

-- name: CountLiveCeremoniesOf :one
SELECT COUNT(*) FROM passkey_ceremonies WHERE user_id = ? AND expires_at > ?;

-- name: PurgeExpiredCeremonies :exec
DELETE FROM passkey_ceremonies WHERE expires_at <= ?;

-- ---------------------------------------------------------------- pairing

-- name: InsertPairing :exec
INSERT INTO pairings (id, device_code_hash, user_code_hmac, device_name, device_platform, app_version,
                      requested_ip, requester, state, user_id, created_at, expires_at, last_poll_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'pending', NULL, ?, ?, 0);

-- name: GetPairingByDeviceCode :one
SELECT * FROM pairings WHERE device_code_hash = ?;

-- name: GetPairingByUserCode :one
SELECT * FROM pairings WHERE user_code_hmac = ?;

-- name: TouchPairingPoll :exec
UPDATE pairings SET last_poll_at = ? WHERE id = ?;

-- name: DecidePairing :execrows
UPDATE pairings SET state = sqlc.arg(state), user_id = sqlc.arg(user_id)
WHERE id = sqlc.arg(id) AND state = 'pending' AND expires_at > sqlc.arg(now);

-- name: DeletePairing :execrows
DELETE FROM pairings WHERE id = ?;

-- name: CountLivePairings :one
SELECT COUNT(*) FROM pairings WHERE expires_at > ?;

-- name: CountLivePairingsFrom :one
SELECT COUNT(*) FROM pairings WHERE requester = ? AND expires_at > ?;

-- name: PurgeExpiredPairings :exec
DELETE FROM pairings WHERE expires_at <= ?;
