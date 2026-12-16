-- cuemarkd schema, phase 2: play sessions and the keyframe cache.

-- One playback of one media file by one device. A row ends (ended_at set)
-- with state 'stopped' on an explicit stop, and with state 'ended' when the
-- device starts another play session, its auth session ends (sign-out,
-- device revoke, user disabled or deleted: auth asks playback to end the
-- rows before it deletes the auth session, whose deletion then deletes
-- them), when idle for 30 minutes, 24 hours after creation, or when a scan
-- deletes its item or media file. Ended rows that outlive their auth
-- session are kept for a day so a late progress report or stop is told the
-- session ended.
--
-- item_id and media_file_id are deliberately not foreign keys: a scan that
-- deletes the item or file must not delete the row with it, so that the
-- periodic sweep can end the session like any other (playback.stopped,
-- worker jobs deleted). Signed URLs stop resolving at once (the resolve
-- joins both tables).
CREATE TABLE play_sessions (
    id                  TEXT PRIMARY KEY,
    user_id             TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    session_id          TEXT NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
    device_id           TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,
    item_id             TEXT NOT NULL,
    media_file_id       TEXT NOT NULL,
    mode                TEXT NOT NULL CHECK (mode IN ('direct', 'hls')),
    audio_stream        INTEGER,               -- source stream index; NULL = no audio
    capabilities        TEXT NOT NULL,         -- JSON playback.Capabilities as requested
    plan                TEXT NOT NULL,         -- JSON playback.Plan (renditions, worker job ids, part)
    position_ms         INTEGER NOT NULL DEFAULT 0, -- in the media file, not the item
    state               TEXT NOT NULL CHECK (state IN ('playing', 'paused', 'stopped', 'ended')),
    -- 1 once this play session has counted a play (play_count + 1), so
    -- finishing twice in one session counts once.
    played_counted      INTEGER NOT NULL DEFAULT 0,
    -- Last time a progress report was written to user_data; reports are
    -- throttled to one write per 5 seconds unless the state changes.
    progress_written_at INTEGER,
    created_at          INTEGER NOT NULL,
    -- Last activity: an authenticated request about the session, or a media
    -- request. The session idles out 30 minutes after it.
    last_seen_at        INTEGER NOT NULL,
    -- Last authenticated request about the session (create, progress,
    -- get). Media requests move last_seen_at to at most 2 hours after it,
    -- so a player left fetching on its own cannot keep a session forever.
    last_api_at         INTEGER NOT NULL,
    -- 1 once the multivariant playlist has been served. Until then the
    -- plan may still change (an audio rendition the worker refuses to copy
    -- is switched to a converting mode); after it, the CODECS a player has
    -- read must stay true, so the plan is fixed.
    master_served       INTEGER NOT NULL DEFAULT 0,
    ended_at            INTEGER
) STRICT;
-- One active play session per device.
CREATE UNIQUE INDEX play_sessions_device_active ON play_sessions(device_id) WHERE ended_at IS NULL;
CREATE INDEX play_sessions_session ON play_sessions(session_id);
CREATE INDEX play_sessions_user_live ON play_sessions(user_id, created_at, id) WHERE ended_at IS NULL;
CREATE INDEX play_sessions_user ON play_sessions(user_id);
CREATE INDEX play_sessions_item ON play_sessions(item_id);
CREATE INDEX play_sessions_media_file ON play_sessions(media_file_id);
CREATE INDEX play_sessions_idle ON play_sessions(last_seen_at) WHERE ended_at IS NULL;
CREATE INDEX play_sessions_ended ON play_sessions(ended_at) WHERE ended_at IS NOT NULL;

-- Keyframe index of one video stream, as reported by the worker: built by
-- the scan after a successful probe, or on demand by playback for a file
-- that has none. Valid while the media file's size and mtime are the ones
-- recorded here. times is the list of keyframe times in milliseconds,
-- delta-encoded as unsigned varints.
CREATE TABLE media_keyframes (
    media_file_id TEXT NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    stream        INTEGER NOT NULL,
    size          INTEGER NOT NULL,
    mtime         INTEGER NOT NULL,
    times         BLOB NOT NULL,
    duration_ms   INTEGER NOT NULL,
    created_at    INTEGER NOT NULL,
    PRIMARY KEY (media_file_id, stream)
) STRICT, WITHOUT ROWID;
