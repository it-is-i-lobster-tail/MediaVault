-- The MediaVault schema.
-- Conventions: ids are random UUIDv4 TEXT; times are INTEGER unix milliseconds;
-- booleans are INTEGER 0/1; every table is STRICT.

-- ---------------------------------------------------------------- accounts

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    display_name  TEXT NOT NULL,
    email         TEXT,                       -- lower-cased; optional, never used to link OIDC
    is_admin      INTEGER NOT NULL DEFAULT 0,
    disabled      INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    may_create_libraries INTEGER NOT NULL DEFAULT 0 -- may create a library, of which it becomes the owner
) STRICT;
CREATE UNIQUE INDEX users_email ON users(email) WHERE email IS NOT NULL;

-- An OIDC identity. Linked by (issuer, subject) only.
CREATE TABLE oidc_links (
    issuer     TEXT NOT NULL,
    subject    TEXT NOT NULL,
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    created_at INTEGER NOT NULL,
    PRIMARY KEY (issuer, subject)
) STRICT;
CREATE INDEX oidc_links_user ON oidc_links(user_id);

-- A device is one install of a client. One live session per device.
CREATE TABLE devices (
    id           TEXT PRIMARY KEY,
    user_id      TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    name         TEXT NOT NULL,              -- "Brendon's iPhone"
    platform     TEXT NOT NULL,              -- ios | ipados | macos | tvos | cli | other
    app_version  TEXT NOT NULL DEFAULT '',
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    last_ip      TEXT NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX devices_user ON devices(user_id);

-- Tokens are 32 random bytes; only SHA-256 hashes are stored (BLOB, 32 bytes).
-- prev_refresh_hash keeps the last rotated-out refresh token: presenting it
-- again is reuse and revokes the session. prev_access_hash keeps the access
-- token a refresh replaced, accepted until prev_access_until (at most 10 s,
-- never past its own expiry) so requests already in flight still pass.
CREATE TABLE sessions (
    id                 TEXT PRIMARY KEY,
    device_id          TEXT NOT NULL UNIQUE REFERENCES devices(id) ON DELETE CASCADE,
    user_id            TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    access_hash        BLOB NOT NULL UNIQUE,
    access_expires_at  INTEGER NOT NULL,
    refresh_hash       BLOB NOT NULL UNIQUE,
    refresh_expires_at INTEGER NOT NULL,
    prev_refresh_hash  BLOB UNIQUE,
    prev_access_hash   BLOB UNIQUE,
    prev_access_until  INTEGER,
    created_at         INTEGER NOT NULL,
    rotated_at         INTEGER NOT NULL,
    sign_in_method     TEXT NOT NULL DEFAULT 'oidc' -- a session started by pairing may not approve another pairing
        CHECK (sign_in_method IN ('oidc', 'email', 'passkey', 'pairing'))
) STRICT;
CREATE INDEX sessions_user ON sessions(user_id);

-- A sign-in in flight through the OIDC broker. Row lives a few minutes.
-- state: sent to the IdP. login_code_hash: set after the IdP callback, the
-- one-time code handed to the client's redirect URI and redeemed with the
-- client's PKCE verifier.
CREATE TABLE oidc_flows (
    state_hash        BLOB PRIMARY KEY,
    nonce             TEXT NOT NULL,
    idp_verifier      TEXT NOT NULL,   -- MediaVault's PKCE verifier toward the IdP
    client_redirect   TEXT NOT NULL,   -- already validated against the exact list
    client_state      TEXT NOT NULL,
    client_challenge  TEXT NOT NULL,   -- S256 challenge from the client
    device_name       TEXT NOT NULL,
    device_platform   TEXT NOT NULL,
    app_version       TEXT NOT NULL DEFAULT '',
    -- The client's existing device id, if it has one: reused (and its session
    -- replaced) only when that device belongs to the user who signs in.
    device_id         TEXT NOT NULL DEFAULT '',
    login_code_hash   BLOB UNIQUE,
    user_id           TEXT REFERENCES users(id) ON DELETE CASCADE,
    expires_at        INTEGER NOT NULL
) STRICT;

-- One-time first-admin setup code. At most one row.
CREATE TABLE setup_codes (
    id         INTEGER PRIMARY KEY CHECK (id = 1),
    code_hash  BLOB NOT NULL,
    expires_at INTEGER NOT NULL,
    attempts   INTEGER NOT NULL DEFAULT 0
) STRICT;

-- ---------------------------------------------------------------- libraries

-- One table for the libraries of every product. Everything in a library
-- is its owner's; others see it only through a share. Every library has
-- an owner, and an owner is never deleted from under a library: ownership
-- moves first.
-- source_mode is fixed at create, since there is no conversion: vault
-- (imports become encrypted objects) or native (the owner's files are
-- read in place, behind a verified reader).
CREATE TABLE libraries (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL,
    kind       TEXT NOT NULL CHECK (kind IN ('movies', 'shows', 'youtube', 'music', 'audiobooks', 'podcasts')),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    owner_id   TEXT NOT NULL REFERENCES users(id) ON DELETE RESTRICT,
    source_mode TEXT NOT NULL DEFAULT 'vault' CHECK (source_mode IN ('vault', 'native')),
    -- Names are unique per owner, not per server: a server-wide rule would
    -- tell a user that someone else has a library of the name they chose.
    -- It also serves lookups by owner.
    UNIQUE (owner_id, name)
) STRICT;

-- Each library's KEK, only ever wrapped under a root key of the key file
-- (MEDIAVAULT_KEY_FILE): 60 bytes, the "MVWK v1" wrap. The same bytes are
-- in the object store as k/<library>/<generation>, so the bucket and the
-- key file are readable without the database.
CREATE TABLE library_keys (
    library_id  TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    generation  INTEGER NOT NULL CHECK (generation >= 1),
    wrapped_kek BLOB NOT NULL CHECK (length(wrapped_kek) = 60),
    root_key_id TEXT NOT NULL CHECK (length(root_key_id) = 32), -- hex
    created_at  INTEGER NOT NULL,
    PRIMARY KEY (library_id, generation)
) STRICT;

