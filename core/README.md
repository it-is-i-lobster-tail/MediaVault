# core

What every MediaVault product runs on.

| Package | What it holds |
| --- | --- |
| `auth` | Accounts, sign-in (OIDC through Keycloak or any issuer, email codes, passkeys, TV pairing), devices, sessions and rotating tokens, setup code, rate limits, library-access grants. Exposes `Principal`. |
| `passkey` | The only importer of the WebAuthn library; `passkeytest` is a software authenticator for tests and the CLI. User verification is required at registration and sign-in: a passkey registered without it is refused at sign-in and has to be registered again (nothing migrates it). |
| `mail` | The SMTP sender of sign-in codes; `mailtest` is a fake relay. |
| `db` | Opens SQLite or PostgreSQL 18, migrations, the Postgres query rewriter, the single-writer gate (`db.Tx`), the search change feed's writes (`db.RecordSearchChange`: a write that changes searchable text records a change in the same transaction), copy between the databases, post-quantum TLS to Postgres. |
| `vault` | The encrypted object format (MVOB v1: 128-byte preamble, AES-256-GCM chunks of 64 KiB under HKDF-SHA384 window keys) and the MVWK v1 wraps of DEKs under library KEKs and of KEKs under the root wrapping key. Standard library only; `README.md` there is the byte-level specification, `testdata/vectors` its shared test vectors. |
| `api` | `core.yaml`: the core API (sign-in, the account, its devices, setup) at `/core/v1`, which every app generates its sign-in client from. |
| `authapi` | Serves `core.yaml` (`coregen` is its generated code): every sign-in method, refresh, `/me`, devices, setup claim, and `/.well-known/apple-app-site-association`. |
| `httpapi` | The HTTP host every API mounts on: request ids, access log, security headers, rate limits, bearer authentication by route class (derived from each spec's `security`), body caps and deadlines, strict bodies, `application/problem+json` errors. Products bring their generated server and an error mapper. |
| `frontdoor` | The strict TLS front door (HAProxy on OpenSSL 3.5): the only listener clients reach. |
| `cmd/mediavault` | The one server: mounts the core API, video, the audio API and the web app on one listener and checks audio's bearer tokens against `auth` in-process. Its other commands (`user`, `backup`, `restore`, `version`, `healthcheck`) are the video server's (`video/servercmd`). The composition root, so the only part of core that imports the products. |
| `deploy` | `docker/mediavault.Dockerfile` (the server image, with the web app's build) `compose/` (one machine with Docker Compose) and `chart/mediavault` (the Helm chart; its tests are in `video/deploy/test`). |

These came from the video service and keep its rules: see
`video/CLAUDE.md` (Dependencies, Trust boundary, Data conventions,
Sign-in methods, Tokens). The schema in `db/migrations` still holds the
video tables too; they move out when the audio services join the same
account directory.

Search runs no SQL: every product searches its own in-memory index
(`shared/search`), built from its tables at start-up and kept current by
`shared/search/feed` from the `search_changes` rows that writes record in
their own transaction, so it is one query path on SQLite and PostgreSQL
alike. `db/searchchanges_structure_test.go` reads the products' source
for writes to the tables the indexes are built from that record no
change.

Which directories belong on fast storage, and how much of it a server
needs (the search indexes' memory included, measured), is in
`docs/storage-layout.md`.

Tests run with the video suite: `make -C video test`.
