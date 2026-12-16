-- cuemarkd schema, phase 6, for Postgres: sign-in without OIDC, and what
-- started a scan. See migrations/0003_signin.sql for what each column means.

ALTER TABLE scans ADD COLUMN triggered_by TEXT COLLATE "C" NOT NULL DEFAULT 'manual'
    CHECK (triggered_by IN ('manual', 'watch', 'schedule'));

ALTER TABLE sessions ADD COLUMN sign_in_method TEXT COLLATE "C" NOT NULL DEFAULT 'oidc'
    CHECK (sign_in_method IN ('oidc', 'email', 'passkey', 'pairing'));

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
