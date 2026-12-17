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

-- ------------------------------------------- music, audiobooks, podcasts

-- More of SQLite's functions, for the music, audiobook and podcast queries.

-- hex(b): upper-case hexadecimal of a blob.
CREATE FUNCTION hex(b bytea) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$ SELECT upper(encode(b, 'hex')) $$;

-- group_concat(x): joined by commas.
CREATE FUNCTION cm_group_concat_comma(acc text, val text) RETURNS text
LANGUAGE sql IMMUTABLE PARALLEL SAFE
AS $$ SELECT cm_group_concat_step(acc, val, ',') $$;
CREATE AGGREGATE group_concat(text) (SFUNC = cm_group_concat_comma, STYPE = text);

-- neptone_fold(s): Unicode simple lower-casing, the function the SQLite
-- connection registers from Go (shared/audiocore.Fold).
CREATE FUNCTION neptone_fold(s text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$ SELECT lower(s COLLATE pg_c_utf8) $$;

-- Full-text search for music, audiobooks and podcasts. SQLite has FTS5
-- tables kept by triggers; here the same triggers keep a tsvector. Its
-- words are made as db.SearchTerms makes them (the queries' words come
-- from that function): lower-cased, combining accents and the diacritics
-- of Latin letters removed, split at anything that is not a letter or a
-- digit, whatever the server's locale. Positions are kept, so a phrase
-- matches as a phrase.
CREATE FUNCTION mv_search_fold(t text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$ SELECT translate(regexp_replace(lower(t COLLATE pg_c_utf8), '[\u0300-\u036f]', '', 'g'),
    'àáâãäåāăąǎǟǡǻȁȃȧạảấầẩẫậắằẳẵặçćĉċčďđèéêëēĕėęěȅȇȩẹẻẽếềểễệĝğġģǧǵĥħȟìíîïĩīĭįıǐȉȋịỉĵǰķǩĺļľŀłñńņňŉǹòóôõöøōŏőơǒǫǭǿȍȏȫȭȯȱọỏốồổỗộớờởỡợŕŗřȑȓśŝşšșſţťŧțùúûüũūŭůűųưǔǖǘǚǜȕȗụủứừửữựŵýÿŷȳỳỵỷỹźżž',
    'aaaaaaaaaaaaaaaaaaaaaaaaaaaacccccddeeeeeeeeeeeeeeeeeeeegggggghhhiiiiiiiiiiiiiijjkklllllnnnnnnoooooooooooooooooooooooooooooooorrrrrssssssttttuuuuuuuuuuuuuuuuuuuuuuuuuwyyyyyyyyzzz') $$;

CREATE FUNCTION mv_search_vector(t text) RETURNS tsvector
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE
AS $$ SELECT coalesce(string_agg(quote_literal(w) || ':' || least(n, 16383), ' ' ORDER BY n), '')::tsvector
    FROM regexp_split_to_table(mv_search_fold(t) COLLATE pg_c_utf8, '[^[:alnum:]]+') WITH ORDINALITY AS x(w, n)
    WHERE w <> '' $$;


-- Music, audiobooks and podcasts. Accounts and devices are the core ones
-- (users, devices); rows a user or device owns go with it.
-- Ids are 32 hex characters; times are unix seconds, or nanoseconds in
-- columns named *_ns.

-- Shared by music, audiobooks and podcasts: libraries (named in the
-- configuration), grants, manifest scans, the audit log, idempotency keys.
CREATE TABLE audio_libraries(id TEXT COLLATE "C" PRIMARY KEY);
CREATE TABLE grants(account_id TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,library_id TEXT COLLATE "C" REFERENCES audio_libraries(id) DEFERRABLE,PRIMARY KEY(account_id,library_id));
CREATE TABLE audio_scans(library_id TEXT COLLATE "C" PRIMARY KEY REFERENCES audio_libraries(id) DEFERRABLE,generation BIGINT NOT NULL,digest TEXT COLLATE "C" NOT NULL,accepted_ns BIGINT NOT NULL,files BIGINT NOT NULL,errors BIGINT NOT NULL, media_kind TEXT COLLATE "C" NOT NULL DEFAULT 'audiobook' CHECK(media_kind IN ('audiobook','music')));
CREATE TABLE audit(id TEXT COLLATE "C" PRIMARY KEY,actor TEXT COLLATE "C" NOT NULL,operation TEXT COLLATE "C" NOT NULL,target TEXT COLLATE "C" NOT NULL,created BIGINT NOT NULL);
CREATE TABLE removal_approvals(library_id TEXT COLLATE "C" PRIMARY KEY REFERENCES audio_libraries(id) DEFERRABLE,digest TEXT COLLATE "C" NOT NULL);
CREATE TABLE idempotency(account_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,key TEXT COLLATE "C" NOT NULL,fingerprint TEXT COLLATE "C" NOT NULL,status BIGINT NOT NULL,etag TEXT COLLATE "C" NOT NULL,location TEXT COLLATE "C" NOT NULL,content_type TEXT COLLATE "C" NOT NULL,body BYTEA NOT NULL,created_ns BIGINT NOT NULL,PRIMARY KEY(account_id,key));
CREATE INDEX idempotency_by_age ON idempotency(created_ns);
CREATE INDEX audit_by_time ON audit(created DESC, id DESC);
CREATE TABLE server_keys(name TEXT COLLATE "C" PRIMARY KEY,key BYTEA NOT NULL,created_ns BIGINT NOT NULL);
CREATE TABLE creation_keys(account_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,key TEXT COLLATE "C" NOT NULL,fingerprint TEXT COLLATE "C" NOT NULL,module TEXT COLLATE "C" NOT NULL,object_id TEXT COLLATE "C" NOT NULL,PRIMARY KEY(account_id,key));

-- Audiobooks.
CREATE TABLE books(id TEXT COLLATE "C" PRIMARY KEY,library_id TEXT COLLATE "C" NOT NULL REFERENCES audio_libraries(id) DEFERRABLE,title TEXT COLLATE "C" NOT NULL,author TEXT COLLATE "C" NOT NULL,narrator TEXT COLLATE "C" NOT NULL,series TEXT COLLATE "C" NOT NULL,available BIGINT NOT NULL DEFAULT 1, artwork TEXT COLLATE "C" NOT NULL DEFAULT '', added_ns BIGINT NOT NULL DEFAULT 0);
CREATE INDEX books_by_library ON books(library_id,id);
CREATE TABLE book_search(id TEXT COLLATE "C" PRIMARY KEY,terms tsvector NOT NULL);
CREATE INDEX book_search_terms ON book_search USING gin (terms);
CREATE FUNCTION book_search_sync() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP <> 'INSERT' THEN DELETE FROM book_search WHERE id=old.id; END IF;
 IF TG_OP <> 'DELETE' THEN
  INSERT INTO book_search VALUES(new.id,mv_search_vector(new.title||' '||new.author||' '||new.narrator||' '||new.series));
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER book_search_sync AFTER INSERT OR DELETE OR UPDATE OF title,author,narrator,series ON books FOR EACH ROW EXECUTE FUNCTION book_search_sync();
CREATE TABLE tracks(id TEXT COLLATE "C" PRIMARY KEY,book_id TEXT COLLATE "C" NOT NULL REFERENCES books DEFERRABLE,path TEXT COLLATE "C" NOT NULL,digest TEXT COLLATE "C" NOT NULL,size BIGINT NOT NULL,mtime_ns BIGINT NOT NULL,duration_ms BIGINT NOT NULL,codec TEXT COLLATE "C" NOT NULL,ordinal BIGINT NOT NULL,chapters BYTEA NOT NULL,available BIGINT NOT NULL DEFAULT 1);
CREATE INDEX tracks_by_book ON tracks(book_id,ordinal);
CREATE TABLE progress(account_id TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,book_id TEXT COLLATE "C" REFERENCES books DEFERRABLE,track_id TEXT COLLATE "C" NOT NULL REFERENCES tracks DEFERRABLE,position_ms BIGINT NOT NULL,media_revision TEXT COLLATE "C" NOT NULL,completed BIGINT NOT NULL,revision TEXT COLLATE "C" NOT NULL,updated BIGINT NOT NULL,PRIMARY KEY(account_id,book_id));
CREATE TABLE bookmarks(id TEXT COLLATE "C" PRIMARY KEY,account_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,book_id TEXT COLLATE "C" NOT NULL REFERENCES books DEFERRABLE,track_id TEXT COLLATE "C" NOT NULL REFERENCES tracks DEFERRABLE,position_ms BIGINT NOT NULL,media_revision TEXT COLLATE "C" NOT NULL,label TEXT COLLATE "C" NOT NULL, created_seq BIGINT NOT NULL DEFAULT 0);
CREATE INDEX books_by_artwork ON books(artwork) WHERE artwork<>'';
CREATE INDEX books_by_added ON books(library_id,added_ns);
CREATE INDEX progress_by_account ON progress(account_id,updated);
CREATE INDEX bookmarks_by_account ON bookmarks(account_id,book_id);
CREATE TABLE book_changes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,library_id TEXT COLLATE "C" NOT NULL,account_id TEXT COLLATE "C" NOT NULL,kind TEXT COLLATE "C" NOT NULL,item_id TEXT COLLATE "C" NOT NULL,at_ns BIGINT NOT NULL);
CREATE INDEX book_changes_by_key ON book_changes(library_id,account_id,kind,item_id);
CREATE INDEX book_changes_by_time ON book_changes(at_ns);
CREATE TABLE book_changes_feed(id BIGINT PRIMARY KEY CHECK(id=1),pruned_through BIGINT NOT NULL);
INSERT INTO book_changes_feed VALUES(1,0);
CREATE TABLE book_scans(library_id TEXT COLLATE "C" PRIMARY KEY,overflow BIGINT NOT NULL,error_codes TEXT COLLATE "C" NOT NULL);

-- Podcasts.
CREATE TABLE podcast_shows(id TEXT COLLATE "C" PRIMARY KEY, source TEXT COLLATE "C" NOT NULL UNIQUE, library TEXT COLLATE "C" NOT NULL REFERENCES audio_libraries(id) DEFERRABLE, title TEXT COLLATE "C" NOT NULL, publisher TEXT COLLATE "C" NOT NULL, generation BIGINT NOT NULL DEFAULT 0, refreshed BIGINT NOT NULL DEFAULT 0, artwork TEXT COLLATE "C" NOT NULL DEFAULT '');
CREATE TABLE podcast_episodes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,id TEXT COLLATE "C" NOT NULL UNIQUE,show_id TEXT COLLATE "C" NOT NULL REFERENCES podcast_shows DEFERRABLE, source_key TEXT COLLATE "C" NOT NULL, title TEXT COLLATE "C" NOT NULL, notes TEXT COLLATE "C" NOT NULL,published TEXT COLLATE "C" NOT NULL,seen_generation BIGINT NOT NULL,status TEXT COLLATE "C" NOT NULL,current_edition TEXT COLLATE "C", artwork TEXT COLLATE "C" NOT NULL DEFAULT '', added_ns BIGINT NOT NULL DEFAULT 0, UNIQUE(show_id,source_key));
CREATE INDEX podcast_episodes_show ON podcast_episodes(show_id,seq);
CREATE TABLE podcast_blobs(library TEXT COLLATE "C" REFERENCES audio_libraries(id) DEFERRABLE,digest TEXT COLLATE "C",size BIGINT NOT NULL,mtime BIGINT NOT NULL,present BIGINT NOT NULL,PRIMARY KEY(library,digest));
CREATE TABLE podcast_editions(id TEXT COLLATE "C" PRIMARY KEY,episode TEXT COLLATE "C" NOT NULL REFERENCES podcast_episodes(id) DEFERRABLE,digest TEXT COLLATE "C" NOT NULL,codec TEXT COLLATE "C" NOT NULL,duration BIGINT NOT NULL,UNIQUE(episode,digest));
CREATE INDEX podcast_editions_blob ON podcast_editions(digest);
CREATE TABLE podcast_receipts(source TEXT COLLATE "C" NOT NULL,batch TEXT COLLATE "C" NOT NULL,generation BIGINT NOT NULL,report_digest TEXT COLLATE "C" NOT NULL,committed BIGINT NOT NULL,PRIMARY KEY(source,batch));
CREATE TABLE podcast_reservation_uses(source TEXT COLLATE "C" NOT NULL,reservation TEXT COLLATE "C" NOT NULL,PRIMARY KEY(source,reservation));
CREATE TABLE podcast_follows(account TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,show_id TEXT COLLATE "C" REFERENCES podcast_shows DEFERRABLE,after_seq BIGINT NOT NULL,PRIMARY KEY(account,show_id));
CREATE TABLE podcast_states(account TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,episode TEXT COLLATE "C" REFERENCES podcast_episodes(id) DEFERRABLE,read BIGINT NOT NULL DEFAULT 0,pin BIGINT NOT NULL DEFAULT 0,played BIGINT NOT NULL DEFAULT 0,played_at BIGINT NOT NULL DEFAULT 0,PRIMARY KEY(account,episode));
CREATE TABLE podcast_progress(account TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,episode TEXT COLLATE "C" REFERENCES podcast_episodes(id) DEFERRABLE,edition TEXT COLLATE "C" NOT NULL REFERENCES podcast_editions DEFERRABLE,position BIGINT NOT NULL,completed BIGINT NOT NULL,revision TEXT COLLATE "C" NOT NULL,updated BIGINT NOT NULL,PRIMARY KEY(account,episode));
CREATE TABLE podcast_queue(account TEXT COLLATE "C" REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,episode TEXT COLLATE "C" REFERENCES podcast_episodes(id) DEFERRABLE,ordinal BIGINT NOT NULL,PRIMARY KEY(account,episode),UNIQUE(account,ordinal));
CREATE TABLE podcast_queue_revisions(account TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,revision TEXT COLLATE "C" NOT NULL, updated BIGINT NOT NULL DEFAULT 0);
CREATE TABLE podcast_bookmarks(id TEXT COLLATE "C" PRIMARY KEY,account TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,episode TEXT COLLATE "C" NOT NULL REFERENCES podcast_episodes(id) DEFERRABLE,edition TEXT COLLATE "C" NOT NULL REFERENCES podcast_editions DEFERRABLE,position BIGINT NOT NULL,label TEXT COLLATE "C" NOT NULL, created_seq BIGINT NOT NULL DEFAULT 0);
CREATE INDEX podcast_shows_artwork ON podcast_shows(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_artwork ON podcast_episodes(artwork) WHERE artwork<>'';
CREATE INDEX podcast_episodes_added ON podcast_episodes(added_ns);
CREATE INDEX podcast_progress_account ON podcast_progress(account,updated);
CREATE TABLE podcast_changes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,library_id TEXT COLLATE "C" NOT NULL,account_id TEXT COLLATE "C" NOT NULL,kind TEXT COLLATE "C" NOT NULL,item_id TEXT COLLATE "C" NOT NULL,at_ns BIGINT NOT NULL);
CREATE INDEX podcast_changes_by_key ON podcast_changes(library_id,account_id,kind,item_id);
CREATE INDEX podcast_changes_by_account ON podcast_changes(account_id,kind,item_id);
CREATE INDEX podcast_changes_by_time ON podcast_changes(at_ns);
CREATE TABLE podcast_changes_feed(id BIGINT PRIMARY KEY CHECK(id=1),pruned_through BIGINT NOT NULL);
INSERT INTO podcast_changes_feed VALUES(1,0);
CREATE TABLE podcast_search(id TEXT COLLATE "C" PRIMARY KEY,kind TEXT COLLATE "C" NOT NULL,terms tsvector NOT NULL);
CREATE INDEX podcast_search_terms ON podcast_search USING gin (terms);
CREATE FUNCTION podcast_search_show_sync() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP <> 'INSERT' THEN DELETE FROM podcast_search WHERE id=old.id; END IF;
 IF TG_OP <> 'DELETE' THEN
  INSERT INTO podcast_search VALUES(new.id,'show',mv_search_vector(new.title||' '||new.publisher));
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER podcast_search_show_sync AFTER INSERT OR DELETE OR UPDATE OF title,publisher ON podcast_shows FOR EACH ROW EXECUTE FUNCTION podcast_search_show_sync();
CREATE FUNCTION podcast_search_episode_sync() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP <> 'INSERT' THEN DELETE FROM podcast_search WHERE id=old.id; END IF;
 IF TG_OP <> 'DELETE' THEN
  INSERT INTO podcast_search VALUES(new.id,'episode',mv_search_vector(new.title));
 END IF;
 RETURN NULL;
