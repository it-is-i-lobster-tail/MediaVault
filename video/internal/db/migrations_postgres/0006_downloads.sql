-- Download grants and offline progress times, for Postgres; see
-- migrations/0006_downloads.sql for what each column means.

CREATE TABLE downloads (
    id              TEXT COLLATE "C" PRIMARY KEY,
    user_id         TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    device_id       TEXT COLLATE "C" NOT NULL REFERENCES devices(id) ON DELETE CASCADE DEFERRABLE,
    auth_session_id TEXT COLLATE "C" REFERENCES sessions(id) ON DELETE SET NULL DEFERRABLE,
    item_id         TEXT COLLATE "C" NOT NULL,
    media_file_id   TEXT COLLATE "C" NOT NULL,
    file_size       BIGINT NOT NULL,
    file_mtime      BIGINT NOT NULL,
    level           TEXT COLLATE "C" NOT NULL CHECK (level IN ('highest', 'high', 'medium', 'low')),
    audio_mode      TEXT COLLATE "C" NOT NULL CHECK (audio_mode IN ('lossless', 'surround', 'stereo')),
    dynamic_range   TEXT COLLATE "C" NOT NULL CHECK (dynamic_range IN ('source', 'sdr')),
    capabilities    TEXT COLLATE "C" NOT NULL,
    plan            TEXT COLLATE "C" NOT NULL,
    state           TEXT COLLATE "C" NOT NULL CHECK (state IN ('preparing', 'ready', 'failed', 'expired', 'revoked')),
    failure_code    TEXT COLLATE "C" CHECK (failure_code IN ('source_unsupported', 'encode_failed')),
    revoked_reason  TEXT COLLATE "C" CHECK (revoked_reason IN ('signed_out', 'access_removed', 'file_changed', 'file_removed', 'downloads_disabled')),
    total_segments  BIGINT,
    estimated_bytes BIGINT NOT NULL,
    master_served   BIGINT NOT NULL DEFAULT 0,
    created_at      BIGINT NOT NULL,
    expires_at      BIGINT NOT NULL,
    ended_at        BIGINT
);
CREATE INDEX downloads_device ON downloads(device_id, created_at, id);
CREATE INDEX downloads_state ON downloads(state, expires_at);
CREATE INDEX downloads_auth_session ON downloads(auth_session_id);
CREATE INDEX downloads_user ON downloads(user_id);
CREATE INDEX downloads_ended ON downloads(ended_at) WHERE ended_at IS NOT NULL;

ALTER TABLE users ADD COLUMN may_download BIGINT NOT NULL DEFAULT 1;

ALTER TABLE user_data ADD COLUMN progress_at BIGINT;
UPDATE user_data SET progress_at = last_played_at;