-- The blob catalog (core/blobs): one immutable row per encrypted object,
-- stored under b/<id[:2]>/<id>. A staging row exists before the first
-- byte goes to the store and expires unless committed; a retired one
-- waits out its grace for the sweep. wrapped_dek is the object's DEK in
-- the "MVWK v1" wrap under the library's KEK of kek_generation. Product
-- rows point at a blob with FOREIGN KEY (blob_id, library_id) REFERENCES
-- blobs(id, library_id), so a row cannot point into another library.
-- library_id is not a foreign key: deleting a library retires its blobs
-- (blobs.RetireLibrary), and a retired row outlives the library until
-- the sweep has removed its object.
CREATE TABLE blobs (
    id             TEXT PRIMARY KEY,
    library_id     TEXT NOT NULL,
    kind           TEXT NOT NULL CHECK (kind IN ('original', 'artwork', 'subtitle', 'sidecar', 'podcast', 'rendition')),
    state          TEXT NOT NULL CHECK (state IN ('staging', 'committed', 'retired')),
    plain_size     INTEGER NOT NULL CHECK (plain_size >= 0),
    plain_sha384   BLOB CHECK (length(plain_sha384) = 48),
    cipher_size    INTEGER NOT NULL CHECK (cipher_size > plain_size),
    cipher_sha384  BLOB CHECK (length(cipher_sha384) = 48),
    kek_generation INTEGER NOT NULL CHECK (kek_generation >= 1),
    wrapped_dek    BLOB NOT NULL CHECK (length(wrapped_dek) = 60),
    created_at     INTEGER NOT NULL,
    expires_at     INTEGER,
    damaged_at     INTEGER,
    UNIQUE (id, library_id),
    CHECK ((state = 'committed') = (expires_at IS NULL)),
    CHECK (state <> 'committed' OR (plain_sha384 IS NOT NULL AND cipher_sha384 IS NOT NULL))
) STRICT;
CREATE INDEX blobs_library ON blobs(library_id, state, id);
CREATE INDEX blobs_expires ON blobs(expires_at) WHERE expires_at IS NOT NULL;

-- Who still reads a blob (a reader, a download, a replica transfer) and
-- until when: the sweep leaves a held blob's object in place.
CREATE TABLE blob_holds (
    blob_id TEXT NOT NULL REFERENCES blobs(id) ON DELETE CASCADE,
    holder  TEXT NOT NULL CHECK (length(holder) BETWEEN 1 AND 255),
    until   INTEGER NOT NULL,
    PRIMARY KEY (blob_id, holder)
) STRICT;

-- root names a media root configured on both MediaVault and the worker
-- (MEDIAVAULT_MEDIA_ROOTS); path is relative to it ('.' for the whole root).
CREATE TABLE library_folders (
    id         TEXT PRIMARY KEY,
    library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    root       TEXT NOT NULL,
    path       TEXT NOT NULL,
    marker     TEXT NOT NULL DEFAULT '',
    UNIQUE (root, path)
) STRICT;
CREATE INDEX library_folders_library ON library_folders(library_id);

-- A share gives a user (grantee_id) or everyone on the server (NULL, users
-- created later included) a library or one title in it (the top-level
-- thing an app navigates to: movie, series, channel, album, book, show;
-- never an episode or a track, whose parent would stay hidden). download
-- implies view. Only core/access reads or writes this table, and every
-- change to it bumps access_state.revision in the same transaction.
-- revision is per share, for optimistic concurrency on edits. created_by
-- has no foreign key: the record outlives the user.
CREATE TABLE shares (
    id            TEXT PRIMARY KEY,
    library_id    TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    resource_kind TEXT NOT NULL CHECK (resource_kind IN ('library', 'title')),
    resource_id   TEXT NOT NULL,
    grantee_id    TEXT REFERENCES users(id) ON DELETE CASCADE,
    action        TEXT NOT NULL CHECK (action IN ('view', 'download')),
    expires_at    INTEGER,
    revision      INTEGER NOT NULL DEFAULT 1,
    created_by    TEXT NOT NULL,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL,
    CHECK (resource_kind <> 'library' OR resource_id = library_id)
) STRICT;
-- One share per resource and grantee: COALESCE, not ifnull, so the
-- Postgres twin's index is the same expression.
CREATE UNIQUE INDEX shares_one ON shares(resource_kind, resource_id, COALESCE(grantee_id, ''));
CREATE INDEX shares_grantee ON shares(grantee_id, library_id);
CREATE INDEX shares_library ON shares(library_id, resource_kind, resource_id);

-- One counter for every change to who may see what (shares, library
-- owners, users enabled or disabled): a cached access set is current while
-- this has not moved.
CREATE TABLE access_state (
    id       INTEGER PRIMARY KEY CHECK (id = 1),
    revision INTEGER NOT NULL
) STRICT;
INSERT INTO access_state (id, revision) VALUES (1, 1);

-- ---------------------------------------------------------------- items

-- kind: movie | series | season | episode | video | channel | extra
--   movies library : movie            (+ extra under a movie)
--   shows library  : series > season > episode (+ extra under series/season)
--   youtube library: channel > video
-- parent_id is the direct parent; series_id is denormalised on seasons and
-- episodes; index_number is the season number on a season, episode number on
-- an episode; index_number_end is the last episode of a multi-episode file.
CREATE TABLE items (
    id               TEXT PRIMARY KEY,
    library_id       TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    kind             TEXT NOT NULL CHECK (kind IN ('movie','series','season','episode','video','channel','extra')),
    parent_id        TEXT REFERENCES items(id) ON DELETE CASCADE,
    series_id        TEXT REFERENCES items(id) ON DELETE CASCADE,
    -- The shareable title the item belongs to: itself for a movie, series
    -- or channel, else the movie, series or channel above it. NULL until
    -- the scanner fills it.
    title_id         TEXT REFERENCES items(id) ON DELETE CASCADE,
    -- Stable identity inside the library, derived by the classifier from the
    -- library-relative path (folder for containers, base name for leaves).
    -- Lets a rescan find the same item again; never exposed by the API.
    scan_key         TEXT NOT NULL,
    title            TEXT NOT NULL,
    sort_title       TEXT NOT NULL,
    original_title   TEXT,
    overview         TEXT,
    tagline          TEXT,
    year             INTEGER,
    premiered        TEXT,             -- ISO date YYYY-MM-DD
    ended            TEXT,
    runtime_ms       INTEGER,          -- from the default version's probe
    official_rating  TEXT,             -- 'PG-13'
    community_rating REAL,
    season_number    INTEGER,          -- on episodes: the season it belongs to
    index_number     INTEGER,
    index_number_end INTEGER,
    extra_kind       TEXT,             -- trailer | behind_the_scenes | deleted_scene | featurette | interview | scene | short | other
    external_ids     TEXT NOT NULL DEFAULT '{}',  -- JSON object: {"imdb":"tt…","tmdb":"…","youtube":"…"}
    child_count      INTEGER NOT NULL DEFAULT 0,  -- playable leaves below a container
    added_at         INTEGER NOT NULL,
    updated_at       INTEGER NOT NULL,
    UNIQUE (library_id, kind, scan_key)
) STRICT;
-- Browse indexes: one per sort, keyed (library, kind, sort key, id) so a
-- single-library, single-kind browse reads rows in order and stops at the
-- page limit. The nullable sorts are keyed on the exact expressions the
-- library package orders by (internal/library/items_query.go, sortKeys):
-- a NULL value maps to '~' ascending and '!' descending, so NULLs come last
-- in both directions and each direction has its own index.
CREATE INDEX items_library_kind_sort ON items(library_id, kind, sort_title, id);
CREATE INDEX items_library_kind_added ON items(library_id, kind, added_at, id);
CREATE INDEX items_library_kind_year_asc ON items(library_id, kind,
    (CASE WHEN year IS NULL THEN '~' ELSE printf('%06d', year) END || '|' || sort_title), id);
