-- cuemarkd schema, phase 6: sign-in without OIDC, and what started a scan.
-- The sign-in tables follow below.

-- What started a scan: an admin (manual), the file watcher (watch) or the
-- scan schedule (schedule). Scans recorded before this migration were all
-- started by an admin.
ALTER TABLE scans ADD COLUMN triggered_by TEXT NOT NULL DEFAULT 'manual'
    CHECK (triggered_by IN ('manual', 'watch', 'schedule'));

-- ---------------------------------------------------------------- sign-in

-- Who signed a session in: an OIDC exchange, an email code, a passkey or a
-- pairing approved on another device. Sessions from before this migration
-- all came from OIDC, the only sign-in there was. A session started by
-- pairing may not approve another pairing.
ALTER TABLE sessions ADD COLUMN sign_in_method TEXT NOT NULL DEFAULT 'oidc'
    CHECK (sign_in_method IN ('oidc', 'email', 'passkey', 'pairing'));

-- Email sign-in codes, one row per start. A start answers with a request
-- id (32 random bytes) that only its caller learns; the row is keyed by
-- its SHA-256, so a verify must present the id, and nobody without it can
-- read, burn or replace the code. A row is written for every start that is
-- not past a ceiling, whether or not the address belongs to an account
-- (then code_hmac is random bytes that no code matches), so that start and
-- verify do the same work either way. The code (8 digits) is stored only
-- as HMAC-SHA256 under the server's auth key: a plain hash of 8 digits is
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
-- HMAC-SHA256 (auth key) of the normalised 8-character code a person types.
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