END $$;
CREATE TRIGGER podcast_search_episode_sync AFTER INSERT OR DELETE OR UPDATE OF title ON podcast_episodes FOR EACH ROW EXECUTE FUNCTION podcast_search_episode_sync();

-- Music.
CREATE TABLE music_scans(library_id TEXT COLLATE "C" PRIMARY KEY REFERENCES audio_libraries(id) DEFERRABLE,generation BIGINT NOT NULL,digest TEXT COLLATE "C" NOT NULL,accepted_ns BIGINT NOT NULL,files BIGINT NOT NULL,errors BIGINT NOT NULL, overflow BIGINT NOT NULL DEFAULT 0, error_codes TEXT COLLATE "C" NOT NULL DEFAULT '{}', unapproved_removed BIGINT NOT NULL DEFAULT 0, peak_tracks BIGINT NOT NULL DEFAULT 0);
CREATE TABLE music_artists(id TEXT COLLATE "C" PRIMARY KEY,name TEXT COLLATE "C" NOT NULL,sort_name TEXT COLLATE "C" NOT NULL,mbid TEXT COLLATE "C" NOT NULL,added_ns BIGINT NOT NULL,shuffle BIGINT NOT NULL);
CREATE TABLE music_albums(id TEXT COLLATE "C" PRIMARY KEY,library_id TEXT COLLATE "C" NOT NULL REFERENCES audio_libraries(id) DEFERRABLE,title TEXT COLLATE "C" NOT NULL,sort_title TEXT COLLATE "C" NOT NULL,artist_id TEXT COLLATE "C" NOT NULL REFERENCES music_artists DEFERRABLE,
 compilation BIGINT NOT NULL,year BIGINT NOT NULL,original_year BIGINT NOT NULL,mb_release TEXT COLLATE "C" NOT NULL,mb_release_group TEXT COLLATE "C" NOT NULL,rg_gain DOUBLE PRECISION,rg_peak DOUBLE PRECISION,artwork TEXT COLLATE "C" NOT NULL,
 disc_count BIGINT NOT NULL,track_count BIGINT NOT NULL,duration_ms BIGINT NOT NULL,added_ns BIGINT NOT NULL,available BIGINT NOT NULL,shuffle BIGINT NOT NULL,fp TEXT COLLATE "C" NOT NULL);