CREATE INDEX items_library_kind_year_desc ON items(library_id, kind,
    (CASE WHEN year IS NULL THEN '!' ELSE printf('%06d', year) END || '|' || sort_title), id);
CREATE INDEX items_library_kind_premiered_asc ON items(library_id, kind,
    (CASE WHEN premiered IS NULL THEN '~' ELSE premiered END || '|' || sort_title), id);
CREATE INDEX items_library_kind_premiered_desc ON items(library_id, kind,
    (CASE WHEN premiered IS NULL THEN '!' ELSE premiered END || '|' || sort_title), id);
CREATE INDEX items_library_kind_rating_asc ON items(library_id, kind,
    (CASE WHEN community_rating IS NULL THEN '~' ELSE printf('%08.3f', community_rating) END || '|' || sort_title), id);
CREATE INDEX items_library_kind_rating_desc ON items(library_id, kind,
    (CASE WHEN community_rating IS NULL THEN '!' ELSE printf('%08.3f', community_rating) END || '|' || sort_title), id);
CREATE INDEX items_parent ON items(parent_id, index_number, sort_title);
CREATE INDEX items_series ON items(series_id, season_number, index_number);
-- The title branch of an access-filtered list (title_id IN the caller's
-- shared titles), beside items_library_kind_* for the library branch.
CREATE INDEX items_title ON items(title_id, kind);

-- A file on disk. file_key is the stable file id (device:inode where
-- available, else a hash of size+mtime+path) so renames keep their item.
-- An item with several media_files has versions (different version_name) or
-- parts (same version_name, part_index 1..n).
CREATE TABLE media_files (
    id           TEXT PRIMARY KEY,
    library_id   TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    folder_id    TEXT NOT NULL REFERENCES library_folders(id) ON DELETE CASCADE,
    item_id      TEXT REFERENCES items(id) ON DELETE SET NULL,
    rel_path     TEXT NOT NULL,        -- relative to the library folder
    file_key     TEXT NOT NULL,
    size         INTEGER NOT NULL,
    mtime        INTEGER NOT NULL,
    version_name TEXT NOT NULL DEFAULT '',  -- '' = the only/default version; else '1080p', 'Director''s Cut'
    part_index   INTEGER NOT NULL DEFAULT 0, -- 0 = not multi-part
    container    TEXT,                 -- 'mp4', 'mkv' (from probe)
    duration_ms  INTEGER,
    bit_rate     INTEGER,
    probe        TEXT,                 -- JSON worker.ProbeResult; NULL until probed
    probe_error  TEXT,
    -- Machine code of the last probe error (worker.Code*): a 'timeout',
    -- 'busy' or 'unavailable' is transient and retried on every scan; any
    -- other error waits for the file's size or mtime to change.
    probe_error_code TEXT,
    probed_at    INTEGER,
    missing_since INTEGER,             -- set when a scan no longer finds the file
    added_at     INTEGER NOT NULL,
    UNIQUE (folder_id, rel_path)
) STRICT;
CREATE INDEX media_files_item ON media_files(item_id, version_name, part_index);
CREATE INDEX media_files_key ON media_files(library_id, file_key);

-- External subtitle files found next to a media file. Embedded streams live
-- in media_files.probe.
CREATE TABLE subtitles (
    id            TEXT PRIMARY KEY,
    media_file_id TEXT NOT NULL REFERENCES media_files(id) ON DELETE CASCADE,
    rel_path      TEXT NOT NULL,       -- relative to the library folder
    format        TEXT NOT NULL,       -- srt | ass | ssa | vtt | sub | sup
    language      TEXT,                -- BCP 47 where known
    title         TEXT,
    forced        INTEGER NOT NULL DEFAULT 0,
    sdh           INTEGER NOT NULL DEFAULT 0,
    is_default    INTEGER NOT NULL DEFAULT 0,
    UNIQUE (media_file_id, rel_path)
) STRICT;

-- People, genres and studios are found by name_key: the name lower-cased
-- (Unicode), with Latin diacritics folded and whitespace collapsed
-- (library.nameKey). name is the first spelling seen, for display.
CREATE TABLE people (
    id        TEXT PRIMARY KEY,
    name      TEXT NOT NULL,
    name_key  TEXT NOT NULL UNIQUE,
    sort_name TEXT NOT NULL
) STRICT;
CREATE INDEX people_sort ON people(sort_name, id);

CREATE TABLE item_people (
    item_id   TEXT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    person_id TEXT NOT NULL REFERENCES people(id) ON DELETE CASCADE,
    role      TEXT NOT NULL CHECK (role IN ('actor','director','writer','producer','creator','guest')),
    character TEXT NOT NULL DEFAULT '',
    position  INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (item_id, person_id, role, character)
) STRICT, WITHOUT ROWID;
CREATE INDEX item_people_person ON item_people(person_id);

