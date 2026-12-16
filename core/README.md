# core

What every MediaVault product runs on.

| Package | What it holds |
| --- | --- |
| `auth` | Accounts, sign-in (OIDC through Keycloak or any issuer, email codes, passkeys, TV pairing), devices, sessions and rotating tokens, setup code, rate limits, library-access grants. Exposes `Principal`. |
| `passkey` | The only importer of the WebAuthn library; `passkeytest` is a software authenticator for tests and the CLI. |
| `mail` | The SMTP sender of sign-in codes; `mailtest` is a fake relay. |
| `db` | Opens SQLite or PostgreSQL 18, migrations, the Postgres query rewriter, the single-writer gate (`db.Tx`), post-quantum TLS to Postgres. |
| `introspect` | The token check: the video server answers it on a private listener, the audio services ask it. Standard library only. |
| `frontdoor` | The strict TLS front door (HAProxy on OpenSSL 3.5): the only listener clients reach. |

These came from the video server (CueMarkD) and keep its rules: see
`video/CLAUDE.md` (Dependencies, Trust boundary, Data conventions,
Sign-in methods, Tokens). The schema in `db/migrations` still holds the
video tables too; they move out when the audio services join the same
account directory.

Tests run with the video suite: `make -C video test`.