CREATE INDEX music_albums_by_library ON music_albums(library_id,available);
CREATE INDEX music_albums_by_artist ON music_albums(artist_id);
CREATE TABLE music_tracks(id TEXT COLLATE "C" PRIMARY KEY,library_id TEXT COLLATE "C" NOT NULL REFERENCES audio_libraries(id) DEFERRABLE,album_id TEXT COLLATE "C" NOT NULL REFERENCES music_albums DEFERRABLE,title TEXT COLLATE "C" NOT NULL,sort_title TEXT COLLATE "C" NOT NULL,artist_sort TEXT COLLATE "C" NOT NULL,
 disc BIGINT NOT NULL,number BIGINT NOT NULL,year BIGINT NOT NULL,compilation BIGINT NOT NULL,mb_recording TEXT COLLATE "C" NOT NULL,mb_track TEXT COLLATE "C" NOT NULL,mb_release TEXT COLLATE "C" NOT NULL,mb_artists TEXT COLLATE "C" NOT NULL,
 rg_track_gain DOUBLE PRECISION,rg_track_peak DOUBLE PRECISION,rg_album_gain DOUBLE PRECISION,rg_album_peak DOUBLE PRECISION,artwork TEXT COLLATE "C" NOT NULL,
 version TEXT COLLATE "C" NOT NULL,path TEXT COLLATE "C" NOT NULL,size BIGINT NOT NULL,mtime_ns BIGINT NOT NULL,codec TEXT COLLATE "C" NOT NULL,container TEXT COLLATE "C" NOT NULL,bitrate_kbps BIGINT NOT NULL,sample_rate BIGINT NOT NULL,
 bit_depth BIGINT NOT NULL,channels BIGINT NOT NULL,lossless BIGINT NOT NULL,duration_ms BIGINT NOT NULL,
 added_ns BIGINT NOT NULL,available BIGINT NOT NULL,vanished_ns BIGINT NOT NULL,unmatched BIGINT NOT NULL,shuffle BIGINT NOT NULL,fp TEXT COLLATE "C" NOT NULL);
