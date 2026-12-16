-- cuemarkd schema: download grants and offline progress times.

-- A download grant: one device may fetch one media file as fMP4 HLS through
-- signed URLs (/api/v1/dl/{id}/{token}/...) until expires_at. It is not a
-- play session and never ends one.
--
-- A grant lives in state 'preparing' (the keyframe index is being built
-- and the plan checked against the worker) or 'ready', and ends once:
-- 'failed' (failure_code), 'expired' (expires_at passed; the sweep writes
-- it), or 'revoked' (revoked_reason). Ended rows keep their plan but no
-- longer resolve, and are deleted 7 days after ended_at, so a device that
-- was away learns what became of its grants. Deleting a grant deletes the
-- row at once.
--
-- auth_session_id is the sign-in session that created the grant. When it
-- ends, auth's hook revokes the live grants ('signed_out') in the same
-- transaction; the reference then goes NULL instead of deleting the row.
-- Revoking the device deletes its grants (device_id cascades).
--
-- item_id and media_file_id are deliberately not foreign keys, as for play
-- sessions: a scan that deletes the item or file must leave the row for
-- the sweep to revoke ('file_removed'). The resolve joins both tables, so
-- the URLs stop at once.
--
-- file_size and file_mtime are the media file as it was on disk when the
-- grant was made; a signed request or the sweep that finds it different
-- revokes the grant ('file_changed'), since the stored plan's cut points
-- no longer match the file.
CREATE TABLE downloads (
    id              TEXT PRIMARY KEY,
    user_id         TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    device_id       TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    auth_session_id TEXT REFERENCES sessions(id) ON DELETE SET NULL,
    item_id         TEXT NOT NULL,
    media_file_id   TEXT NOT NULL,
    file_size       INTEGER NOT NULL,
    file_mtime      INTEGER NOT NULL,
    level           TEXT NOT NULL CHECK (level IN ('highest', 'high', 'medium', 'low')),
    audio_mode      TEXT NOT NULL CHECK (audio_mode IN ('lossless', 'surround', 'stereo')),
    dynamic_range   TEXT NOT NULL CHECK (dynamic_range IN ('source', 'sdr')),
    capabilities    TEXT NOT NULL,         -- JSON playback.Capabilities as requested
    -- JSON playback.Plan: renditions, worker job ids, and, once ready, the
    -- segment cut points, which stay the same for the grant's whole life
    -- (the downloader resumes by re-requesting the same URIs).
    plan            TEXT NOT NULL,
    state           TEXT NOT NULL CHECK (state IN ('preparing', 'ready', 'failed', 'expired', 'revoked')),
    failure_code    TEXT CHECK (failure_code IN ('source_unsupported', 'encode_failed')),
    revoked_reason  TEXT CHECK (revoked_reason IN ('signed_out', 'access_removed', 'file_changed', 'file_removed', 'downloads_disabled')),
    total_segments  INTEGER,               -- NULL while preparing
    estimated_bytes INTEGER NOT NULL,
    -- 1 once the multivariant playlist has been served.
    master_served   INTEGER NOT NULL DEFAULT 0,
    created_at      INTEGER NOT NULL,
    expires_at      INTEGER NOT NULL,
    ended_at        INTEGER
) STRICT;
CREATE INDEX downloads_device ON downloads(device_id, created_at, id);
CREATE INDEX downloads_state ON downloads(state, expires_at);
CREATE INDEX downloads_auth_session ON downloads(auth_session_id);
CREATE INDEX downloads_user ON downloads(user_id);
CREATE INDEX downloads_ended ON downloads(ended_at) WHERE ended_at IS NOT NULL;

-- The user may create download grants.
ALTER TABLE users ADD COLUMN may_download INTEGER NOT NULL DEFAULT 1;

-- The effective time (unix ms) of the last applied played-state change of
-- the item (progress, played, unplayed): a change sent later with an
-- older `at` (made offline) is not applied. NULL: any change applies.
-- last_played_at is the best record of the past.
ALTER TABLE user_data ADD COLUMN progress_at INTEGER;
UPDATE user_data SET progress_at = last_played_at;
