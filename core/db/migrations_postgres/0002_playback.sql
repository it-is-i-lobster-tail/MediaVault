-- cuemarkd schema, phase 2, for Postgres: play sessions and the keyframe
-- cache. See migrations/0002_playback.sql for what each column means.

CREATE TABLE play_sessions (
    id                  TEXT COLLATE "C" PRIMARY KEY,
    user_id             TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    session_id          TEXT COLLATE "C" NOT NULL REFERENCES sessions(id) ON DELETE CASCADE DEFERRABLE,
    device_id           TEXT COLLATE "C" NOT NULL REFERENCES devices(id) ON DELETE CASCADE DEFERRABLE,
    item_id             TEXT COLLATE "C" NOT NULL,
    media_file_id       TEXT COLLATE "C" NOT NULL,
    mode                TEXT COLLATE "C" NOT NULL CHECK (mode IN ('direct', 'hls')),
    audio_stream        BIGINT,
    capabilities        TEXT COLLATE "C" NOT NULL,
    plan                TEXT COLLATE "C" NOT NULL,
    position_ms         BIGINT NOT NULL DEFAULT 0,
    state               TEXT COLLATE "C" NOT NULL CHECK (state IN ('playing', 'paused', 'stopped', 'ended')),
    played_counted      BIGINT NOT NULL DEFAULT 0,
    progress_written_at BIGINT,
    created_at          BIGINT NOT NULL,
    last_seen_at        BIGINT NOT NULL,
    last_api_at         BIGINT NOT NULL,
    master_served       BIGINT NOT NULL DEFAULT 0,
    ended_at            BIGINT
);
CREATE UNIQUE INDEX play_sessions_device_active ON play_sessions(device_id) WHERE ended_at IS NULL;
CREATE INDEX play_sessions_session ON play_sessions(session_id);
CREATE INDEX play_sessions_user_live ON play_sessions(user_id, created_at, id) WHERE ended_at IS NULL;
CREATE INDEX play_sessions_user ON play_sessions(user_id);
CREATE INDEX play_sessions_item ON play_sessions(item_id);
CREATE INDEX play_sessions_media_file ON play_sessions(media_file_id);
CREATE INDEX play_sessions_idle ON play_sessions(last_seen_at) WHERE ended_at IS NULL;
CREATE INDEX play_sessions_ended ON play_sessions(ended_at) WHERE ended_at IS NOT NULL;

CREATE TABLE media_keyframes (
    media_file_id TEXT COLLATE "C" NOT NULL REFERENCES media_files(id) ON DELETE CASCADE DEFERRABLE,
    stream        BIGINT NOT NULL,
    size          BIGINT NOT NULL,
    mtime         BIGINT NOT NULL,
    times         BYTEA NOT NULL,
    duration_ms   BIGINT NOT NULL,
    created_at    BIGINT NOT NULL,
    PRIMARY KEY (media_file_id, stream)
);