CREATE INDEX music_tracks_by_library ON music_tracks(library_id,available);
CREATE INDEX music_tracks_by_album ON music_tracks(album_id,disc,number);
CREATE INDEX music_tracks_by_recording ON music_tracks(library_id,mb_recording);
CREATE TABLE music_files(library_id TEXT COLLATE "C" NOT NULL REFERENCES audio_libraries(id) DEFERRABLE,path TEXT COLLATE "C" NOT NULL,digest TEXT COLLATE "C" NOT NULL,track_id TEXT COLLATE "C" NOT NULL REFERENCES music_tracks DEFERRABLE,size BIGINT NOT NULL,mtime_ns BIGINT NOT NULL,
 codec TEXT COLLATE "C" NOT NULL,container TEXT COLLATE "C" NOT NULL,bitrate_kbps BIGINT NOT NULL,sample_rate BIGINT NOT NULL,bit_depth BIGINT NOT NULL,channels BIGINT NOT NULL,lossless BIGINT NOT NULL,duration_ms BIGINT NOT NULL,
 PRIMARY KEY(library_id,path));
CREATE INDEX music_files_by_track ON music_files(track_id);
CREATE TABLE music_track_artists(track_id TEXT COLLATE "C" NOT NULL REFERENCES music_tracks DEFERRABLE,ordinal BIGINT NOT NULL,artist_id TEXT COLLATE "C" NOT NULL REFERENCES music_artists DEFERRABLE,PRIMARY KEY(track_id,ordinal));
CREATE INDEX music_track_artists_by_artist ON music_track_artists(artist_id);
CREATE TABLE music_genres(id TEXT COLLATE "C" PRIMARY KEY,name TEXT COLLATE "C" NOT NULL);
CREATE TABLE music_track_genres(track_id TEXT COLLATE "C" NOT NULL REFERENCES music_tracks DEFERRABLE,genre_id TEXT COLLATE "C" NOT NULL REFERENCES music_genres DEFERRABLE,PRIMARY KEY(track_id,genre_id));
CREATE INDEX music_track_genres_by_genre ON music_track_genres(genre_id);
CREATE TABLE music_changes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,library_id TEXT COLLATE "C" NOT NULL,kind TEXT COLLATE "C" NOT NULL,item_id TEXT COLLATE "C" NOT NULL,generation BIGINT NOT NULL,at_ns BIGINT NOT NULL, account_id TEXT COLLATE "C" NOT NULL DEFAULT '');
CREATE INDEX music_changes_by_library ON music_changes(library_id,seq);
CREATE TABLE music_feed(id BIGINT PRIMARY KEY CHECK(id=1),pruned_through BIGINT NOT NULL);
INSERT INTO music_feed VALUES(1,0);
CREATE TABLE music_playlists(id TEXT COLLATE "C" PRIMARY KEY,account_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,name TEXT COLLATE "C" NOT NULL,description TEXT COLLATE "C" NOT NULL,revision TEXT COLLATE "C" NOT NULL,created_ns BIGINT NOT NULL,updated_ns BIGINT NOT NULL);
CREATE INDEX music_playlists_by_account ON music_playlists(account_id);
CREATE TABLE music_playlist_entries(id TEXT COLLATE "C" PRIMARY KEY,playlist_id TEXT COLLATE "C" NOT NULL REFERENCES music_playlists ON DELETE CASCADE DEFERRABLE,ordinal BIGINT NOT NULL,track_id TEXT COLLATE "C" NOT NULL REFERENCES music_tracks DEFERRABLE,added_ns BIGINT NOT NULL);
CREATE INDEX music_playlist_entries_by_playlist ON music_playlist_entries(playlist_id,ordinal);
CREATE INDEX music_playlist_entries_by_track ON music_playlist_entries(track_id);
CREATE TABLE music_favourites(account_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,kind TEXT COLLATE "C" NOT NULL CHECK(kind IN ('artist','album','music_track')),item_id TEXT COLLATE "C" NOT NULL,created_ns BIGINT NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE INDEX music_favourites_recent ON music_favourites(account_id,created_ns);
CREATE TABLE music_ratings(account_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,kind TEXT COLLATE "C" NOT NULL CHECK(kind IN ('album','music_track')),item_id TEXT COLLATE "C" NOT NULL,rating BIGINT NOT NULL CHECK(rating BETWEEN 1 AND 5),updated_ns BIGINT NOT NULL,PRIMARY KEY(account_id,kind,item_id));
CREATE TABLE music_queues(account_id TEXT COLLATE "C" PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,revision TEXT COLLATE "C" NOT NULL,state TEXT COLLATE "C" NOT NULL,updated_ns BIGINT NOT NULL,device_id TEXT COLLATE "C" NOT NULL);
CREATE TABLE music_plays(account_id TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,play_id TEXT COLLATE "C" NOT NULL,track_id TEXT COLLATE "C" NOT NULL REFERENCES music_tracks DEFERRABLE,started_ns BIGINT NOT NULL,played_ms BIGINT NOT NULL,completed BIGINT NOT NULL,fingerprint TEXT COLLATE "C" NOT NULL,received_ns BIGINT NOT NULL,PRIMARY KEY(account_id,play_id));
CREATE INDEX music_plays_recent ON music_plays(account_id,started_ns);
-- music_search is addressed by (kind, id) here; music_search_rows, which maps
-- those to FTS5 rowids on SQLite, stays empty.
CREATE TABLE music_search(kind TEXT COLLATE "C" NOT NULL,id TEXT COLLATE "C" NOT NULL,name TEXT COLLATE "C" NOT NULL,extra TEXT COLLATE "C" NOT NULL,terms tsvector,PRIMARY KEY(kind,id));
CREATE INDEX music_search_terms ON music_search USING gin (terms);
CREATE FUNCTION music_search_terms() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 new.terms := mv_search_vector(new.name||' '||new.extra);
 RETURN new;
END $$;
CREATE TRIGGER music_search_terms BEFORE INSERT OR UPDATE ON music_search FOR EACH ROW EXECUTE FUNCTION music_search_terms();
CREATE TABLE music_search_rows(kind TEXT COLLATE "C" NOT NULL,id TEXT COLLATE "C" NOT NULL,"row" BIGINT NOT NULL,PRIMARY KEY(kind,id));
CREATE TABLE music_genre_stats(library_id TEXT COLLATE "C" NOT NULL,genre_id TEXT COLLATE "C" NOT NULL,album_count BIGINT NOT NULL,track_count BIGINT NOT NULL,PRIMARY KEY(library_id,genre_id));
CREATE TABLE music_artist_stats(library_id TEXT COLLATE "C" NOT NULL,artist_id TEXT COLLATE "C" NOT NULL,album_count BIGINT NOT NULL,track_count BIGINT NOT NULL,
 artwork TEXT COLLATE "C" NOT NULL,artwork_year BIGINT NOT NULL,artwork_album TEXT COLLATE "C" NOT NULL,PRIMARY KEY(library_id,artist_id));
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
CREATE TABLE transcode_sources(digest TEXT COLLATE "C" PRIMARY KEY,info TEXT COLLATE "C" NOT NULL,probed_ns BIGINT NOT NULL);
CREATE TABLE transcode_jobs(key TEXT COLLATE "C" PRIMARY KEY,kind TEXT COLLATE "C" NOT NULL,media_id TEXT COLLATE "C" NOT NULL,account TEXT COLLATE "C" NOT NULL,profile TEXT COLLATE "C" NOT NULL,source_digest TEXT COLLATE "C" NOT NULL,priority BIGINT NOT NULL,created_ns BIGINT NOT NULL);
CREATE TABLE audio_downloads(id TEXT COLLATE "C" PRIMARY KEY,account TEXT COLLATE "C" NOT NULL REFERENCES users(id) ON DELETE CASCADE DEFERRABLE,device TEXT COLLATE "C" NOT NULL REFERENCES devices(id) ON DELETE CASCADE DEFERRABLE,kind TEXT COLLATE "C" NOT NULL,item_id TEXT COLLATE "C" NOT NULL,
 profile TEXT COLLATE "C" NOT NULL,state TEXT COLLATE "C" NOT NULL,revision TEXT COLLATE "C" NOT NULL,created_ns BIGINT NOT NULL,updated_ns BIGINT NOT NULL);
CREATE INDEX audio_downloads_by_device ON audio_downloads(device,kind,item_id,profile);
CREATE INDEX audio_downloads_by_account ON audio_downloads(account,created_ns);
CREATE TABLE download_files(id TEXT COLLATE "C" PRIMARY KEY,download_id TEXT COLLATE "C" NOT NULL REFERENCES audio_downloads(id) ON DELETE CASCADE DEFERRABLE,ordinal BIGINT NOT NULL,kind TEXT COLLATE "C" NOT NULL,
 media_kind TEXT COLLATE "C" NOT NULL,item_id TEXT COLLATE "C" NOT NULL,library_id TEXT COLLATE "C" NOT NULL,source_digest TEXT COLLATE "C" NOT NULL,profile TEXT COLLATE "C" NOT NULL,codec TEXT COLLATE "C" NOT NULL,container TEXT COLLATE "C" NOT NULL,
 mime TEXT COLLATE "C" NOT NULL,bitrate_kbps BIGINT NOT NULL,estimated_bytes BIGINT NOT NULL,cache_key TEXT COLLATE "C" NOT NULL,
 state TEXT COLLATE "C" NOT NULL CHECK(state IN ('queued','transcoding','ready','failed','stale')),failure_code TEXT COLLATE "C" NOT NULL DEFAULT '',bytes BIGINT NOT NULL DEFAULT 0,
 sha256 TEXT COLLATE "C" NOT NULL DEFAULT '',confirmed_ns BIGINT NOT NULL DEFAULT 0, edition_id TEXT COLLATE "C" NOT NULL DEFAULT '',UNIQUE(download_id,ordinal));
CREATE INDEX download_files_by_key ON download_files(cache_key);
CREATE TABLE transcode_policy(id BIGINT PRIMARY KEY CHECK(id=1),revision TEXT COLLATE "C" NOT NULL,body TEXT COLLATE "C" NOT NULL);

-- ----------------------------------------------------- search change feed

-- See the SQLite schema. seq comes from an identity sequence, which hands
-- out numbers at insert, not at commit: the feeder allows for a lower
-- number committing after a higher one.
CREATE TABLE search_changes(seq BIGINT GENERATED BY DEFAULT AS IDENTITY PRIMARY KEY,index_name TEXT COLLATE "C" NOT NULL,kind TEXT COLLATE "C" NOT NULL,ref_id TEXT COLLATE "C" NOT NULL,at BIGINT NOT NULL);
CREATE INDEX search_changes_by_at ON search_changes(at);
