-- name: CreateEdge :exec
INSERT INTO edges (id, name, object_url, state, code_hash, code_expires_at, policy, policy_revision, created_at)
VALUES (@id, @name, @object_url, 'pending', @code_hash, @code_expires_at, @policy, @policy_revision, @created_at);

-- name: CountLiveEdges :one
SELECT COUNT(id) FROM edges WHERE state <> 'revoked';

-- name: GetEdge :one
SELECT * FROM edges WHERE id = ?;

-- name: ListEdges :many
SELECT * FROM edges WHERE id > @after ORDER BY id LIMIT @lim;

-- name: UpdateEdge :execrows
UPDATE edges SET name = @name, object_url = @object_url WHERE id = @id;

-- The If-Match check is the WHERE clause, so two admins cannot both win.
-- name: UpdateEdgePolicy :execrows
UPDATE edges SET policy = @policy, policy_revision = @next_revision
WHERE id = @id AND policy_revision = @revision AND state <> 'revoked';

-- A new code gives the edge a new id, and with it a new ticket key, and
-- ends the current credential: the edge enrols again. No table references
-- edges.id; one that comes to must move in the same transaction.
-- name: SetEdgeEnrolmentCode :execrows
UPDATE edges SET id = @new_id, code_hash = @code_hash, code_expires_at = @code_expires_at,
    credential_hash = NULL, prev_credential_hash = NULL, state = 'pending'
WHERE id = @id AND state <> 'revoked';

-- name: GetEdgeByCode :one
SELECT * FROM edges WHERE code_hash = ? AND state = 'pending';

-- Consumes the code: the WHERE clause names it and its expiry.
-- name: EnrolEdge :execrows
UPDATE edges SET code_hash = NULL, code_expires_at = NULL, credential_hash = @credential_hash,
    state = 'active', enrolled_at = @now, last_seen_at = @now, version = @version
WHERE id = @id AND state = 'pending' AND code_hash = @code_hash AND code_expires_at > @now;

-- Matches the current credential or the previous one; the caller tells
-- them apart (the previous one revokes the edge).
-- name: GetEdgeByCredential :one
SELECT * FROM edges WHERE (credential_hash = @hash OR prev_credential_hash = @hash) AND state = 'active';

-- name: RotateEdgeCredential :execrows
UPDATE edges SET prev_credential_hash = credential_hash, credential_hash = @new_hash, last_seen_at = @now
WHERE id = @id AND state = 'active' AND credential_hash = @old_hash;

-- name: RevokeEdge :execrows
UPDATE edges SET state = 'revoked', code_hash = NULL, code_expires_at = NULL, credential_hash = NULL, prev_credential_hash = NULL
WHERE id = ?;

-- name: DeleteEdge :execrows
DELETE FROM edges WHERE id = ?;

-- name: StoreEdgeReport :execrows
UPDATE edges SET report = @report, reported_at = @now, last_seen_at = @now, applied_revision = @applied_revision, version = @version
WHERE id = @id AND state = 'active';