CREATE TABLE genres (
    id       TEXT PRIMARY KEY,
    name     TEXT NOT NULL,
    name_key TEXT NOT NULL UNIQUE
) STRICT;
CREATE TABLE item_genres (
    item_id  TEXT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    genre_id TEXT NOT NULL REFERENCES genres(id) ON DELETE CASCADE,
    PRIMARY KEY (item_id, genre_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX item_genres_genre ON item_genres(genre_id);

CREATE TABLE studios (
    id       TEXT PRIMARY KEY,
    name     TEXT NOT NULL,
    name_key TEXT NOT NULL UNIQUE
) STRICT;
CREATE TABLE item_studios (
    item_id   TEXT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    studio_id TEXT NOT NULL REFERENCES studios(id) ON DELETE CASCADE,
    PRIMARY KEY (item_id, studio_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX item_studios_studio ON item_studios(studio_id);

-- One row per image (an item's poster, a person's photo). The three sizes
-- are files on MediaVault's data volume: artwork/<id[0:2]>/<id>-{s,m,l}.jpg.
-- etag is the SHA-256 of the source bytes, hex.
CREATE TABLE artwork (
    id         TEXT PRIMARY KEY,
    item_id    TEXT REFERENCES items(id) ON DELETE CASCADE,
    person_id  TEXT REFERENCES people(id) ON DELETE CASCADE,
    kind       TEXT NOT NULL CHECK (kind IN ('poster','backdrop','thumb','logo','photo')),
    source     TEXT NOT NULL,          -- 'local:<rel path>' | 'embedded' | 'frame'
    etag       TEXT NOT NULL,
    width      INTEGER NOT NULL,       -- of the large size
    height     INTEGER NOT NULL,
    updated_at INTEGER NOT NULL,
    CHECK ((item_id IS NULL) <> (person_id IS NULL))
) STRICT;
CREATE UNIQUE INDEX artwork_item_kind ON artwork(item_id, kind) WHERE item_id IS NOT NULL;
CREATE UNIQUE INDEX artwork_person ON artwork(person_id) WHERE person_id IS NOT NULL;

-- ---------------------------------------------------------------- user data

-- Per-user state on playable items (movie, episode, video, extra).
-- Phase 1 reads it for filters and home, and writes played/favourite;
-- phase 2 adds progress reporting.
CREATE TABLE user_data (
    user_id        TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    item_id        TEXT NOT NULL REFERENCES items(id) ON DELETE CASCADE,
    played         INTEGER NOT NULL DEFAULT 0,
    play_count     INTEGER NOT NULL DEFAULT 0,
    favourite      INTEGER NOT NULL DEFAULT 0,
    favourited_at  INTEGER,                  -- set when favourite turns on, NULL while off
    position_ms    INTEGER NOT NULL DEFAULT 0,
    last_played_at INTEGER,
    updated_at     INTEGER NOT NULL,
    progress_at    INTEGER, -- effective time of the last applied played-state change; an older offline change is not applied
    PRIMARY KEY (user_id, item_id)
) STRICT, WITHOUT ROWID;
CREATE INDEX user_data_resume ON user_data(user_id, last_played_at DESC) WHERE position_ms > 0;
CREATE INDEX user_data_favourite ON user_data(user_id, item_id) WHERE favourite = 1;

-- ---------------------------------------------------------------- scans

CREATE TABLE scans (
    id            TEXT PRIMARY KEY,
    library_id    TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    state         TEXT NOT NULL CHECK (state IN ('queued','running','done','failed','cancelled')),
    started_at    INTEGER,
    finished_at   INTEGER,
    files_seen    INTEGER NOT NULL DEFAULT 0,
    files_added   INTEGER NOT NULL DEFAULT 0,
    files_changed INTEGER NOT NULL DEFAULT 0,
    files_removed INTEGER NOT NULL DEFAULT 0,
    items_added   INTEGER NOT NULL DEFAULT 0,
    items_removed INTEGER NOT NULL DEFAULT 0,
    error         TEXT,
    created_at    INTEGER NOT NULL,
    triggered_by  TEXT NOT NULL DEFAULT 'manual' -- what started it: an admin, the file watcher or the scan schedule
        CHECK (triggered_by IN ('manual', 'watch', 'schedule'))
) STRICT;
CREATE INDEX scans_library ON scans(library_id, created_at DESC);

-- The scan report: one row per thing a person should look at.
-- code is a stable machine identifier, e.g. 'unparsed_episode',
-- 'ambiguous_series', 'probe_failed', 'nfo_invalid', 'skipped_file'.
CREATE TABLE scan_entries (
    id       INTEGER PRIMARY KEY,
    scan_id  TEXT NOT NULL REFERENCES scans(id) ON DELETE CASCADE,
    severity TEXT NOT NULL CHECK (severity IN ('info','warning','error')),
    code     TEXT NOT NULL,
    rel_path TEXT NOT NULL,
    message  TEXT NOT NULL
) STRICT;
CREATE INDEX scan_entries_scan ON scan_entries(scan_id, id);

-- ----------------------------------------- play sessions, keyframe cache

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
    gop_bytes     BLOB, -- bytes of each keyframe interval (unsigned varints); the variant's BANDWIDTH is measured from it
    PRIMARY KEY (media_file_id, stream)
) STRICT, WITHOUT ROWID;

-- ---------------------------------------------------------------- sign-in


-- Email sign-in codes, one row per start. A start answers with a request
-- id (32 random bytes) that only its caller learns; the row is keyed by
-- its SHA-256, so a verify must present the id, and nobody without it can
-- read, burn or replace the code. A row is written for every start that is
-- not past a ceiling, whether or not the address belongs to an account
-- (then code_hmac is random bytes that no code matches), so that start and
-- verify do the same work either way. The code (8 digits) is stored only
-- as HMAC-SHA256 under the server's auth-code key: a plain hash of 8 digits is
-- reversed offline in moments. attempts counts wrong tries; the fifth, or
-- a success, makes the row dead (code_hmac emptied). Dead and expired rows
-- stay 24 hours as tombstones, because the per-address and global ceilings
-- count the rows created in the last hour and day; then they are purged.
CREATE TABLE email_codes (
    request_hash BLOB PRIMARY KEY,      -- SHA-256 of the request id
    email        TEXT NOT NULL,         -- lower-cased and trimmed
    code_hmac    BLOB NOT NULL,         -- empty once dead
    attempts     INTEGER NOT NULL DEFAULT 0,
    dead         INTEGER NOT NULL DEFAULT 0 CHECK (dead IN (0, 1)),
    created_at   INTEGER NOT NULL,
    expires_at   INTEGER NOT NULL
) STRICT, WITHOUT ROWID;
CREATE INDEX email_codes_email ON email_codes(email, created_at);
CREATE INDEX email_codes_created ON email_codes(created_at);
CREATE INDEX email_codes_expires ON email_codes(expires_at);

-- A passkey (WebAuthn credential) of a user. The user handle given to
-- authenticators is the user's id. sign_count is the authenticator's
-- counter (0 for authenticators that keep none, such as synced passkeys);
-- a sign-in whose counter does not move forward is refused.
CREATE TABLE passkeys (
    id                 TEXT PRIMARY KEY,
    user_id            TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    credential_id      BLOB NOT NULL UNIQUE,
    public_key         BLOB NOT NULL,              -- COSE_Key
    name               TEXT NOT NULL,
    aaguid             BLOB NOT NULL,
    sign_count         INTEGER NOT NULL DEFAULT 0,
    transports         TEXT NOT NULL DEFAULT '',   -- comma-separated
    attestation_format TEXT NOT NULL DEFAULT '',
    user_verified      INTEGER NOT NULL DEFAULT 0,
    backup_eligible    INTEGER NOT NULL DEFAULT 0,
    backup_state       INTEGER NOT NULL DEFAULT 0,
    created_at         INTEGER NOT NULL,
    last_used_at       INTEGER
) STRICT;
CREATE INDEX passkeys_user ON passkeys(user_id);

-- A WebAuthn ceremony in flight: registration (for a signed-in user) or
-- sign-in (no user yet). state is the relying party's ceremony data
-- (challenge, expected user, options), never sent to the client. Single
-- use: a finish deletes the row before it verifies anything. Rows live 5
-- minutes. requester is the starting client's network (IPv4 address or
-- IPv6 /56), for the per-network cap on live rows.
CREATE TABLE passkey_ceremonies (
    id         TEXT PRIMARY KEY,
    kind       TEXT NOT NULL CHECK (kind IN ('register', 'login')),
    user_id    TEXT REFERENCES users(id) ON DELETE CASCADE,
    state      BLOB NOT NULL,
    requester  TEXT NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL
) STRICT;
CREATE INDEX passkey_ceremonies_expires ON passkey_ceremonies(expires_at);
CREATE INDEX passkey_ceremonies_requester ON passkey_ceremonies(requester, expires_at);

-- A device-code pairing: a TV asks, a signed-in user approves on another
-- device, the TV's poll then receives tokens once and the row is deleted.
-- device_code_hash is SHA-256 of the TV's 32-byte secret; user_code_hmac is
-- HMAC-SHA256 (auth-code key) of the normalised 8-character code a person types.
-- requested_ip is shown to the approver; requester is its network (IPv4
-- address or IPv6 /56), for the per-network cap on live rows.
CREATE TABLE pairings (
    id               TEXT PRIMARY KEY,
    device_code_hash BLOB NOT NULL UNIQUE,
    user_code_hmac   BLOB NOT NULL UNIQUE,
    device_name      TEXT NOT NULL,
    device_platform  TEXT NOT NULL,
    app_version      TEXT NOT NULL DEFAULT '',
    requested_ip     TEXT NOT NULL DEFAULT '',
    requester        TEXT NOT NULL DEFAULT '',
    state            TEXT NOT NULL CHECK (state IN ('pending', 'approved', 'denied')),
    user_id          TEXT REFERENCES users(id) ON DELETE CASCADE,
    created_at       INTEGER NOT NULL,
    expires_at       INTEGER NOT NULL,
    last_poll_at     INTEGER NOT NULL DEFAULT 0
) STRICT;
CREATE INDEX pairings_expires ON pairings(expires_at);
CREATE INDEX pairings_requester ON pairings(requester, expires_at);

-- -------------------------------------------------------- download grants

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

-- ------------------------------------------- music, audiobooks, podcasts

-- Music, audiobooks and podcasts. Accounts and devices are the core ones
-- (users, devices); rows a user or device owns go with it.
-- Ids are 32 hex characters; times are unix seconds, or nanoseconds in
-- columns named *_ns.

-- Shared by music, audiobooks and podcasts: libraries (named in the
-- configuration), grants, manifest scans, the audit log, idempotency keys.
CREATE TABLE audio_scans(library_id TEXT PRIMARY KEY REFERENCES libraries(id) ON DELETE CASCADE,generation INTEGER NOT NULL,digest TEXT NOT NULL,accepted_ns INTEGER NOT NULL,files INTEGER NOT NULL,errors INTEGER NOT NULL, media_kind TEXT NOT NULL DEFAULT 'audiobook' CHECK(media_kind IN ('audiobook','music')));
CREATE TABLE audit(id TEXT PRIMARY KEY,actor TEXT NOT NULL,operation TEXT NOT NULL,target TEXT NOT NULL,created INTEGER NOT NULL);
CREATE TABLE removal_approvals(library_id TEXT PRIMARY KEY REFERENCES libraries(id) ON DELETE CASCADE,digest TEXT NOT NULL);
CREATE TABLE idempotency(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,key TEXT NOT NULL,fingerprint TEXT NOT NULL,status INTEGER NOT NULL,etag TEXT NOT NULL,location TEXT NOT NULL,content_type TEXT NOT NULL,body BLOB NOT NULL,created_ns INTEGER NOT NULL,modules TEXT NOT NULL DEFAULT '',PRIMARY KEY(account_id,key));
CREATE INDEX idempotency_by_age ON idempotency(created_ns);
CREATE INDEX audit_by_time ON audit(created DESC, id DESC);
CREATE TABLE creation_keys(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,key TEXT NOT NULL,fingerprint TEXT NOT NULL,module TEXT NOT NULL,object_id TEXT NOT NULL,PRIMARY KEY(account_id,key));

-- Audiobooks.
CREATE TABLE books(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,title TEXT NOT NULL,author TEXT NOT NULL,narrator TEXT NOT NULL,series TEXT NOT NULL,available INTEGER NOT NULL DEFAULT 1, artwork TEXT NOT NULL DEFAULT '', added_ns INTEGER NOT NULL DEFAULT 0);
CREATE INDEX books_by_library ON books(library_id,id);
CREATE TABLE tracks(id TEXT PRIMARY KEY,book_id TEXT NOT NULL REFERENCES books ON DELETE CASCADE,path TEXT NOT NULL,digest TEXT NOT NULL,size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,duration_ms INTEGER NOT NULL,codec TEXT NOT NULL,ordinal INTEGER NOT NULL,chapters BLOB NOT NULL,available INTEGER NOT NULL DEFAULT 1);
CREATE INDEX tracks_by_book ON tracks(book_id,ordinal);
CREATE TABLE progress(account_id TEXT REFERENCES users(id) ON DELETE CASCADE,book_id TEXT REFERENCES books ON DELETE CASCADE,track_id TEXT NOT NULL REFERENCES tracks ON DELETE CASCADE,position_ms INTEGER NOT NULL,media_revision TEXT NOT NULL,completed INTEGER NOT NULL,revision TEXT NOT NULL,updated INTEGER NOT NULL,PRIMARY KEY(account_id,book_id));
CREATE TABLE bookmarks(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,book_id TEXT NOT NULL REFERENCES books ON DELETE CASCADE,track_id TEXT NOT NULL REFERENCES tracks ON DELETE CASCADE,position_ms INTEGER NOT NULL,media_revision TEXT NOT NULL,label TEXT NOT NULL, created_seq INTEGER NOT NULL DEFAULT 0);
CREATE INDEX books_by_artwork ON books(artwork) WHERE artwork<>'';
CREATE INDEX books_by_added ON books(library_id,added_ns);
CREATE INDEX progress_by_account ON progress(account_id,updated);
CREATE INDEX bookmarks_by_account ON bookmarks(account_id,book_id);
CREATE TABLE book_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,title_id TEXT NOT NULL DEFAULT '',library_id TEXT NOT NULL,account_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,at_ns INTEGER NOT NULL);
CREATE INDEX book_changes_by_key ON book_changes(library_id,account_id,kind,item_id);
CREATE INDEX book_changes_by_time ON book_changes(at_ns);
CREATE TABLE book_changes_feed(id INTEGER PRIMARY KEY CHECK(id=1),pruned_through INTEGER NOT NULL);
INSERT INTO book_changes_feed VALUES(1,0);
CREATE TABLE book_scans(library_id TEXT PRIMARY KEY,overflow INTEGER NOT NULL,error_codes TEXT NOT NULL);

-- Podcasts.
CREATE TABLE podcast_shows(id TEXT PRIMARY KEY, source TEXT NOT NULL UNIQUE, library TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE, title TEXT NOT NULL, publisher TEXT NOT NULL, generation INTEGER NOT NULL DEFAULT 0, refreshed INTEGER NOT NULL DEFAULT 0, artwork TEXT NOT NULL DEFAULT '');
CREATE TABLE podcast_episodes(seq INTEGER PRIMARY KEY AUTOINCREMENT,id TEXT NOT NULL UNIQUE,show_id TEXT NOT NULL REFERENCES podcast_shows ON DELETE CASCADE, source_key TEXT NOT NULL, title TEXT NOT NULL, notes TEXT NOT NULL,published TEXT NOT NULL,seen_generation INTEGER NOT NULL,status TEXT NOT NULL,current_edition TEXT, artwork TEXT NOT NULL DEFAULT '', added_ns INTEGER NOT NULL DEFAULT 0, UNIQUE(show_id,source_key));
CREATE INDEX podcast_episodes_show ON podcast_episodes(show_id,seq);
CREATE TABLE podcast_blobs(library TEXT REFERENCES libraries(id) ON DELETE CASCADE,digest TEXT,size INTEGER NOT NULL,mtime INTEGER NOT NULL,present INTEGER NOT NULL,PRIMARY KEY(library,digest));
CREATE TABLE podcast_editions(id TEXT PRIMARY KEY,episode TEXT NOT NULL REFERENCES podcast_episodes(id) ON DELETE CASCADE,digest TEXT NOT NULL,codec TEXT NOT NULL,duration INTEGER NOT NULL,UNIQUE(episode,digest));
CREATE INDEX podcast_editions_blob ON podcast_editions(digest);
CREATE TABLE podcast_receipts(source TEXT NOT NULL,batch TEXT NOT NULL,generation INTEGER NOT NULL,report_digest TEXT NOT NULL,committed INTEGER NOT NULL,PRIMARY KEY(source,batch));
CREATE TABLE podcast_reservation_uses(source TEXT NOT NULL,reservation TEXT NOT NULL,PRIMARY KEY(source,reservation));
CREATE TABLE podcast_follows(account TEXT REFERENCES users(id) ON DELETE CASCADE,show_id TEXT REFERENCES podcast_shows ON DELETE CASCADE,after_seq INTEGER NOT NULL,PRIMARY KEY(account,show_id));
CREATE TABLE podcast_states(account TEXT REFERENCES users(id) ON DELETE CASCADE,episode TEXT REFERENCES podcast_episodes(id) ON DELETE CASCADE,read INTEGER NOT NULL DEFAULT 0,pin INTEGER NOT NULL DEFAULT 0,played INTEGER NOT NULL DEFAULT 0,played_at INTEGER NOT NULL DEFAULT 0,PRIMARY KEY(account,episode));
CREATE TABLE podcast_progress(account TEXT REFERENCES users(id) ON DELETE CASCADE,episode TEXT REFERENCES podcast_episodes(id) ON DELETE CASCADE,edition TEXT NOT NULL REFERENCES podcast_editions ON DELETE CASCADE,position INTEGER NOT NULL,completed INTEGER NOT NULL,revision TEXT NOT NULL,updated INTEGER NOT NULL,PRIMARY KEY(account,episode));
CREATE TABLE podcast_queue(account TEXT REFERENCES users(id) ON DELETE CASCADE,episode TEXT REFERENCES podcast_episodes(id) ON DELETE CASCADE,ordinal INTEGER NOT NULL,PRIMARY KEY(account,episode),UNIQUE(account,ordinal));
CREATE TABLE podcast_queue_revisions(account TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,revision TEXT NOT NULL, updated INTEGER NOT NULL DEFAULT 0);
CREATE TABLE podcast_bookmarks(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,episode TEXT NOT NULL REFERENCES podcast_episodes(id) ON DELETE CASCADE,edition TEXT NOT NULL REFERENCES podcast_editions ON DELETE CASCADE,position INTEGER NOT NULL,label TEXT NOT NULL, created_seq INTEGER NOT NULL DEFAULT 0);
CREATE INDEX podcast_shows_artwork ON podcast_shows(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_artwork ON podcast_episodes(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_added ON podcast_episodes(added_ns);
CREATE INDEX podcast_progress_account ON podcast_progress(account,updated);
CREATE TABLE podcast_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,title_id TEXT NOT NULL DEFAULT '',library_id TEXT NOT NULL,account_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,at_ns INTEGER NOT NULL);
CREATE INDEX podcast_changes_by_key ON podcast_changes(library_id,account_id,kind,item_id);
CREATE INDEX podcast_changes_by_account ON podcast_changes(account_id,kind,item_id);
CREATE INDEX podcast_changes_by_time ON podcast_changes(at_ns);
CREATE TABLE podcast_changes_feed(id INTEGER PRIMARY KEY CHECK(id=1),pruned_through INTEGER NOT NULL);
INSERT INTO podcast_changes_feed VALUES(1,0);

-- Music.
CREATE TABLE music_scans(library_id TEXT PRIMARY KEY REFERENCES libraries(id) ON DELETE CASCADE,generation INTEGER NOT NULL,digest TEXT NOT NULL,accepted_ns INTEGER NOT NULL,files INTEGER NOT NULL,errors INTEGER NOT NULL, overflow INTEGER NOT NULL DEFAULT 0, error_codes TEXT NOT NULL DEFAULT '{}', unapproved_removed INTEGER NOT NULL DEFAULT 0, peak_tracks INTEGER NOT NULL DEFAULT 0);
CREATE TABLE music_artists(id TEXT PRIMARY KEY,name TEXT NOT NULL,sort_name TEXT NOT NULL,mbid TEXT NOT NULL,added_ns INTEGER NOT NULL,shuffle INTEGER NOT NULL);
CREATE TABLE music_albums(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,title TEXT NOT NULL,sort_title TEXT NOT NULL,artist_id TEXT NOT NULL REFERENCES music_artists,
 compilation INTEGER NOT NULL,year INTEGER NOT NULL,original_year INTEGER NOT NULL,mb_release TEXT NOT NULL,mb_release_group TEXT NOT NULL,rg_gain REAL,rg_peak REAL,artwork TEXT NOT NULL,
 disc_count INTEGER NOT NULL,track_count INTEGER NOT NULL,duration_ms INTEGER NOT NULL,added_ns INTEGER NOT NULL,available INTEGER NOT NULL,shuffle INTEGER NOT NULL,fp TEXT NOT NULL);
CREATE INDEX music_albums_by_library ON music_albums(library_id,available);
CREATE INDEX music_albums_by_artist ON music_albums(artist_id);
CREATE TABLE music_tracks(id TEXT PRIMARY KEY,library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,album_id TEXT NOT NULL REFERENCES music_albums ON DELETE CASCADE,title TEXT NOT NULL,sort_title TEXT NOT NULL,artist_sort TEXT NOT NULL,
 disc INTEGER NOT NULL,number INTEGER NOT NULL,year INTEGER NOT NULL,compilation INTEGER NOT NULL,mb_recording TEXT NOT NULL,mb_track TEXT NOT NULL,mb_release TEXT NOT NULL,mb_artists TEXT NOT NULL,
 rg_track_gain REAL,rg_track_peak REAL,rg_album_gain REAL,rg_album_peak REAL,artwork TEXT NOT NULL,
 version TEXT NOT NULL,path TEXT NOT NULL,size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,codec TEXT NOT NULL,container TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,sample_rate INTEGER NOT NULL,
 bit_depth INTEGER NOT NULL,channels INTEGER NOT NULL,lossless INTEGER NOT NULL,duration_ms INTEGER NOT NULL,
 added_ns INTEGER NOT NULL,available INTEGER NOT NULL,vanished_ns INTEGER NOT NULL,unmatched INTEGER NOT NULL,shuffle INTEGER NOT NULL,fp TEXT NOT NULL);
CREATE INDEX music_tracks_by_library ON music_tracks(library_id,available);
CREATE INDEX music_tracks_by_album ON music_tracks(album_id,disc,number);
CREATE INDEX music_tracks_by_recording ON music_tracks(library_id,mb_recording);
CREATE TABLE music_files(library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,path TEXT NOT NULL,digest TEXT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks ON DELETE CASCADE,size INTEGER NOT NULL,mtime_ns INTEGER NOT NULL,
 codec TEXT NOT NULL,container TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,sample_rate INTEGER NOT NULL,bit_depth INTEGER NOT NULL,channels INTEGER NOT NULL,lossless INTEGER NOT NULL,duration_ms INTEGER NOT NULL,
 PRIMARY KEY(library_id,path));
CREATE INDEX music_files_by_track ON music_files(track_id);
CREATE TABLE music_track_artists(track_id TEXT NOT NULL REFERENCES music_tracks ON DELETE CASCADE,ordinal INTEGER NOT NULL,artist_id TEXT NOT NULL REFERENCES music_artists,PRIMARY KEY(track_id,ordinal));
CREATE INDEX music_track_artists_by_artist ON music_track_artists(artist_id);
CREATE TABLE music_genres(id TEXT PRIMARY KEY,name TEXT NOT NULL);
CREATE TABLE music_track_genres(track_id TEXT NOT NULL REFERENCES music_tracks ON DELETE CASCADE,genre_id TEXT NOT NULL REFERENCES music_genres,PRIMARY KEY(track_id,genre_id));
CREATE INDEX music_track_genres_by_genre ON music_track_genres(genre_id);
CREATE TABLE music_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,title_id TEXT NOT NULL DEFAULT '',library_id TEXT NOT NULL,kind TEXT NOT NULL,item_id TEXT NOT NULL,generation INTEGER NOT NULL,at_ns INTEGER NOT NULL, account_id TEXT NOT NULL DEFAULT '');
CREATE INDEX music_changes_by_library ON music_changes(library_id,seq);
CREATE TABLE music_feed(id INTEGER PRIMARY KEY CHECK(id=1),pruned_through INTEGER NOT NULL);
INSERT INTO music_feed VALUES(1,0);
CREATE TABLE music_playlists(id TEXT PRIMARY KEY,account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,name TEXT NOT NULL,description TEXT NOT NULL,revision TEXT NOT NULL,created_ns INTEGER NOT NULL,updated_ns INTEGER NOT NULL);
CREATE INDEX music_playlists_by_account ON music_playlists(account_id);
CREATE TABLE music_playlist_entries(id TEXT PRIMARY KEY,playlist_id TEXT NOT NULL REFERENCES music_playlists ON DELETE CASCADE,ordinal INTEGER NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks ON DELETE CASCADE,added_ns INTEGER NOT NULL);
CREATE INDEX music_playlist_entries_by_playlist ON music_playlist_entries(playlist_id,ordinal);
CREATE INDEX music_playlist_entries_by_track ON music_playlist_entries(track_id);
CREATE TABLE music_favourites(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL CHECK(kind IN ('artist','album','music_track')),item_id TEXT NOT NULL,created_ns INTEGER NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE INDEX music_favourites_recent ON music_favourites(account_id,created_ns);
CREATE TABLE music_ratings(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL CHECK(kind IN ('album','music_track')),item_id TEXT NOT NULL,rating INTEGER NOT NULL CHECK(rating BETWEEN 1 AND 5),updated_ns INTEGER NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE TABLE music_queues(account_id TEXT PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,revision TEXT NOT NULL,state TEXT NOT NULL,updated_ns INTEGER NOT NULL,device_id TEXT NOT NULL);
CREATE TABLE music_plays(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,play_id TEXT NOT NULL,track_id TEXT NOT NULL REFERENCES music_tracks ON DELETE CASCADE,started_ns INTEGER NOT NULL,played_ms INTEGER NOT NULL,completed INTEGER NOT NULL,fingerprint TEXT NOT NULL,received_ns INTEGER NOT NULL,PRIMARY KEY(account_id,play_id));
CREATE INDEX music_plays_recent ON music_plays(account_id,started_ns);
CREATE TABLE music_genre_stats(library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,genre_id TEXT NOT NULL,album_count INTEGER NOT NULL,track_count INTEGER NOT NULL,PRIMARY KEY(library_id,genre_id)) WITHOUT ROWID;
CREATE TABLE music_artist_stats(library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,artist_id TEXT NOT NULL,album_count INTEGER NOT NULL,track_count INTEGER NOT NULL,
 artwork TEXT NOT NULL,artwork_year INTEGER NOT NULL,artwork_album TEXT NOT NULL,PRIMARY KEY(library_id,artist_id)) WITHOUT ROWID;
CREATE INDEX music_artist_stats_by_artist ON music_artist_stats(artist_id);
CREATE INDEX music_tracks_page_id ON music_tracks(library_id,available,id);
CREATE INDEX music_tracks_page_title ON music_tracks(library_id,available,lower(sort_title),id);
CREATE INDEX music_tracks_page_artist ON music_tracks(library_id,available,lower(artist_sort),id);
CREATE INDEX music_tracks_page_added ON music_tracks(library_id,available,added_ns,id);
CREATE INDEX music_tracks_page_year ON music_tracks(library_id,available,year,id);
CREATE INDEX music_tracks_page_shuffle ON music_tracks(library_id,available,shuffle,id);
CREATE INDEX music_tracks_unmatched ON music_tracks(library_id,unmatched,available,path,id);
CREATE INDEX music_albums_by_artist_library ON music_albums(artist_id,library_id,available);
CREATE INDEX music_albums_page_id ON music_albums(library_id,available,id);
CREATE INDEX music_albums_page_title ON music_albums(library_id,available,lower(sort_title),id);
CREATE INDEX music_albums_page_added ON music_albums(library_id,available,added_ns,id);
CREATE INDEX music_albums_page_year ON music_albums(library_id,available,year,id);
CREATE INDEX music_albums_page_shuffle ON music_albums(library_id,available,shuffle,id);
CREATE INDEX music_artists_page_name ON music_artists(lower(sort_name),id);
CREATE INDEX music_artists_page_added ON music_artists(added_ns,id);
CREATE INDEX music_favourites_page ON music_favourites(account_id,created_ns,kind,item_id);
CREATE INDEX music_changes_by_account ON music_changes(account_id,seq);

-- Audio transcoding and offline downloads.
CREATE TABLE transcode_sources(digest TEXT PRIMARY KEY,info TEXT NOT NULL,probed_ns INTEGER NOT NULL);
CREATE TABLE transcode_jobs(key TEXT PRIMARY KEY,kind TEXT NOT NULL,media_id TEXT NOT NULL,account TEXT NOT NULL,profile TEXT NOT NULL,source_digest TEXT NOT NULL,priority INTEGER NOT NULL,created_ns INTEGER NOT NULL);
CREATE TABLE audio_downloads(id TEXT PRIMARY KEY,account TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,device TEXT NOT NULL REFERENCES devices(id) ON DELETE CASCADE,kind TEXT NOT NULL,item_id TEXT NOT NULL,
 profile TEXT NOT NULL,state TEXT NOT NULL,revision TEXT NOT NULL,created_ns INTEGER NOT NULL,updated_ns INTEGER NOT NULL);
CREATE INDEX audio_downloads_by_device ON audio_downloads(device,kind,item_id,profile);
CREATE INDEX audio_downloads_by_account ON audio_downloads(account,created_ns);
CREATE TABLE download_files(title_id TEXT NOT NULL,id TEXT PRIMARY KEY,download_id TEXT NOT NULL REFERENCES audio_downloads(id) ON DELETE CASCADE,ordinal INTEGER NOT NULL,kind TEXT NOT NULL,
 media_kind TEXT NOT NULL,item_id TEXT NOT NULL,library_id TEXT NOT NULL,source_digest TEXT NOT NULL,profile TEXT NOT NULL,codec TEXT NOT NULL,container TEXT NOT NULL,
 mime TEXT NOT NULL,bitrate_kbps INTEGER NOT NULL,estimated_bytes INTEGER NOT NULL,cache_key TEXT NOT NULL,
 state TEXT NOT NULL CHECK(state IN ('queued','transcoding','ready','failed','stale')),failure_code TEXT NOT NULL DEFAULT '',bytes INTEGER NOT NULL DEFAULT 0,
 sha256 TEXT NOT NULL DEFAULT '',confirmed_ns INTEGER NOT NULL DEFAULT 0, edition_id TEXT NOT NULL DEFAULT '',UNIQUE(download_id,ordinal));
CREATE INDEX download_files_by_key ON download_files(cache_key);
CREATE TABLE transcode_policy(id INTEGER PRIMARY KEY CHECK(id=1),revision TEXT NOT NULL,body TEXT NOT NULL);

-- ----------------------------------------------------- edge node

-- The one edge node (core/edgecore). Hashes are SHA-256 of 32-byte random
-- values, as for sign-in tokens: the enrolment code (valid 24 hours, single
-- use), the credential, the one before it (presenting that again
-- revokes the edge, after a grace period counted from promoted_at) and a
-- rotated one not yet used (pending: its first use makes it current). The edge's ticket key is derived from the key file
-- for the id alone and never stored; a new enrolment code gives the row a
-- new id, so the key changes with it. policy is the EdgePolicy document (core/edge), whose own
-- revision equals policy_revision, the column an admin's If-Match is
-- checked against in the UPDATE itself. report is the edge's last report
-- (counts and ids, never a title). At most one edge that is not revoked.
CREATE TABLE edges (
    id                   TEXT PRIMARY KEY,
    name                 TEXT NOT NULL,
    object_url           TEXT NOT NULL,
    state                TEXT NOT NULL CHECK (state IN ('pending', 'active', 'revoked')),
    code_hash            BLOB UNIQUE,
    code_expires_at      INTEGER,
    credential_hash      BLOB UNIQUE,
    prev_credential_hash BLOB UNIQUE,
    pending_credential_hash BLOB UNIQUE,
    promoted_at          INTEGER,
    policy               TEXT NOT NULL,
    policy_revision      INTEGER NOT NULL,
    applied_revision     INTEGER,
    report               TEXT,
    reported_at          INTEGER,
    version              TEXT,
    created_at           INTEGER NOT NULL,
    enrolled_at          INTEGER,
    last_seen_at         INTEGER
) STRICT;
CREATE UNIQUE INDEX edges_one_live ON edges((state <> 'revoked')) WHERE state <> 'revoked';

-- ----------------------------------------------------- search change feed

-- One row per committed change to a document of an in-memory search index
-- (shared/search/feed): written by db.RecordSearchChange in the
-- transaction that changes the data, read by the index's feeder in seq
-- order, pruned after 24 hours. No foreign keys: a row may name something
-- already deleted, which the feeder reads as a deletion. No state: every
-- index is rebuilt at start-up.
CREATE TABLE search_changes(seq INTEGER PRIMARY KEY AUTOINCREMENT,index_name TEXT NOT NULL,kind TEXT NOT NULL,ref_id TEXT NOT NULL,at INTEGER NOT NULL);
CREATE INDEX search_changes_by_at ON search_changes(at);

-- Only emit a tombstone when this account previously saw the item.
CREATE TABLE audio_sync_seen(account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,kind TEXT NOT NULL,item_id TEXT NOT NULL,scope TEXT NOT NULL,PRIMARY KEY(account_id,scope,kind,item_id));

-- Immutable oversized sync checkpoints expire with the change feed.
CREATE TABLE audio_sync_cursors(
    account_id TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    digest TEXT NOT NULL,
    payload TEXT NOT NULL,
    expires_at BIGINT NOT NULL,
    PRIMARY KEY(account_id,digest)
);
CREATE INDEX audio_sync_expiry ON audio_sync_cursors(expires_at);
