-- name: InsertFlow :exec
INSERT INTO oidc_flows (state_hash, nonce, idp_verifier, client_redirect, client_state, client_challenge,
                        device_name, device_platform, app_version, device_id, expires_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: TakeFlowByState :one
DELETE FROM oidc_flows WHERE state_hash = ? AND login_code_hash IS NULL RETURNING *;

-- name: InsertLoginCode :exec
INSERT INTO oidc_flows (state_hash, nonce, idp_verifier, client_redirect, client_state, client_challenge,
                        device_name, device_platform, app_version, device_id, login_code_hash, user_id, expires_at)
VALUES (?, '', '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?);

-- name: TakeFlowByLoginCode :one
DELETE FROM oidc_flows WHERE login_code_hash = ? RETURNING *;

-- name: PurgeExpiredFlows :exec
DELETE FROM oidc_flows WHERE expires_at <= ?;
