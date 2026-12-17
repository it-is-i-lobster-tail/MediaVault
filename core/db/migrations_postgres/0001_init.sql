-- The MediaVault schema for Postgres. The same tables, columns and
-- indexes as migrations/0001_init.sql, in Postgres's types:
--   ids and other text are TEXT COLLATE "C", so text compares and sorts by
--   byte, as SQLite's BINARY collation does (keyset cursors depend on it);
--   integers (times in unix milliseconds, booleans 0/1) are BIGINT, as
--   SQLite's INTEGER is 64-bit; REAL is DOUBLE PRECISION; BLOB is BYTEA;
--   foreign keys are DEFERRABLE (checked at once, as SQLite's are, unless
--   a transaction defers them: a restore copies children before parents).
-- The queries are SQLite's (sqlc compiles them against migrations/); the
-- functions below give Postgres the SQLite functions they use, for those
-- uses only. Never write a '?' in this directory: the connector reads every
-- statement as SQLite text, where '?' is a parameter.

-- ---------------------------------------------------------------- SQLite functions

-- The strings of a JSON array, as SQLite's json_each(x) gives them in its
-- value column. The connector renames json_each( to cm_json_each(, since
-- Postgres has a json_each of its own (for objects). Postgres text cannot
-- hold NUL, so an escaped one (from an id a request made up) becomes
-- U+FFFD: such a value matches no stored id either way.
CREATE FUNCTION cm_json_each(j text) RETURNS TABLE (value text)
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$ SELECT json_array_elements_text(replace(j, '\u0000', '\ufffd')::json) $$;

-- instr(s, sub): the 1-based character position of sub in s, 0 if absent.
CREATE FUNCTION instr(s text, sub text) RETURNS bigint
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$ SELECT strpos(s, sub)::bigint $$;

-- json_extract(j, '$.a.b') for a path of object keys, as text.
CREATE FUNCTION json_extract(j text, path text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$ SELECT (j::jsonb) #>> string_to_array(substr(path, 3), '.') $$;

-- ifnull(a, b): coalesce of two.
CREATE FUNCTION ifnull(a anycompatible, b anycompatible) RETURNS anycompatible
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$ SELECT COALESCE(a, b) $$;

-- group_concat(x, sep): the non-NULL values joined by sep; NULL when there
-- are none.
CREATE FUNCTION cm_group_concat_step(acc text, val text, sep text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$ SELECT CASE WHEN val IS NULL THEN acc WHEN acc IS NULL THEN val ELSE acc || sep || val END $$;
CREATE AGGREGATE group_concat(text, text) (SFUNC = cm_group_concat_step, STYPE = text);

-- printf(fmt, n, ...) for the conversions cuemarkd's sort keys use: %d and
-- %f with an optional 0 flag, width and precision, and %%. A NULL argument
-- prints as 0, as in SQLite. The browse indexes below are built on it, so
-- it is IMMUTABLE.
CREATE FUNCTION printf(fmt text, VARIADIC args numeric[]) RETURNS text
LANGUAGE plpgsql IMMUTABLE PARALLEL SAFE
AS $$
DECLARE
    out   text := '';
    i     int := 1;
    n     int := length(fmt);
    argi  int := 1;
    m     text[];
    width int;
    prec  int;
    v     numeric;
    s     text;
BEGIN
    WHILE i <= n LOOP
        IF substr(fmt, i, 1) <> '%' THEN
            out := out || substr(fmt, i, 1);
            i := i + 1;
            CONTINUE;
        END IF;
        m := regexp_match(substr(fmt, i), '^(%(0?)([0-9]*)(\.([0-9]+))?([df%]))');
        IF m IS NULL THEN
            RAISE EXCEPTION 'printf: unsupported conversion in %', fmt;
        END IF;
        i := i + length(m[1]);
        IF m[6] = '%' THEN
            out := out || '%';
            CONTINUE;
        END IF;
        v := COALESCE(args[argi], 0);
        argi := argi + 1;
        width := COALESCE(NULLIF(m[3], '')::int, 0);
        IF m[6] = 'd' THEN
            s := trunc(abs(v))::text;
        ELSE
            s := round(abs(v), COALESCE(m[5]::int, 6))::text;
        END IF;
        IF m[2] = '0' THEN
            s := lpad(s, greatest(width - (CASE WHEN v < 0 THEN 1 ELSE 0 END), length(s)), '0');
            IF v < 0 THEN s := '-' || s; END IF;
        ELSE
            IF v < 0 THEN s := '-' || s; END IF;
            s := lpad(s, greatest(width, length(s)), ' ');
        END IF;
        out := out || s;
    END LOOP;
    RETURN out;
END
$$;

-- SET search_path: index builds run with a search_path of pg_catalog
-- only, and this overload calls the one above.
CREATE FUNCTION printf(fmt text, a double precision) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE SET search_path FROM CURRENT
AS $$ SELECT printf(fmt, VARIADIC ARRAY[a::numeric]) $$;

-- ---------------------------------------------------------------- accounts

CREATE TABLE users (
    id            TEXT COLLATE "C" PRIMARY KEY,
    display_name  TEXT COLLATE "C" NOT NULL,
    email         TEXT COLLATE "C",
    is_admin      BIGINT NOT NULL DEFAULT 0,
    all_libraries BIGINT NOT NULL DEFAULT 0,
    disabled      BIGINT NOT NULL DEFAULT 0,
    created_at    BIGINT NOT NULL,
    updated_at    BIGINT NOT NULL,
    may_download  BIGINT NOT NULL DEFAULT 1  -- may create download grants
);
CREATE UNIQUE INDEX users_email ON users(email) WHERE email IS NOT NULL;

CREATE TABLE oidc_links (
    issuer     TEXT COLLATE "C" NOT NULL,
    subject    TEXT COLLATE "C" NOT NULL,
    user_id    TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    created_at BIGINT NOT NULL,
    PRIMARY KEY (issuer, subject)
);
CREATE INDEX oidc_links_user ON oidc_links(user_id);

CREATE TABLE devices (
    id           TEXT COLLATE "C" PRIMARY KEY,
    user_id      TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    name         TEXT COLLATE "C" NOT NULL,
    platform     TEXT COLLATE "C" NOT NULL,
    app_version  TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at   BIGINT NOT NULL,
    last_seen_at BIGINT NOT NULL,
    last_ip      TEXT COLLATE "C" NOT NULL DEFAULT ''
);
CREATE INDEX devices_user ON devices(user_id);

CREATE TABLE sessions (
    id                 TEXT COLLATE "C" PRIMARY KEY,
    device_id          TEXT COLLATE "C" NOT NULL UNIQUE REFERENCES devices(id) ON DELETE CASCADE DEFERRABLE,
    user_id            TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    access_hash        BYTEA NOT NULL UNIQUE,
    access_expires_at  BIGINT NOT NULL,
    refresh_hash       BYTEA NOT NULL UNIQUE,
    refresh_expires_at BIGINT NOT NULL,
    prev_refresh_hash  BYTEA UNIQUE,
    created_at         BIGINT NOT NULL,
    rotated_at         BIGINT NOT NULL,
    sign_in_method     TEXT COLLATE "C" NOT NULL DEFAULT 'oidc' -- a session started by pairing may not approve another pairing
        CHECK (sign_in_method IN ('oidc', 'email', 'passkey', 'pairing'))
);
CREATE INDEX sessions_user ON sessions(user_id);

CREATE TABLE oidc_flows (
    state_hash        BYTEA PRIMARY KEY,
    nonce             TEXT COLLATE "C" NOT NULL,
    idp_verifier      TEXT COLLATE "C" NOT NULL,
    client_redirect   TEXT COLLATE "C" NOT NULL,
    client_state      TEXT COLLATE "C" NOT NULL,
    client_challenge  TEXT COLLATE "C" NOT NULL,
    device_name       TEXT COLLATE "C" NOT NULL,
    device_platform   TEXT COLLATE "C" NOT NULL,
    app_version       TEXT COLLATE "C" NOT NULL DEFAULT '',
    device_id         TEXT COLLATE "C" NOT NULL DEFAULT '',
    login_code_hash   BYTEA UNIQUE,
    user_id           TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    expires_at        BIGINT NOT NULL
);

CREATE TABLE setup_codes (
    id         BIGINT PRIMARY KEY CHECK (id = 1),
    code_hash  BYTEA NOT NULL,
    expires_at BIGINT NOT NULL,
    attempts   BIGINT NOT NULL DEFAULT 0
);

-- ---------------------------------------------------------------- libraries

CREATE TABLE libraries (
    id         TEXT COLLATE "C" PRIMARY KEY,
    name       TEXT COLLATE "C" NOT NULL UNIQUE,
    kind       TEXT COLLATE "C" NOT NULL CHECK (kind IN ('movies', 'shows', 'youtube')),
    created_at BIGINT NOT NULL,
    updated_at BIGINT NOT NULL
);

CREATE TABLE library_folders (
    id         TEXT COLLATE "C" PRIMARY KEY,
    library_id TEXT COLLATE "C" NOT NULL REFERENCES libraries(id) ON DELETE CASCADE DEFERRABLE,
    root       TEXT COLLATE "C" NOT NULL,
    path       TEXT COLLATE "C" NOT NULL,
    UNIQUE (root, path)
);
CREATE INDEX library_folders_library ON library_folders(library_id);

CREATE TABLE user_library_access (
    user_id    TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    library_id TEXT COLLATE "C" NOT NULL REFERENCES libraries(id) ON DELETE CASCADE DEFERRABLE,
    PRIMARY KEY (user_id, library_id)
);

-- ---------------------------------------------------------------- items

CREATE TABLE items (
    id               TEXT COLLATE "C" PRIMARY KEY,
    library_id       TEXT COLLATE "C" NOT NULL REFERENCES libraries(id) ON DELETE CASCADE DEFERRABLE,
    kind             TEXT COLLATE "C" NOT NULL CHECK (kind IN ('movie','series','season','episode','video','channel','extra')),
    parent_id        TEXT COLLATE "C" REFERENCES items(id) ON DELETE CASCADE DEFERRABLE,
    series_id        TEXT COLLATE "C" REFERENCES items(id) ON DELETE CASCADE DEFERRABLE,
    scan_key         TEXT COLLATE "C" NOT NULL,
    title            TEXT COLLATE "C" NOT NULL,
    sort_title       TEXT COLLATE "C" NOT NULL,
    original_title   TEXT COLLATE "C",
    overview         TEXT COLLATE "C",
    tagline          TEXT COLLATE "C",
    year             BIGINT,
    premiered        TEXT COLLATE "C",
    ended            TEXT COLLATE "C",
    runtime_ms       BIGINT,
    official_rating  TEXT COLLATE "C",
    community_rating DOUBLE PRECISION,
    season_number    BIGINT,
    index_number     BIGINT,
    index_number_end BIGINT,
    extra_kind       TEXT COLLATE "C",
    external_ids     TEXT COLLATE "C" NOT NULL DEFAULT '{}',
    child_count      BIGINT NOT NULL DEFAULT 0,
    added_at         BIGINT NOT NULL,
    updated_at       BIGINT NOT NULL,
    UNIQUE (library_id, kind, scan_key)
);
-- The browse indexes, on the same expressions as SQLite's (see
-- migrations/0001_init.sql and internal/library/items_query.go).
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

CREATE TABLE media_files (
    id               TEXT COLLATE "C" PRIMARY KEY,
    library_id       TEXT COLLATE "C" NOT NULL REFERENCES libraries(id) ON DELETE CASCADE DEFERRABLE,
    folder_id        TEXT COLLATE "C" NOT NULL REFERENCES library_folders(id) ON DELETE CASCADE DEFERRABLE,
    item_id          TEXT COLLATE "C" REFERENCES items(id) ON DELETE SET NULL DEFERRABLE,
    rel_path         TEXT COLLATE "C" NOT NULL,
    file_key         TEXT COLLATE "C" NOT NULL,
    size             BIGINT NOT NULL,
    mtime            BIGINT NOT NULL,
    version_name     TEXT COLLATE "C" NOT NULL DEFAULT '',
    part_index       BIGINT NOT NULL DEFAULT 0,
    container        TEXT COLLATE "C",
    duration_ms      BIGINT,
    bit_rate         BIGINT,
    probe            TEXT COLLATE "C",
    probe_error      TEXT COLLATE "C",
    probe_error_code TEXT COLLATE "C",
    probed_at        BIGINT,
    missing_since    BIGINT,
    added_at         BIGINT NOT NULL,
    UNIQUE (folder_id, rel_path)
);
CREATE INDEX media_files_item ON media_files(item_id, version_name, part_index);
CREATE INDEX media_files_key ON media_files(library_id, file_key);

CREATE TABLE subtitles (
    id            TEXT COLLATE "C" PRIMARY KEY,
    media_file_id TEXT COLLATE "C" NOT NULL REFERENCES media_files(id) ON DELETE CASCADE DEFERRABLE,
    rel_path      TEXT COLLATE "C" NOT NULL,
    format        TEXT COLLATE "C" NOT NULL,
    language      TEXT COLLATE "C",
    title         TEXT COLLATE "C",
    forced        BIGINT NOT NULL DEFAULT 0,
    sdh           BIGINT NOT NULL DEFAULT 0,
    is_default    BIGINT NOT NULL DEFAULT 0,
    UNIQUE (media_file_id, rel_path)
);

CREATE TABLE people (
    id        TEXT COLLATE "C" PRIMARY KEY,
    name      TEXT COLLATE "C" NOT NULL,
    name_key  TEXT COLLATE "C" NOT NULL UNIQUE,
    sort_name TEXT COLLATE "C" NOT NULL
);
CREATE INDEX people_sort ON people(sort_name, id);

CREATE TABLE item_people (
    item_id   TEXT COLLATE "C" NOT NULL REFERENCES items(id) ON DELETE CASCADE DEFERRABLE,
    person_id TEXT COLLATE "C" NOT NULL REFERENCES people(id) ON DELETE CASCADE DEFERRABLE,
    role      TEXT COLLATE "C" NOT NULL CHECK (role IN ('actor','director','writer','producer','creator','guest')),
    character TEXT COLLATE "C" NOT NULL DEFAULT '',
    position  BIGINT NOT NULL DEFAULT 0,
    PRIMARY KEY (item_id, person_id, role, character)
);
CREATE INDEX item_people_person ON item_people(person_id);

CREATE TABLE genres (
    id       TEXT COLLATE "C" PRIMARY KEY,
    name     TEXT COLLATE "C" NOT NULL,
    name_key TEXT COLLATE "C" NOT NULL UNIQUE
);
CREATE TABLE item_genres (
    item_id  TEXT COLLATE "C" NOT NULL REFERENCES items(id) ON DELETE CASCADE DEFERRABLE,
    genre_id TEXT COLLATE "C" NOT NULL REFERENCES genres(id) ON DELETE CASCADE DEFERRABLE,
    PRIMARY KEY (item_id, genre_id)
);
CREATE INDEX item_genres_genre ON item_genres(genre_id);

CREATE TABLE studios (
    id       TEXT COLLATE "C" PRIMARY KEY,
    name     TEXT COLLATE "C" NOT NULL,
    name_key TEXT COLLATE "C" NOT NULL UNIQUE
);
CREATE TABLE item_studios (
    item_id   TEXT COLLATE "C" NOT NULL REFERENCES items(id) ON DELETE CASCADE DEFERRABLE,
    studio_id TEXT COLLATE "C" NOT NULL REFERENCES studios(id) ON DELETE CASCADE DEFERRABLE,
    PRIMARY KEY (item_id, studio_id)
);
CREATE INDEX item_studios_studio ON item_studios(studio_id);

CREATE TABLE artwork (
    id         TEXT COLLATE "C" PRIMARY KEY,
    item_id    TEXT COLLATE "C" REFERENCES items(id) ON DELETE CASCADE DEFERRABLE,
    person_id  TEXT COLLATE "C" REFERENCES people(id) ON DELETE CASCADE DEFERRABLE,
    kind       TEXT COLLATE "C" NOT NULL CHECK (kind IN ('poster','backdrop','thumb','logo','photo')),
    source     TEXT COLLATE "C" NOT NULL,
    etag       TEXT COLLATE "C" NOT NULL,
    width      BIGINT NOT NULL,
    height     BIGINT NOT NULL,
    updated_at BIGINT NOT NULL,
    CHECK ((item_id IS NULL) <> (person_id IS NULL))
);
CREATE UNIQUE INDEX artwork_item_kind ON artwork(item_id, kind) WHERE item_id IS NOT NULL;
CREATE UNIQUE INDEX artwork_person ON artwork(person_id) WHERE person_id IS NOT NULL;

-- ---------------------------------------------------------------- user data

CREATE TABLE user_data (
    user_id        TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    item_id        TEXT COLLATE "C" NOT NULL REFERENCES items(id) ON DELETE CASCADE DEFERRABLE,
    played         BIGINT NOT NULL DEFAULT 0,
    play_count     BIGINT NOT NULL DEFAULT 0,
    favourite      BIGINT NOT NULL DEFAULT 0,
    favourited_at  BIGINT,
    position_ms    BIGINT NOT NULL DEFAULT 0,
    last_played_at BIGINT,
    updated_at     BIGINT NOT NULL,
    progress_at    BIGINT, -- effective time of the last applied played-state change; an older offline change is not applied
    PRIMARY KEY (user_id, item_id)
);
CREATE INDEX user_data_resume ON user_data(user_id, last_played_at DESC) WHERE position_ms > 0;
CREATE INDEX user_data_favourite ON user_data(user_id, item_id) WHERE favourite = 1;

-- ---------------------------------------------------------------- scans

CREATE TABLE scans (
    id            TEXT COLLATE "C" PRIMARY KEY,
    library_id    TEXT COLLATE "C" NOT NULL REFERENCES libraries(id) ON DELETE CASCADE DEFERRABLE,
    state         TEXT COLLATE "C" NOT NULL CHECK (state IN ('queued','running','done','failed','cancelled')),
    started_at    BIGINT,
    finished_at   BIGINT,
    files_seen    BIGINT NOT NULL DEFAULT 0,
    files_added   BIGINT NOT NULL DEFAULT 0,
    files_changed BIGINT NOT NULL DEFAULT 0,
    files_removed BIGINT NOT NULL DEFAULT 0,
    items_added   BIGINT NOT NULL DEFAULT 0,
    items_removed BIGINT NOT NULL DEFAULT 0,
    error         TEXT COLLATE "C",
    created_at    BIGINT NOT NULL,
    triggered_by  TEXT COLLATE "C" NOT NULL DEFAULT 'manual' -- what started it: an admin, the file watcher or the scan schedule
        CHECK (triggered_by IN ('manual', 'watch', 'schedule'))
);
CREATE INDEX scans_library ON scans(library_id, created_at DESC);

-- id is SQLite's INTEGER PRIMARY KEY: assigned in insertion order.
CREATE TABLE scan_entries (
    id       BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,
    scan_id  TEXT COLLATE "C" NOT NULL REFERENCES scans(id) ON DELETE CASCADE DEFERRABLE,
    severity TEXT COLLATE "C" NOT NULL CHECK (severity IN ('info','warning','error')),
    code     TEXT COLLATE "C" NOT NULL,
    rel_path TEXT COLLATE "C" NOT NULL,
    message  TEXT COLLATE "C" NOT NULL
);
CREATE INDEX scan_entries_scan ON scan_entries(scan_id, id);

-- ---------------------------------------------------------------- search

-- SQLite's FTS5 table, as a table with a tsvector. rowid is the FTS5
-- rowid (search_refs.doc_id), under the same name so statements that
-- address a row by it read alike. terms is computed by cuemarkd, not by a
-- Postgres text search configuration, so it tokenizes as the FTS5 table's
-- unicode61 tokenizer does whatever the server's locale (db.SearchTerms):
-- words of letters and digits, lower-cased, Latin diacritics removed;
-- weighted A for the titles, B for people, D for the overview.
CREATE TABLE search_index (
    rowid          BIGINT PRIMARY KEY,
    title          TEXT COLLATE "C" NOT NULL DEFAULT '',
    original_title TEXT COLLATE "C" NOT NULL DEFAULT '',
    overview       TEXT COLLATE "C" NOT NULL DEFAULT '',
    people         TEXT COLLATE "C" NOT NULL DEFAULT '',
    ref_id         TEXT COLLATE "C" NOT NULL,
    ref_kind       TEXT COLLATE "C" NOT NULL,
    library_id     TEXT COLLATE "C" NOT NULL,
    terms          tsvector NOT NULL
);
CREATE INDEX search_index_terms ON search_index USING gin (terms);

CREATE TABLE search_refs (
    ref_id TEXT COLLATE "C" PRIMARY KEY,
    doc_id BIGINT NOT NULL UNIQUE
);

-- Play sessions and the keyframe cache.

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
    gop_bytes     BYTEA, -- bytes of each keyframe interval (unsigned varints); the variant's BANDWIDTH is measured from it
    PRIMARY KEY (media_file_id, stream)
);

-- Sign-in without OIDC.



CREATE TABLE email_codes (
    request_hash BYTEA PRIMARY KEY,
    email        TEXT COLLATE "C" NOT NULL,
    code_hmac    BYTEA NOT NULL,
    attempts     BIGINT NOT NULL DEFAULT 0,
    dead         BIGINT NOT NULL DEFAULT 0 CHECK (dead IN (0, 1)),
    created_at   BIGINT NOT NULL,
    expires_at   BIGINT NOT NULL
);
CREATE INDEX email_codes_email ON email_codes(email, created_at);
CREATE INDEX email_codes_created ON email_codes(created_at);
CREATE INDEX email_codes_expires ON email_codes(expires_at);

CREATE TABLE passkeys (
    id                 TEXT COLLATE "C" PRIMARY KEY,
    user_id            TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    credential_id      BYTEA NOT NULL UNIQUE,
    public_key         BYTEA NOT NULL,
    name               TEXT COLLATE "C" NOT NULL,
    aaguid             BYTEA NOT NULL,
    sign_count         BIGINT NOT NULL DEFAULT 0,
    transports         TEXT COLLATE "C" NOT NULL DEFAULT '',
    attestation_format TEXT COLLATE "C" NOT NULL DEFAULT '',
    user_verified      BIGINT NOT NULL DEFAULT 0,
    backup_eligible    BIGINT NOT NULL DEFAULT 0,
    backup_state       BIGINT NOT NULL DEFAULT 0,
    created_at         BIGINT NOT NULL,
    last_used_at       BIGINT
);
CREATE INDEX passkeys_user ON passkeys(user_id);

CREATE TABLE passkey_ceremonies (
    id         TEXT COLLATE "C" PRIMARY KEY,
    kind       TEXT COLLATE "C" NOT NULL CHECK (kind IN ('register', 'login')),
    user_id    TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    state      BYTEA NOT NULL,
    requester  TEXT COLLATE "C" NOT NULL DEFAULT '',
    created_at BIGINT NOT NULL,
    expires_at BIGINT NOT NULL
);
CREATE INDEX passkey_ceremonies_expires ON passkey_ceremonies(expires_at);
CREATE INDEX passkey_ceremonies_requester ON passkey_ceremonies(requester, expires_at);

CREATE TABLE pairings (
    id               TEXT COLLATE "C" PRIMARY KEY,
    device_code_hash BYTEA NOT NULL UNIQUE,
    user_code_hmac   BYTEA NOT NULL UNIQUE,
    device_name      TEXT COLLATE "C" NOT NULL,
    device_platform  TEXT COLLATE "C" NOT NULL,
    app_version      TEXT COLLATE "C" NOT NULL DEFAULT '',
    requested_ip     TEXT COLLATE "C" NOT NULL DEFAULT '',
    requester        TEXT COLLATE "C" NOT NULL DEFAULT '',
    state            TEXT COLLATE "C" NOT NULL CHECK (state IN ('pending', 'approved', 'denied')),
    user_id          TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,
    created_at       BIGINT NOT NULL,
    expires_at       BIGINT NOT NULL,
    last_poll_at     BIGINT NOT NULL DEFAULT 0
);
CREATE INDEX pairings_expires ON pairings(expires_at);
CREATE INDEX pairings_requester ON pairings(requester, expires_at);

-- Download grants; see
-- migrations/0001_init.sql for what each column means.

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
