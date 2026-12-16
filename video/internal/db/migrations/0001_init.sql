-- cuemarkd schema, phase 1.
-- Conventions: ids are random UUIDv4 TEXT; times are INTEGER unix milliseconds;
-- booleans are INTEGER 0/1; every table is STRICT.

-- ---------------------------------------------------------------- accounts

CREATE TABLE users (
    id            TEXT PRIMARY KEY,
    display_name  TEXT NOT NULL,
    email         TEXT,                       -- lower-cased; optional, never used to link OIDC
    is_admin      INTEGER NOT NULL DEFAULT 0,
    all_libraries INTEGER NOT NULL DEFAULT 0, -- 1 = access to every library, present and future
    disabled      INTEGER NOT NULL DEFAULT 0,
    created_at    INTEGER NOT NULL,
    updated_at    INTEGER NOT NULL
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
-- again is reuse and revokes the session.
CREATE TABLE sessions (
    id                 TEXT PRIMARY KEY,
    device_id          TEXT NOT NULL UNIQUE REFERENCES devices(id) ON DELETE CASCADE,
    user_id            TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    access_hash        BLOB NOT NULL UNIQUE,
    access_expires_at  INTEGER NOT NULL,
    refresh_hash       BLOB NOT NULL UNIQUE,
    refresh_expires_at INTEGER NOT NULL,
    prev_refresh_hash  BLOB UNIQUE,
    created_at         INTEGER NOT NULL,
    rotated_at         INTEGER NOT NULL
) STRICT;
CREATE INDEX sessions_user ON sessions(user_id);

-- A sign-in in flight through the OIDC broker. Row lives a few minutes.
-- state: sent to the IdP. login_code_hash: set after the IdP callback, the
-- one-time code handed to the client's redirect URI and redeemed with the
-- client's PKCE verifier.
CREATE TABLE oidc_flows (
    state_hash        BLOB PRIMARY KEY,
    nonce             TEXT NOT NULL,
    idp_verifier      TEXT NOT NULL,   -- cuemarkd's PKCE verifier toward the IdP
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

CREATE TABLE libraries (
    id         TEXT PRIMARY KEY,
    name       TEXT NOT NULL UNIQUE,
    kind       TEXT NOT NULL CHECK (kind IN ('movies', 'shows', 'youtube')),
    created_at INTEGER NOT NULL,
    updated_at INTEGER NOT NULL
) STRICT;

-- root names a media root configured on both cuemarkd and the worker
-- (CUEMARKD_MEDIA_ROOTS); path is relative to it ('.' for the whole root).
CREATE TABLE library_folders (
    id         TEXT PRIMARY KEY,
    library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    root       TEXT NOT NULL,
    path       TEXT NOT NULL,
    UNIQUE (root, path)
) STRICT;
CREATE INDEX library_folders_library ON library_folders(library_id);

CREATE TABLE user_library_access (
    user_id    TEXT NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    library_id TEXT NOT NULL REFERENCES libraries(id) ON DELETE CASCADE,
    PRIMARY KEY (user_id, library_id)
) STRICT, WITHOUT ROWID;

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
-- are files on cuemarkd's data volume: artwork/<id[0:2]>/<id>-{s,m,l}.jpg.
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
    created_at    INTEGER NOT NULL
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

-- ---------------------------------------------------------------- search

-- One full-text index over items and people. Maintained by the library
-- package inside the same transaction as the write (no triggers).
CREATE VIRTUAL TABLE search_index USING fts5(
    title,
    original_title,
    overview,
    people,                 -- names credited on the item, space-joined
    ref_id UNINDEXED,       -- items.id or people.id
    ref_kind UNINDEXED,     -- item kind, or 'person'
    library_id UNINDEXED,   -- '' for people
    tokenize = 'unicode61 remove_diacritics 2',
    prefix = '2 3'
);

-- Maps an item or person id to its search_index rowid, so a rewrite of one
-- row is a rowid lookup instead of a scan of the FTS table's UNINDEXED
-- ref_id column. Kept in step by the library package.
CREATE TABLE search_refs (
    ref_id TEXT PRIMARY KEY,
    doc_id INTEGER NOT NULL UNIQUE
) STRICT, WITHOUT ROWID;
