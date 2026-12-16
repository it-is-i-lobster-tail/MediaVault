-- name: UpsertSetupCode :exec
INSERT INTO setup_codes (id, code_hash, expires_at, attempts) VALUES (1, ?, ?, 0)
ON CONFLICT (id) DO UPDATE SET code_hash = excluded.code_hash, expires_at = excluded.expires_at, attempts = 0;

-- name: GetSetupCode :one
SELECT code_hash, expires_at, attempts FROM setup_codes WHERE id = 1;

-- name: BumpSetupAttempts :exec
UPDATE setup_codes SET attempts = attempts + 1 WHERE id = 1;

-- name: DeleteSetupCode :exec
DELETE FROM setup_codes WHERE id = 1;
