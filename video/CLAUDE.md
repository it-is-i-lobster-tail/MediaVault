# MediaVault

The product is MediaVault; this is its video service. It runs inside the one
server binary, `mediavault` (`core/cmd/mediavault`).

A Go video server with its own API, built for one future native SwiftUI app
(iOS, iPadOS, macOS, tvOS). No Jellyfin compatibility, no web app. Admin is the
CLI and the admin API. Copy behaviour from other servers if useful, never code
(Jellyfin is GPL-2.0).

Three binaries run it:

| Binary | Role |
| --- | --- |
| `../core/cmd/mediavault` | The server: users, libraries, metadata, the API, direct-play bytes. `mediavault serve`, plus local admin subcommands (`servercmd`) such as `mediavault user create --admin`. |
| `cmd/mediavault-media` | The media worker. The only process that opens media files with ffprobe/ffmpeg. No database, no secrets, no outbound network. |
| `cmd/mediavaultctl` | The CLI: admin commands and the scripted test client that stands in for the app. Talks only to the public API. |

## Rules

### Dependencies
Direct runtime dependencies are a closed list. Adding one needs the owner's
say-so; do not run `go get` for anything else.

- `modernc.org/sqlite` (pure Go; the build never needs cgo: `CGO_ENABLED=0`)
- `github.com/jackc/pgx/v5` (pure Go; the PostgreSQL driver, added at the
  owner's request for Postgres 18 support; imported only by `core/db`,
  through its `stdlib` package and `pgconn` for error codes)
- `github.com/coreos/go-oidc/v3`, `golang.org/x/oauth2`
- `golang.org/x/time/rate`
- `github.com/oapi-codegen/runtime` (support code for the generated API)
- `github.com/go-webauthn/webauthn` (in use since phase 6, imported only by
  `core/passkey`; neither it nor the modules it brought may be imported
  anywhere else, and `mediavaultctl` depends on none of them: structural tests
  in `core/passkey` and `internal/ctl` check both, deriving "the modules
  it brought" from `go list -deps` (the modules `core/passkey` builds
  with that no other package's direct external imports pull in), always
  joined with a fixed list that includes `golang.org/x/crypto`)

Everything else is the standard library: `net/http` ServeMux for routing,
`log/slog`, `encoding/xml`, `encoding/json`, `net/smtp`, `os.Root`. No Go media
or image library: pixels and containers are the worker's ffmpeg's job. Tests
use the standard `testing` package only (no testify).

Build tools are `tool` lines in go.mod and run as `go tool sqlc`,
`go tool oapi-codegen`, `go tool staticcheck`, `go tool govulncheck`.

### Trust boundary
- Media files are untrusted. Only `mediavault-media` parses them. `mediavault` may
  `stat`, list directories, read small sidecar text files (NFO, info.json,
  subtitles) with a size cap, and stream bytes for direct play; it never
  decodes media or images.
- Every file access goes through `os.Root` opened on a configured media root or
  the data directory. No path from a request is ever joined by hand. Files are
  addressed by ID in the API, never by path.
- ffmpeg/ffprobe arguments are built as a fixed `[]string` from typed options
  and allowlists. No request text reaches an argument. Inputs are passed as
  `file:/absolute/path` with `-protocol_whitelist file`. Never a shell.
- Routes are deny by default. A route is public only if the OpenAPI spec marks
  it `security: []`; a test walks every route and fails on any unauthenticated
  access outside that list.
- No passwords anywhere. Tokens are 32 random bytes from `crypto/rand`, stored
  only as SHA-256 hashes, compared in constant time. No JWTs for MediaVault's own
  tokens. No account token ever appears in a URL.
- No special trust for local addresses. `X-Forwarded-For` is honoured only from
  `MEDIAVAULT_TRUSTED_PROXIES`; one from any other peer is ignored and logs
  a warning naming the variable (at most once an hour, never the header's
  value). The chart refuses an Ingress without `server.trustedProxies`
  unless `server.allowUntrustedProxy: true`.
- Outbound connections from MediaVault: the worker, the OIDC issuer, the SMTP
  relay (email sign-in codes), and the Postgres server when configured.
  Nothing else.

### Data conventions
- IDs are random UUIDv4 strings. Times are unix milliseconds (`int64`) in the
  database and the API. Durations are milliseconds.
- Every list endpoint is paged with an opaque cursor (base64url of a keyset,
  never an offset) and a `limit`.
- Errors are `application/problem+json` (RFC 9457) with a stable machine
  `code` field.
- The schema lives in `core/db/migrations/NNNN_name.sql`, numbered without
  gaps, embedded in the binary. Never edit a migration that has shipped; add a
  new one. Until v0.1 is tagged, `0001_init.sql` may still be edited.
- Two databases, chosen by `MEDIAVAULT_DATABASE`: SQLite (the default, the
  file in the data directory) and PostgreSQL 18 (`MEDIAVAULT_POSTGRES_URL_FILE`).
  Every migration has a Postgres twin of the same name in
  `core/db/migrations_postgres/` (a test checks the names match); a new
  migration needs both. The Postgres schema keeps SQLite's shapes: text
  `COLLATE "C"` (byte order, like SQLite's BINARY), `BIGINT` integers,
  booleans as 0/1 integers, `BYTEA` blobs, foreign keys `DEFERRABLE`, and
  same-named functions for what the queries use of SQLite's (`instr`,
  `printf`, `group_concat`, `json_extract`, `ifnull`). Never write `?` in
  a Postgres migration.
- There is one query set, written in SQLite's dialect for sqlc. On Postgres
  the connector in `core/db/postgres.go` rewrites only spelling (`?`,
  `?NNN`, `@name` to `$N`; the types `INTEGER` to `BIGINT` and `BLOB`
  to `BYTEA`, only where they are types: in a `CAST`, a column's type in
  `CREATE TABLE` (`ALTER TABLE` is left alone: nothing uses it), so a column or alias named
  `integer` or `blob` stays; `x'..'` blob literals; `json_each` to
  `cm_json_each`; each statement's rewrite is cached, bounded) and maps booleans
  in results to 0/1; parameters are numbered as SQLite numbers them (a
  plain `?` after `?1` is argument 2) and a pointer argument is its value
  or NULL. Write queries both databases read the same way:
  `ON CONFLICT DO NOTHING`, not `INSERT OR IGNORE`; `CASE`, not scalar
  `MAX(a, b)`; `COUNT(col)` or `CASE`, not arithmetic on comparisons;
  `CAST(param AS INTEGER)` where a bare parameter's type is ambiguous;
  an explicit `ORDER BY` for every order a caller relies on (NULLs sort
  first in SQLite and last in Postgres: order by `x IS NOT NULL, x`).
  Search has no SQL of its own, so it is one path on both databases:
  see Search below.
- On Postgres a failed statement ends the transaction: code never carries
  on in a transaction after a statement failed (a retry inside one uses a
  savepoint, as pair start's user-code retry does), tests included.
- The link to Postgres is post-quantum when the server allows: every TLS
  handshake offers the hybrid ML-KEM groups first (`core/db/pqc.go`
  sets them explicitly, whatever Go's defaults or GODEBUG say), the
  server logs the agreed group at start-up, and
  `MEDIAVAULT_POSTGRES_PQC=require` refuses any connection, plain text
  included, that did not agree one (checked on every new connection).
  `TestPostgresPQC` proves it against a TLS Postgres 18 named by
  `MEDIAVAULT_TEST_POSTGRES_TLS_URL` (sslmode=require, a superuser: it
  changes `ssl_groups`).
- SQL is plain `.sql` files compiled by sqlc. `auth`, `library` and
  `playback` each have a `sqlc.yaml` and `queries/*.sql` and generate into
  `authdb` / `librarydb` / `playbackdb`; all read the one schema directory,
  so after a migration regenerate all three:
  `go tool sqlc generate -f internal/<pkg>/sqlc.yaml`. CI fails on stale
  generated code. No ORM, no SQL built by string concatenation from request
  values (dynamic filters use fixed fragments and bound parameters).
- The data directory is 0700; the database and its -wal/-shm files are 0600;
  artwork directories 0700 and files 0600, set explicitly whatever the umask.
- SQLite has one writer. Every write runs in `db.Tx`, which takes the
  database's in-process writer gate (first come, first served), then
  `BEGIN IMMEDIATE`, and holds the gate until the commit, so the process's
  writers take turns instead of racing on SQLite's busy handler; reads use
  the pool and run in parallel. No package begins a transaction or writes
  outside one (`core/db/writers_structure_test.go` reads the source).
  Keep write transactions short; never hold one across a worker call or file
  I/O, and never call `db.Tx`, or anything that writes, inside one: the gate
  is not re-entrant. `busy_timeout` (5 s) is only for another process
  (an admin subcommand beside the server). Best-effort "last seen" writes on hot read paths
  (auth's device touch, play-session media and API touches) use `db.TryTx`
  with a 250 ms wait and are skipped when the gate is busy. A panic in a Tx
  callback rolls back before the gate is released. Migrations read the
  history and apply each step in one Tx, so concurrent opens of a fresh
  file agree. On Postgres the gate stays, and each write Tx also takes a
  transaction-level advisory lock (`pg_advisory_xact_lock`, keyed by the
  schema) with a 5 s `lock_timeout`, so writers in other processes (a
  second server, an admin subcommand) take turns as well; the
  timeout and the lock are one round trip, and a lock not had in time is
  `db.ErrWriterLockTimeout`. Postgres connections live at most 30 min
  and the server ends a session idle in a transaction for 60 s
  (`idle_in_transaction_session_timeout`); there is no
  `statement_timeout` (a context deadline bounds a query). The pool
  pings a connection before reuse when it has been idle over a second or
  the server has sent it something unasked (a socket peek), so after a
  restart dead connections are dropped, not handed out. A migration step
  that waits out the lock timeout (a reader of the previous release)
  fails, says so, and applies at the next start. The failure-path tests
  are in `core/db/pgfail_test.go`; the restart one needs a Postgres
  container of its own (`MEDIAVAULT_TEST_POSTGRES_RESTART_URL`,
  `MEDIAVAULT_TEST_POSTGRES_RESTART_CONTAINER`).

### API
- `api/video.yaml` (OpenAPI 3.0) is the source of truth, written before the
  code. `go generate ./internal/api/...` produces `internal/api/apigen`
  (strict server interface, models, and the client `mediavaultctl` uses). Never edit
  generated files. Apple's swift-openapi-generator must be able to consume the
  spec, so keep it to plain 3.0 features: no `oneOf` without a discriminator,
  no `anyOf`, named schemas for every object, an `operationId` on every
  operation.
- JSON field names are `snake_case`. Enumerations are lower-case strings.
- Request bodies are strict: an undefined member is a 400 (`strictBody`).
  An optional body (`required: false`) may be absent, meaning all defaults.

### Code
- Go 1.26. `gofmt`, `go vet` and `go tool staticcheck ./...` clean, tests
  included; fix findings, never add lint-ignore directives. `make build` is
  the reproducible build (CI compares two builds byte for byte).
- Errors wrap with `%w` and carry context; handlers map domain errors to
  problem responses in one place. Log with `slog`, never log tokens, codes or
  secrets.
- `context.Context` is the first parameter of anything that does I/O.
- Packages depend downward only (see the map); no package imports `api`.
- Comments say why, not what. Exported identifiers have doc comments.

### Testing
- `go test ./...` must pass without network access and without a GPU. Tests
  that need ffmpeg/ffprobe skip when the binaries are missing.
- The suite runs on both databases: with `MEDIAVAULT_TEST_POSTGRES_URL` set
  (a `postgres://` URL to a Postgres 18 the tests may create schemas in),
  `db.OpenMemory`, `db.OpenTest` and the e2e suite's binaries each get a
  fresh schema, dropped afterwards; unset, everything is SQLite. Tests
  about SQLite itself (file modes, PRAGMAs, query plans) stay SQLite or skip on Postgres. Both runs must pass before
  a merge.
- Security behaviour has a test that fails if it regresses: the route access
  matrix (anonymous, user without library access, user, admin), token rotation
  and reuse, path-escape attempts, golden files for every ffmpeg argument list,
  fuzz targets for the naming parser, NFO and info.json readers.
- The fixture library is generated (`go run ./tools/fixtures -out <dir>`),
  never committed. End-to-end tests (`test/e2e`) drive the real binaries
  through `mediavaultctl` flows against it, with a fake OIDC issuer and a fake
  SMTP relay (`core/mail/mailtest`) in the test process.
- Skips are for the environment only (no ffmpeg, `-short`, not Linux, running
  as root). A known-bad case is fixed, or documented as by design and turned
  into an assertion of the designed behaviour; no `BUG:` skips. A naming row
  the parser deliberately reads another way is marked `ambiguous=`.

## Package map

```
api/video.yaml             the API spec
cmd/mediavault-media  cmd/mediavaultctl
servercmd/       the server's command line (serve, user, keys, version,
                 healthcheck); core/cmd/mediavault gives it serve
internal/
  config/        env-based configuration for all three binaries
  (auth, passkey, mail and db live in ../core: core/auth, core/passkey,
  core/mail, core/db; the rest of this map is video/internal)
  db/            open SQLite or Postgres, migrations, the Postgres query
                 rewriter, the search change feed's table
                 (RecordSearchChange), copy between databases (no
                 queries of its own)
  auth/          users, OIDC broker, email codes, passkeys, pairing, devices,
                 sessions and tokens, setup code, rate limits, library-access
                 grants; exposes Principal
  passkey/       the only importer of the WebAuthn library: registration and
                 assertion ceremonies; its types stay inside
  passkey/passkeytest/  a software authenticator (stdlib only) for tests and
                 for mediavaultctl, labelled as a test client's, not a real one
  mail/          the SMTP sender of sign-in codes (net/smtp, bounded queue)
  mail/mailtest/ fake SMTP relay for tests
  watch/         file watcher (inotify on Linux, polling) and scheduled scans
  library/       libraries and folders, items, people/genres/studios, artwork
                 rows, user data and progress, search, home; read side is
                 access-filtered, write side is used by scan
  naming/        pure: file and folder names -> titles, years, SxxEyy, parts,
                 versions, extras
  metadata/      pure: Kodi NFO, yt-dlp info.json, sidecar discovery (local
                 artwork, external subtitles)
  (worker and mediaworker live in ../media: media/worker, media/mediaworker)
  worker/        the MediaVault<->worker protocol types and the HTTP client
  mediaworker/   the worker's server side: ffprobe/ffmpeg invocations, HLS jobs
  scan/          the movie, show and YouTube classifiers of the shared scan
                 framework (../shared/scan: walk through a Source, diff,
                 safety brakes, mode step, report, runner), with probes,
                 keyframe indexes and artwork
  playback/      play sessions, the playback decision, signed URLs, segment
                 plans and playlists, keyframe and subtitle caches, progress
  playback/playbacktest/  in-process fake media worker for playback and api
                 tests
  events/        in-memory event hub and the SSE stream writer
  api/           handlers implementing apigen's strict interface, mounted
                 with the core API (sign-in, /me, devices, setup:
                 core/authapi) on the core HTTP host (core/httpapi:
                 middleware, route classes, problems)
  api/apigen/    generated
  ctl/           mediavaultctl commands (uses apigen's client)
tools/fixtures/  fixture library generator
test/e2e/        end-to-end suite over the built binaries
deploy/docker/   the worker image (mediavault-media with its ffmpeg); the server
                 image is core/deploy/docker (mediavault)
../core/deploy/chart/mediavault/  the Helm chart
deploy/test/     render goldens, the docker smoke, the kind cluster test
                 (kind.sh), the passkey test under https://mediavault.test
                 (passkey.sh) and their test-only images and drivers
clients/swift/   Swift package generated from the spec (CI build check)
```

Dependency direction: `api` -> `auth`, `library`, `scan`, `playback`,
`events`; `auth` -> `passkey`, `mail` (only `mail.ValidAddress`; sending
goes through an interface that `server` fills with `mail`);
`playback` -> `auth`, `library`, `worker`; `scan` -> `shared/scan`,
`library`, `naming`, `metadata`, `worker`; `watch` -> `library`,
`shared/scan`, `naming`; `library` -> `shared/scan` (its scan types);
`mediaworker` -> `worker`; `ctl` -> `api/apigen`, `passkey/passkeytest`; everything ->
`db`/`config` as needed. `naming`, `metadata` and `events` import nothing
from MediaVault. `server` wires the hooks (auth and scan to events and
playback; playback to events).

## Design decisions

**Configuration.** `MEDIAVAULT_*` environment variables; every problem is
reported at once, one line naming its variable. A secret comes only from the
file named by `<VAR>_FILE` and is a `config.Secret`, which prints `[redacted]`
in every format; only `Reveal()` returns it. Media roots are named:
`MEDIAVAULT_MEDIA_ROOTS=films=/media/films,tv=/media/tv`; the same names are
configured on MediaVault and the worker, and a library folder is `(root, relative
path)`, so no absolute path is stored or sent.

**Worker protocol.** JSON over HTTP on the cluster-internal network, MediaVault to
worker only. `POST /v1/probe {root, path}` returns a typed `ProbeResult`;
`POST /v1/image {root, path, source, frame_at_ms, widths}` returns JPEGs. The
worker resolves `(root, path)` through `os.Root`, enforces a per-job time
limit and a concurrency cap, and holds no state beyond running HLS jobs.
Only `media/mediaworker` starts processes (a test enforces it). Phase 2
adds `POST /v1/keyframes`, `POST /v1/subtitle`, `POST /v1/subtitles` (every
embedded text track of a file in one call), `POST /v1/subtitle-image`
(a PGS or VobSub track as raw bytes) and HLS jobs
(`media/worker/hls.go` is the contract). Calls a player waits on carry
`priority: interactive` and use their own pool of worker slots; HLS jobs
carry the play session as their `group`. Any worker error without a typed
code (a non-JSON reply included) is treated like `CodeProtocol`: retryable
`worker_unavailable`, never a verdict on the file. The client turns a redirect or
a malformed answer into `CodeProtocol` (`IsProtocolError`): the worker is
broken, not the file. The worker works only inside
`<MEDIAVAULT_MEDIA_SCRATCH>/mediavault-media`, which it empties at start-up.

**OIDC broker.** MediaVault is the OIDC client (code + PKCE toward the issuer).
A client calls `POST /auth/oidc/start` with its redirect URI (exact-match
allowlist; `http://127.0.0.1:<any port>/callback` for the CLI), its S256
challenge and device details, and opens the returned URL. After MediaVault's
`/auth/oidc/callback` it finds or creates the user by `(issuer, subject)`,
never by email, and redirects to the client with a one-time code redeemed at
`POST /auth/oidc/exchange`. New users inherit shares to everyone and have no email
(the issuer's email claim is never copied). With an admin group configured
(`MEDIAVAULT_OIDC_ADMIN_GROUP`), an OIDC user's admin status is whatever their
last OIDC sign-in's groups claim said (never demoting the last admin; the
group `name` also matches Keycloak's full path `/name`; an ID token without
the claim, or with it null, changes nothing and warns, at most once an hour, naming
`MEDIAVAULT_OIDC_GROUPS_CLAIM`): a group change or a user disabled at the issuer takes effect at their next
OIDC sign-in, and until then their passkeys and paired devices keep
working. An admin disables the user in MediaVault to cut access at once:
that ends their sessions and refuses every sign-in method.

**Tokens.** Access 15 minutes, refresh 30 days, rotated on every use. The
previous refresh hash is kept; presenting it again revokes the session.
The replaced access token stays accepted until the earlier of its expiry
and 10 s after the refresh (requests in flight), and the next refresh ends
it. One session per device.

**First admin.** While no admin exists, `mediavault serve` logs a one-time setup
code valid 30 minutes. A signed-in user (any sign-in method) redeems it at
`POST /setup/claim` to become admin. Or run `mediavault user create --admin
--email <addr>` (or `--oidc-subject <sub>`, which needs the issuer configured)
against the database directly.

**Sign-in methods.** Any one is enough to start: OIDC, or an SMTP relay for
email codes (passkeys need an account first; pairing needs a signed-in
approver). Every method ends in the OIDC exchange's code path: one session
per device, the same token pair, device details, events and hooks; each
session stores its `sign_in_method` (`oidc`, `email`, `passkey`,
`pairing`), shown in the device list. Users have an optional unique email
(trimmed, lower-cased, compared exactly), a sign-in address only an admin
sets and only on a user without an OIDC identity (`email_oidc_linked`
otherwise); email codes sign in only such users, and for anyone else an
address behaves exactly like an unknown one. Linking is never by email. An
address is valid iff `mail.ValidAddress` accepts it, the sender's own rule
(ASCII only: no SMTPUTF8), so every stored address can receive a code. Device name, app version and
id, passkey names and display names refuse control and format characters
(Cc, Cf with the bidi controls, Zl, Zp; the joiners U+200C and U+200D,
which some scripts need, are allowed) and invalid UTF-8; an issuer's
name claim has them stripped. Public routes: email start/verify, passkey start/finish, pair
start/poll, and `/.well-known/apple-app-site-association` (outside
`/api/v1`, 404 unless `MEDIAVAULT_APPLE_APP_IDS`). Email codes: 8 digits
uniform from `crypto/rand`, 10 minutes. A start answers 202 with a
`request_id` (32 random bytes, base64url; only its SHA-256 is stored) and
every start is its own row, keyed by that hash, holding the normalised
address, the code's HMAC, the tries and the expiry; verify needs
`request_id`, address and code, reads only that row (the address compared
in constant time), and nothing depends on the client's IP. Consumed in the
transaction that creates the session, dead after 5 wrong tries on its row;
a used or dead row stays 24 h as a tombstone (counted by the ceilings).
Codes are stored only as HMAC-SHA256 under the auth-code key (derived
from the key file's server line, `MEDIAVAULT_KEY_FILE`, which serve requires)
because 8 digits fall to an offline search of a plain hash. A start does the
same work for an unknown address (a row with a random HMAC, a stand-in of
equal cost for the message, no mail) and answers the same 202 with an
id; every verify failure is one 401 `invalid_email_code`. 429 limits are
per client IP only (start 10 then one per 30 s, verify 20 then one per
6 s); there is no per-address 429. Silent ceilings, counted from the
database (so a restart keeps them; the start answers as usual and nothing
is made or sent; a warning logs the address only as an HMAC tag, at most
once a minute): 10 codes per address an hour and 30 a day, 20 live per
address, 10000 live in all and 100000 rows a day in all (unknown addresses
included). The bound, stated honestly: about 30 requests a day from anyone
who knows an address keep it from receiving new codes indefinitely, and
those mails do land in the owner's mailbox; a code the owner already holds
still works (no one else can read, burn or block it), and the ways out are
a passkey, another sign-in method, or an admin. Guessing is bounded by the
codes: at most 30 a day, 5 tries each, 150 guesses a day per address
against 10^8. `mediavaultctl login --email` keeps the id in memory; entering
the code later is `login --email ADDR --request-id ID --code N`. Mail goes through one sender goroutine with a
bounded queue (full: dropped and logged without the address), STARTTLS or
implicit TLS, the certificate verified, never plain text; a failed
delivery logs only the step and the relay's status code (the relay's text
can quote the address). Passkeys: the relying party id is the host of `MEDIAVAULT_PUBLIC_URL`
and the only origin its origin, so they need https and a host name (an IP
address is refused; `http://localhost:PORT` for development) and are off
otherwise (`passkeys_disabled`). Discoverable credentials, user verification
required (a registration or assertion without the UV flag is refused),
attestation none, at most 20 per account; ceremonies (5 minutes,
single use: deleted before verification) live in `passkey_ceremonies`, never
in a cookie, capped at 10000 live per kind (sign-in, registration), 20
sign-in ceremonies per network (IPv4 address or IPv6 /56; behind a proxy
missing from `MEDIAVAULT_TRUSTED_PROXIES` every client is one network, so the
20 are server-wide) and 20 registrations per user; a session started by
pairing cannot register a passkey (403 `paired_session_cannot_register`,
start and finish); a signature counter that does not move forward refuses the
sign-in and is logged; removing a passkey leaves its sessions. Pairing: the
TV's `device_code` (32 random bytes, SHA-256 stored) collects tokens once by
polling no faster than every 5 s; the 8-character `user_code` (no look-alike
characters, HMAC stored) lives 10 minutes; at most 20 live pairings per
network (as for ceremonies) and 10000 in all; wrong codes (lookup, approve and deny alike) are
limited per user and per IP (10, then one per 30 s) and for all callers
together (100, then one per second), never killing the pairing; any
signed-in user who knows a code may deny it. Lookup shows the requesting
IP and time; the TV's session belongs to the approving user as a new
device, admin rights included (`mediavaultctl pair approve` warns an admin
and asks unless `--yes`; without `--yes` and with no terminal on standard
input it is a usage error), and a session that was itself
started by pairing cannot approve (403 `paired_session_cannot_approve`). mediavaultctl's passkey
is `passkeytest` with its key in `<profile>.passkey.json` (0600): a test
client's authenticator; profile names match `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`
and may not end in `.passkey` (any case). Everything mediavaultctl prints
passes a filter that drops control characters, line separators and bidi
controls. Not proven here: a real mailbox, passkeys from an
Apple device, pairing on a real TV.

**Access.** Owners and grantees browse through `core/access`, including
admins. A title share includes its descendants. Library lists and search
require whole-library access. Resolve the caller's set once per bearer
request with the token's access revision. Filter lists in SQL before
paging and check single rows with `Set.Can`. Hidden rows return 404.
Signed requests resolve the current revision every time. Playback needs
view access and offline grants need download access. Changes end affected
sessions and grants and publish `access.changed`. Sweeps catch expiry and
inserts that raced a change.

**Scanning.** A scan walks the library's folders, diffs against
`media_files` by `(folder, rel_path)` then `file_key` (to follow renames),
classifies with the library kind's classifier, reads sidecars, then asks the
worker to probe new or changed files and to produce artwork in three sizes.
Items, subtitles and artwork keep their ids across rescans. Everything a
person should look at goes into the scan report (`scan_entries`), with paths
written `root:path/in/root`. Counters are the scan's net effect. Safety rules,
each with a test:
- Nothing vanishes: every video is attached to exactly one item or named (or
  its folder is) in the report.
- A vanished file is marked missing and deleted only by a later scan that
  still cannot find it; a scan nobody asked for (trigger `watch` or
  `schedule`) deletes it only once it has been missing for
  `MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE` (24h; reported `missing_grace` until then),
  while manual and forced scans delete on the second scan as before. A
  folder that cannot be opened, or a directory that was not fully read,
  never causes a deletion.
- A folder that held files and now holds no video is `folder_unavailable`:
  nothing in it changes. If 90% or more of 20+ files vanish at once they are
  `mass_missing`: marked missing, never deleted. A forced scan
  (`{"force": true}`, `mediavaultctl admin scan start --force`) lifts these two
  brakes, never the others.
- A file that fails its probe never costs an existing item its identity or
  users' state; only items this scan created are dropped.

Embedded container tags improve name-only metadata, except that a film's
or an extra's title (and a year its name has) stay the name's: release
groups put their own text in the container title. A name written
`Words (Year)` keeps release words such as `DivX` or `Remux` in its title
unless they are most of it or include a resolution.

**Watching and scheduled scans.** `internal/watch` starts scans through
`shared/scan`'s `Service.StartWith`, the admin route's entry point, recording the
trigger (`scans.triggered_by`; API `trigger`: `manual`, `watch`,
`schedule`): the safety brakes apply unchanged, it never forces, its
deletions wait for the missing grace (see Scanning), and the scan's end
reaches the event stream as `library.changed`. `auto` is inotify through
`syscall` on Linux (one instance per library; watches added on directory
handles opened through `os.Root`, as `/proc/self/fd/N`; directory links not
followed) plus a slow poll (10 x `MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL`) as the net
for NFS servers changed by other clients. A watch descriptor names a
directory, not a path: each has one current path and a parent watch; a walk
meeting a watched directory under a new path moves it and its subtree there
(unless the old path still names it: a bind mount), a move inside the
library (MOVED_FROM/MOVED_TO paired by cookie) moves it without listing it,
a directory whose IN_MOVE_SELF leaves its path empty loses its watches
(cost of its subtree), and a deleted one is dropped by IN_IGNORED, or by its parent's IN_DELETE when
its path no longer names it (overlayfs can keep a deleted directory's watch). Walks hold
the lock only to add and record a watch, and the event reader never walks:
a directory that appears (created, moved in from outside, a move pair split
across reads) is queued for a walker goroutine, the event marks the
library changed at once and the walker marks it again once the tree is
watched (a queue over 4096 rebuilds as after an overflow). An overflow drops the library's
watches and rebuilds them in the background (counts as a change); one
during a rebuild or within 30 s of it backs off (2 s doubling to 5 min,
polled meanwhile). A library inotify cannot fully cover
(`MEDIAVAULT_VIDEO_WATCH_MAX_DIRS`, kernel limits, no `/proc`), every library under
`poll`, and everything off Linux is polled at the poll interval by hashing
each directory's entries (name, type, size, mtime; lstat only). At most two
libraries build their watches at once. A change marks the library dirty;
after `MEDIAVAULT_VIDEO_WATCH_QUIET` without one, or max(10 x quiet, 5 min) after
the first change not covered, one scan starts; changes during it start
another; refused because another scan runs, it retries after the quiet
period; building a watch counts an mtime newer than 10 ms before the last
scan's start as a change (coarse file times can lag the clock that start
was read from; a false one costs one scan), dated at a stable per-library offset within min(10 x quiet, 5 min)
so a restart does not start every changed library's scan at once.
`MEDIAVAULT_VIDEO_SCAN_INTERVAL` (24h, 0 off) gives each library a stable slot in
the period, skipped when a done, queued or running scan (read from `scans`)
started within the period less min(period/10, 1 h) (a scan time after the
slot is a clock error and does not count) or while a scan of it runs; a
dirty library whose watch scan has not started is scanned at its slot, the
start covering its changes.

**Search.** `GET /search` reads the in-memory index `video`
(`shared/search`, kept equal to the database by `shared/search/feed`;
`library/searchindex.go`): items of the searchable kinds (scope: their
library; fields title 1.0, original title 0.9, credited names 0.6,
overview 0.2; ties newer `added_at` first) and people (their name, no
scope). The rule: a write that changes searchable text, or whether a
document exists, records it with `db.RecordSearchChange` in the same
transaction, and a delete that cascades lists the affected items or
orphaned people first; `core/db`'s `TestSearchWritesRecordChanges` reads
the source and fails on a function that writes `libraries`, `items`,
`people` or `item_people` without recording a change (or a listed reason
it need not). A search takes the caller's libraries as the index's scope
rule, then loads the hits under `Access` from the database, which also decides people (credited on a
visible item, in `library_id` when given), asking the index again for
more when hits were dropped. Until the first build after start-up it is
503 `preparing` with `Retry-After`.

**Artwork.** Three widths per kind, made at scan time, stored under
`<data dir>/artwork/`, served with a strong ETag and long-lived caching.

**Play sessions and signed URLs.** `POST /playback/sessions` checks library
access like any read (404 if hidden), decides `direct` or `hls` from the
stored probe and the client's capabilities (a pure function: video is
copied when the client takes it as it is, else transcoded, see Video
transcoding; what neither can serve is 422 `playback_unsupported`), and
stores the decision as the session's plan. One active session per device; a
session ends (`state` stopped on an explicit stop, else ended) on stop,
when the device starts another, when its auth session ends, 30 min idle
(a long pause included) or 24 h after creation. Idle counts from the last
authenticated request about the session (create, progress, get) or media
request, but media requests extend it only up to 2 h after the last
authenticated one, so media requests alone keep a session resolvable until
2 h after the last authenticated request plus the normal 30-minute idle
timeout (2 h 30 min in total), and a player fetching on its own cannot
keep a session forever. Auth ends play sessions through a hook (`auth.BeforeSessionsEnd`,
`playback.EndAuthSessions`) inside the transaction that deletes the auth
session, so nothing is kept in memory and nothing outlives a restart; job
deletion and `playback.stopped` follow the commit; the play sessions of
an ended auth session are removed with it (`ON DELETE CASCADE`).
`play_session_ended` (404, on get, progress and stop) is answered for the
caller's own play session that ended while its auth session still exists
(stop, idle, 24 h cap, replaced by a new play session on the device);
one removed with its auth session, and anyone else's, is a plain 404. A multi-part item plays one part (file) per
session: `part_index`, `part_count`, `part_offset_ms` and
`next_media_file_id` describe it, positions in the session are within the
file, the item's position is offset plus file position and its duration
the sum of the parts; a create without a media file picks the part holding
the resume position. Media URLs are `/api/v1/play/{id}/{token}/<resource>`
with the token in the path (HLS relative URIs drop queries): expiry plus an
HMAC-SHA256 over the session id and expiry, signed once at creation with
expiry created_at + 24 h (the session's cap), never refreshed. They are
paths: a client behind a path prefix appends them to its own base URL. The
key is the key file's URL-signing key, derived from its server line. These routes are registered by hand with the
route class `Signed`: no Authorization header is read, and every failure to
resolve a URL (bad signature, expired, ended or revoked session) is the same
404 body. Once a URL is verified, a worker that is down, busy or breaks the
protocol is a retryable 503 `worker_unavailable` (a protocol error is
logged at error level, never with the path), and work still being prepared
is 503 `preparing` with `Retry-After: 5`. Direct play goes out with
sendfile (the writers implement `ReadFrom` and hand the connection the
`*os.File` in 256 KiB pieces); a watcher re-arms the write deadline after
each piece, or once the client has acknowledged a piece's worth from the
connection's send queue (`api.ConnContext`, Linux and macOS: Linux's
send buffer grows to megabytes and takes a piece only when half of it is
free), so a client is dropped once it takes less than a piece in 60 s
(a floor of about 4 KB/s), and every 60 s it re-checks the play session
and ends the response once it has ended.

**Download grants.** `docs/downloads.md` is the design. A grant
(`playback`, `download*.go`, table `downloads`) authorises one device to
fetch one file as HLS through `/api/v1/dl/{id}/{token}/<resource>`, a
second `Signed` route with the play route's resources minus `file`. The
token is an HMAC over the id only (domain `mediavault-download-v1`, 43
characters), so the URL survives renewal; the grant's plan stores its
segment plan and job ids, so every playlist and URI stays the same for its
life. It is resolved to a `playback.Session` with `download` set and served
by the same media code; it is never a play session (no idle timeout, no
`playback.*` events, no progress, not listed, not ended by the device's
next play session). The download route holds a request that cannot be
answered yet instead of answering 503 `preparing` (Apple's downloader fails
on a second 503), within `api.DownloadHoldOptions`. Grants end by delete,
expiry (read as expired at once, written by the sweep), or revocation:
the auth hook (`signed_out`), and the minute sweep plus every signed
request for download access, file size/mtime and removal. The
worker gives download jobs (`HLSJobRequest.Download`) their own job cap,
idle timeout and keep-behind. A grant being fetched is never blocked by
grants that are not: preparation deletes the audio jobs it creates to
check copying, the worker at its download cap evicts the least recently
requested idle download job (20 s without a request, no run), and a busy
answer (`playback.ErrWorkerBusy`) is held, never counted as an outage. A
grant whose file a scan marked missing stays live: its URLs answer 503
`media_unavailable` after a 30 s hold, it reads `source_missing`, and
only the file's removal revokes it. The encoded levels (`high`, `medium`,
`low`: 2160, 1080, 720 lines of the shorter side, never upscaled) are one
`v0` variant of software HEVC (`HLSVideoHEVC`, libx265, `hvc1` in fMP4;
Main for SDR, Main 10 keeping PQ or HLG and, for PQ, the static metadata
the worker reads from the source at job create; Dolby Vision 5 and an
`sdr` request of HDR are `needs_tone_mapping`): CRF under a VBV ceiling
(buffer `worker.EncodeBufSize`, 1.5 s, so 2160p at 25 Mb/s stays level
5.1), lowered at create, once, for the plan, to the highest peak whose
`worker.EncodedMaxBytes` bound fits the source video's own bytes (index
sum, else rate x span; floor 500 kb/s), so a lossy level never exceeds
the copy, the level from `worker.PickHEVCLevel` named in CODECS and
`VIDEO-RANGE` in the playlist, IDR only at the planned 6 s starts so runs
splice; every transcoding init (x264 and x265) is made canonical
(`canonicalTranscodeInit`: the edit list in one form, empty `sdtp`
dropped, any other edit list refused) before it is compared, and an
encoded job's init request starts a real run, never a one-frame one
(libx265 gives a lone frame a garbage decoding time); CRF, preset and
range are copied from the worker's health into the plan. Such a grant is `ready` once its plan is
stored, and a segment request is held (the worker answers busy while it
encodes) until encoded. Encodes take `MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES`
slots, a pool apart from both transcode pools with a first-come line and
30 s turns, run at nice 10, and fill an optional encode-ahead cache
(`MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES`; 0 = the 5-segment lookahead):
past the lookahead of the newest request a job encodes only while its
share and the cache have room for its next segment (its largest so far
plus a quarter, at most the per-segment bound), so nothing is encoded to
be trimmed; the resumer is woken by what makes room (1 min net), and
trimming never drops a segment within the lookahead or waited for. A
segment is complete only once the muxer moved past it or the run exited
0, and an encoded one only if its `trun` durations reach the next
planned start (a short one retried, accepted when a retry ends it at the
same time). A failed encode run is retried at its segment (1 s pause,
doubling): outside causes (signal, OOM kill, out of disk, memory or
descriptors, init mismatch, short segment) up to 5 times, then
`CodeInternal`, an outage, not a verdict; other failures are a verdict
only after 3 runs in a row fail at one segment. Download segments carry
a strong ETag (SHA-256 of the bytes) and a Range is honoured only with
an `If-Range` naming it. The size bound is `worker.EncodedMaxBytes`
(maxrate x duration plus a VBV buffer per segment, 3% and box overhead);
the estimate (source rate x pixel ratio^0.75, x 0.6 for codecs older than
HEVC, held between 0.6 x the peak and the peak) never exceeds it.
`encoded_segments` is MediaVault's memory of served segments plus the
worker's job status (only live grants, forgotten when one ends, least
recently changed dropped when full); a verdict on `v0` fails the grant
`encode_failed` while the worker offers an encoder; a create refused by
a worker without one is a retryable 503 `worker_unavailable`; no
download encoder in health is `encoder_unavailable`. Hardware HEVC is not built. `at` on the user-data
writes orders offline changes by `user_data.progress_at`.

**HLS repackaging and the worker job model.** Video is copied whenever
the client takes it as it is (else transcoded: see Video transcoding,
which changes the cutting and the multivariant playlist described here).
Copied video is H.264, HEVC, AV1, VP9 or MPEG-4 Part 2 (only without
B-frames by the probe's `b_frames`, unknown counting as with them:
AVFoundation fails on MPEG-4 Part 2 with B-frames in fMP4 and MP4 alike,
CoreMedia -8969, so those are transcoded; migration 0005 has the next
scan re-probe stored MPEG-4 Part 2 probes without the flag; copied HEVC's
CODECS is the stream's own profile, tier, flags and level from its hvcC
or VPS/SPS (the probe's `hevc`, read by a second ffprobe call, which
migration 0007 has the next scan add to stored HEVC probes); packed
B-frames split by `mpeg4_unpack_bframes`; every input gets `-fflags +genpts`,
since AVI has no presentation times for B-frames); an MPEG-4 Part 2
variant has no CODECS, since AVFoundation refuses one naming `mp4v`
although it plays the stream. Audio is copied when the client takes it
in fMP4 (Opus included, its priming packet before zero dropped like
AAC's; never MP3, which AVFoundation will not load from fMP4), else
converted to FLAC, E-AC-3 or AAC stereo. When the client lists `flac`,
TrueHD, MLP, DTS (core and DTS-HD MA alike) and PCM, and FLAC or ALAC that
cannot be copied, become FLAC: up to 8 channels and the client's cap, the
source rate up to 96 kHz, the source bit depth up to 24 bits, a fixed
4608-sample frame, no bit rate (estimated as the source's plus 10%, else
700 kb/s a channel). Surround that would fold down to stereo goes to AAC.
Object metadata (TrueHD Atmos, DTS:X) is lost; a copied E-AC-3 JOC track
keeps Atmos, is `atmos` in the API and `CHANNELS="16/JOC"` in the
playlist. The FLAC STREAMINFO fields the muxer fills in after a run's
first file (frame sizes, sample count, MD5) are cleared in every init so
runs give identical inits. The scan asks the worker for the video
stream's keyframes after each probe of a new or changed file, outside any
write transaction, and stores them by file size and mtime
(`media_keyframes`); a failure is a `keyframes_failed` report entry. A file
without a current index is indexed on demand: one worker call per file
(interactive priority) under the service's lifetime, shared by every
request that needs it; a request waits up to 10 s and is then told
`preparing` (mediavaultctl retries, bounded), and the index completes in the
background. The index also records the bytes of each keyframe interval
(`gop_bytes`, migration 0004), from which the copy variant's BANDWIDTH is
the busiest planned segment's rate plus 3% for fMP4 boxes (segments under
a second counted as one) plus the largest audio rate; an index without
them (stored before, `gop_bytes` NULL) gives the old 1.5x-average estimate,
is rebuilt in the background when its master playlist is served, and is
rebuilt by the next scan of its library (after the probe step, the same
worker calls). An index measured without them stores an empty value, so
nothing rebuilds it again. No lock is held across a worker call. MediaVault cuts at the
first keyframe at least 6 s after the previous cut and serves the
playlists itself; audio renditions use the video's cut times. The
multivariant playlist has one audio group (one NAME per track, one
DEFAULT, the selected track; a NAME is the language's name and the source
format, "English (DTS-HD MA 5.1)", or the title, with the format added
unless the title names the codec or layout; subtitle NAMEs are the title
or the language's name, marked "(Forced)" or "(SDH)", and always
`DEFAULT=NO`: the session's track list carries the file's default flag) and one `EXT-X-STREAM-INF` whose CODECS lists
the video and every distinct audio codec (none for MPEG-4 Part 2). Serving it fixes the plan
(`master_served`). The worker refuses to create a copy-mode audio job whose
audio would be missing from the first or last planned segment
(AVFoundation rejects a copied rendition with an empty fragment;
converting modes fill the gap with silence). Until the multivariant
playlist has been served, playback then switches that rendition to its
converting mode (FLAC, E-AC-3 or AAC by the usual rules), stores the plan with a
new job id and retries once, without counting the first refusal as a
remembered failure; after it, the answer is the uniform unsupported one,
logged once per session. The probe gives each stream's `start_ms` and
`duration_ms` on the file's timeline where ffprobe knows them, so the
decision converts up front an audio rendition starting more than 0.5 s
after the video or ending more than 0.5 s before it; the switch above
remains for probes stored without these fields. A gap in the middle of a
copied audio stream is not detected at all. Each
(session, rendition) has a worker job id minted by MediaVault. The worker
runs one ffmpeg per job, lazily, from the requested segment on, restarting
it at a far seek, keeping a bounded window of segments, and drops a job
after 60 s idle or when its ffmpeg fails. A dropped job stays registered
(counting against the job cap) until its ffmpeg is reaped and its scratch
directory deleted; a request for it meanwhile waits, so `job_not_found`
always means its files are gone. On `job_not_found` MediaVault
re-creates the job once and retries; a rendition the worker then refuses as
broken is remembered for 30 s so a player does not start
an ffmpeg per segment request. Times are presentation times with the file's
start at 0: the earliest stream start, an audio stream counted from its
first sample after the encoder's priming (ffprobe 6.1 counts Matroska
priming, later versions do not, so the worker works it out from the first
packets itself); video segments use negative composition offsets so each
segment's tfdt is its keyframe's presentation time. ffprobe's MP4 demuxer
misreads such fragments (it adds the largest negative offset to every pts),
so tests read sample times from the boxes, as AVFoundation does. Every
ffmpeg argument list has a golden file.

**Video transcoding.** The decision tries copy first; old stored plans
(no `delivery`) read as copy, and copy plans, URLs and playlists are
unchanged. Only when copy is refused for the codec, the size, interlacing,
the bit depth (H.264 and HEVC are copied, and played directly, only in
4:2:0 by the probe's pix_fmt; none stored is as before) or the bit rate
(not for HDR: HDR is never tone-mapped, so HDR video that cannot be copied
stays 422 with the HDR reason whatever else is over, and `prefer: direct`
keeps the copy answer) does it plan a transcode to H.264 High, 8-bit SDR 4:2:0, in
HLS, if the client lists `h264` and the source codec is in a fixed
decodable table. The ladder is the display picture (anamorphic aspect
applied to the width, rotation turned) at 1080, 720, 480 and 360 lines of
its shorter side (8, 4, 1.8 and 0.8 Mb/s, interpolated by area for a
source between heights), never upscaled, with the source's own height on
top when it is below 1080; rungs over the client's size limits or
`max_video_bit_rate` are dropped, and when none is left one rung at the
lowest height at the lower of its ladder rate and the cap (a cap under
200 kb/s is 422, as is a size limit no picture of 2x2 or more can meet). Rate control is
the target, a peak (`-maxrate`) 1.25 times it and a VBV buffer of 2 s of
the target (`worker.TranscodeBufSize`). The level is chosen once, by
`worker.PickH264Level` (Table A-1 from 3.0 up: frame size, macroblock
rate, MaxBR and MaxCPB), which the worker writes and CODECS
(`avc1.6400xx`) names, so the two cannot disagree. The renditions are
`v0` (highest) to `vN`, each its own worker job (`HLSVideo` in
`media/worker/hls.go`) cut on a fixed plan of 6 s segments (a tail
under 3 s folded into the one before, so segments last 3 to under 9 s) ending at the video stream's end
(start plus duration where the probe has them, else the file's duration:
a planned segment without frames fails the job), so no keyframe index is
needed and every variant and audio rendition shares the timeline; audio
running past the video is not cut, its last segment runs to the file's
end (as in copy sessions) while the playlists, subtitles' included, end
with the video. `v` is
a 404 for a transcode and `vN` for a copy. The multivariant playlist lists
one `EXT-X-STREAM-INF` per variant, the highest of at most 720 lines first
(a player starts there), then the rest highest first; BANDWIDTH is the
VBV bound on the shortest planned segment, at most 6 s and at least 1 s
(peak plus buffer over it: 6.33 Mb/s for the 4 Mb/s rung over 6 s) plus
the largest audio rate, AVERAGE-BANDWIDTH the target
plus it. The worker (`args_transcode.go` says how) encodes with libx264 at
`MEDIAVAULT_MEDIA_X264_PRESET` with no keyframe of its own: the only ones
are IDR frames forced at the planned starts, so runs started anywhere
splice and write identical init segments; it deinterlaces (bwdif, one
frame out per frame in) then rotates in its own filter graph, writes no
display matrix, scales to exactly the requested size with square pixels,
converts to limited range (full-range sources too) and flags it with the
source's matrix (an untagged one as players read it, by size), and
keeps the source's frame times. An init request with no run is served by
a one-frame run from the file's start, which takes only a free slot (or
the job's own) and else waits 2 s and answers busy; the init is kept for
the job's life. A transcode job's lookahead is 5
segments: a run that has filled it is stopped (not paused) and restarted
when the player comes near, its output polled at 5 Hz, so a minute after
the last request no ffmpeg runs. At most `MEDIAVAULT_MEDIA_MAX_TRANSCODES`
transcoding runs exist at once; a run takes a free slot, its job's
previous run's, or that of an idle run of another variant of the same
play session (a player switching variants is not refused because of its
own earlier variant; a slot taken from a run is free again only once that
run is reaped); otherwise the worker answers busy, a retryable 503
`worker_unavailable` that is never remembered (mediavaultctl retries it,
bounded). The worker's start-up check requires libx264 and the filters it
uses, and reads its decoders once into a fixed table: a job for a codec
it cannot decode is `CodeUnsupported` at create.

**GPU encoders.** A transcode has one encoder, `software` (libx264) or a
hardware one: `nvenc` (NVIDIA), `vaapi` (Intel iGPU and Arc, AMD, on
Linux) or `videotoolbox` (Apple silicon, a worker running natively on
macOS), fixed per play session (`VideoPlan.Encoder`, `encoder` in the
API; a transcode plan stored without one is software). Encoders write
different parameter sets, so a rendition must never change encoder while
a player may hold its init, and jobs are re-created all the time. At
session create, and only for a transcode, MediaVault reads the worker's
health (`video.hw_encoder`, `video.hw_slots`, the GPU pool's size; a
worker that sends only the older `video.nvenc` fields reads as nvenc,
and the worker still fills them when its encoder is NVENC, so either
side can be upgraded first), cached 10 s, 2 s timeout, outside every
transaction; `Decide` takes the offer as an input and stays pure. The
offer is the worker's hardware encoder when it has one on and fewer live
sessions (counted in the database from the stored plans, the creating
device's own excluded) are pinned to a hardware encoder than the pool
holds, not by its free slots; the count and the insert of such a session
run under one in-process mutex, never across the health call. Software
otherwise, also when the call fails or is slow (that answer is cached
too), and when any rung of the ladder is under 256x144 (the size the
worker's check encodes; `gpuMinSide`). Every create of every variant
sends the session's encoder (`HLSVideo.Encoder`, stored value verbatim);
the worker obeys or refuses (any encoder other than the one it settled
on), never substituting. When a video rendition of a hardware session
fails with a verdict (`CodeUnsupported` or `CodeFailed`, at create, init
or segment; not busy, not unavailable) it is remembered 30 s like any
rendition, every new transcode is software for 30 s and that file's for
10 minutes (bounded, in memory), and a health answer read before the
failure is not cached over it; the client starts a new session, which is
software. mediavaultctl `play` and `check playback` do that once, by
themselves, and say so: for a hardware session they fetch the first
variant's init before anything else.
The worker (`gpu.go`, `args_hw.go`) settles on one hardware encoder for
its life. `MEDIAVAULT_MEDIA_HWACCEL=auto` (the default) tries the backends
its ffmpeg and OS have, in order (NVENC; VA-API on Linux, low-power
entry point first, the one Arc and recent Intel iGPUs have, then the
full one, the one AMD has; VideoToolbox on macOS), and offers the first
whose start-up encode, using exactly the job encoder options, succeeds;
`nvidia`, `vaapi` and `videotoolbox` name one and make a failed check a
start-up error, and `none` never looks. VA-API uses
`MEDIAVAULT_MEDIA_VAAPI_DEVICE` (a `/dev/dri/renderD<N>` path) or the
first render node. A failed hardware run re-runs the check (at most
every 30 s); while it fails, health says no hardware encoder and
hardware creates are `CodeUnsupported`, and health requests re-check at
most every 60 s (each trigger keeping its own gap, never two checks at
once); on a host where it has never passed that gap doubles up to 1 h and
the failures log at debug. A failed `-hwaccels` listing costs only the GPU
decode path. Hardware runs take one of `MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES`
slots, a pool separate from the software one: no run takes or stops a run
from the other pool. A run decodes on the GPU (NVDEC then `scale_cuda`,
VA-API then `scale_vaapi`) only for a fixed table of codecs and 4:2:0
pixel formats per backend, when the source is not full range and the job
needs neither rotation nor deinterlacing; otherwise it decodes in
software with the software filter graph (VA-API then uploads with
`hwupload`). VideoToolbox decodes in hardware into system memory and
then uses the software graph, so it has no such limits. A GPU-path run
that fails before its first file is retried once on that hybrid path,
which the job then keeps; when the retry produces, the worker remembers
the source (codec, pix_fmt, size; 256 entries, its life long) and later
jobs of it start hybrid. Both paths pass the encoder identical
arguments, so the init segment is the same. The encoder arguments are
per backend and per output codec (H.264 SDR today), so a 10-bit HEVC
HDR10 output is a new table row, not a new code path. GPU children alone
inherit the worker's `CUDA_VISIBLE_DEVICES`, `LD_LIBRARY_PATH`,
`LIBVA_DRIVER_NAME` and `LIBVA_DRIVERS_PATH`, when set (an empty
`CUDA_VISIBLE_DEVICES` is passed as empty). The worker image carries the
Intel (iHD) and AMD (radeonsi) VA-API drivers; the chart's
`worker.gpu.vendor` (nvidia, intel, amd) picks the device plugin
resource and, for VA-API, the render group. Every argument list has a
golden; `gpu_real_test.go` checks the real thing when
`MEDIAVAULT_TEST_GPU` is `nvidia`, `vaapi` or `videotoolbox`
(`MEDIAVAULT_TEST_NVIDIA=1` still means nvidia), and until it has passed
on such a host each hardware path is unproven on hardware.

**Subtitles.** Text subtitles (embedded subrip, ass, ssa, webvtt, mov_text;
external srt, ass, ssa, vtt) are converted to WebVTT by the worker and
cached at `<data dir>/subtitles/` keyed by file size and mtime. At session
create every uncached embedded text track of the file is converted in the
background in one `/v1/subtitles` call (shared by concurrent sessions); a
subtitle request that comes first waits up to 10 s, then gets 503
`preparing`. A track that call leaves out or fails with a verdict on the
file is remembered per (media file, size, mtime, stream) for 30 s
(bounded, like a remembered rendition failure) and answered the same way
meanwhile, so requests for it do not each re-read the whole file; a worker
that could not answer is not remembered. One call carries at most 64
tracks, so embedded text tracks beyond the 64 lowest stream indexes are
listed with `deliverable: false`. A sidecar file is converted on request with one
`/v1/subtitle` call. They are sidecars in both modes (`subs/{key}.vtt`, key `e<stream>` or
`x<subtitle id>`) and subtitle renditions in HLS. Bitmap subtitles are
listed with `deliverable: false`; PGS and VobSub (not DVB) are `image`
tracks the client draws itself, in direct and HLS sessions alike:
`subs/{key}.sup` for PGS, `subs/{key}.sub` and `.idx` for VobSub, served
from the subtitle cache with Range. One `/v1/subtitle-image` call per
track extracts it (background flight, 503 `preparing` after 10 s, a
verdict remembered like a text track's): PGS through ffmpeg's sup muxer,
rebased to the file's start; embedded VobSub from ffprobe's packet dump,
the worker writing the program-stream sectors and an .idx from the
track's codec private data (size, palette); sidecar .sup and .sub/.idx
pairs as they are. Nothing is decoded.

**Progress rules.** `library.SetProgress`: below 30 s or 5% an item without
a resume position keeps none (accidental starts make no continue-watching
entry); at 90% or more it is played, the position cleared, and the play
counted once per play session; otherwise the position is stored. The
playback service writes at most once per 5 s per session unless the state
changes (pause and stop always write). Continue watching and next up read
these columns.

**Events.** `GET /api/v1/events` is server-sent events for the signed-in
user: `hello` first (no replay; `Last-Event-ID` is ignored, the client
refetches), then `user_data.changed`, `playback.started` / `.progress` /
`.stopped`, `library.changed` (only to users who can see the library) and
`session.revoked`, after which the stream closes. Marking a series,
season or channel played or unplayed sends one `user_data.changed`, for
the container's id; the client refetches its children. One stream per device, a
bounded buffer per subscriber (overflow drops it with a final `error`
event), a ping every 20 s. The stream outlives access-token expiry while
the auth session is valid.

**Deployment.** Two images, both distroless nonroot 65532 with no shell:
`mediavault` (static; the one server, `mediavaultctl` and the web app's
build; `core/deploy/docker`) and `mediavault-media`
(the worker plus an ffmpeg built from pinned sources, checksummed or, for
x264, checked by git commit and tree hash; x265 4.1 is built 8-bit and
10-bit in one library, with `--disable-everything` and
only what `media/mediaworker` uses; build-stage apt packages are not
pinned, so it is verified, not bit-reproducible; x264 and x265 make it
GPL, and
each release publishes the source tarballs and the Dockerfile; everything
static but glibc so the node's NVIDIA libraries load). The worker's
start-up check is the authority on what that build must hold.
The chart (`core/deploy/chart/mediavault`, self-contained, the pod spec in one
named template) passes the restricted Pod Security Standard as shipped:
one server replica with `Recreate` (SQLite has one writer), no
service-account tokens, read-only roots, media roots mounted read-only
into both pods under the same names, nfs/hostPath roots turned into a
static PV and PVC because restricted pods may mount only claims (hostPath
only with `media.allowHostPath`, never system paths). Values the binaries
would refuse fail the render (schema plus `validate.yaml`); a null where a
block is expected is a schema error. Network policy: default deny for every
pod of the release and the worker's policy are always rendered (the worker
takes only the server and has no egress rule at all, not even DNS);
`networkPolicy.enabled` governs only the server's policy (ingress from the
configured peers; egress to the worker, DNS and the issuer/SMTP CIDRs or
`extraEgress`). Secrets come only from existing Secrets as `_FILE` mounts,
read at start (`rolloutToken` restarts pods). The sign-in and watch values
(`server.smtp`, `server.keyFile`, `server.appleAppIds`, `server.watch`,
`server.scanInterval`, `server.scanMissingGrace`) carry the server's
ranges; a relay with the server's
policy on needs `networkPolicy.smtp.cidrs` holding its port (or
`extraEgress`), and a non-empty app list makes the Ingress route
`/.well-known/apple-app-site-association` when its path is not `/`.
Back up Postgres your usual way; MediaVault has no backup command.
Losing the URL-signing key stops outstanding play and download URLs
working; artwork and subtitle caches need no backup, a scan rebuilds them. With `database.type:
postgres` the chart mounts the URL Secret into the server and gives it
egress to `networkPolicy.postgres`; still one replica, since the data
claim is ReadWriteOnce. Releases need ci green on the tagged
commit and appVersion equal to the tag. Upgrade rule: migrations only
go forward, a database from a newer binary is refused at open, back up
first. `deploy/test/kind.sh` is the proof of all this on a cluster on
Calico (kindnet passes DNS and pod-to-own-node traffic whatever the
policy): it installs the previous release (the newest `v*` tag, else the
branch itself until one exists) with its own chart and images when its tree has
them, else main's images under the current chart, and upgrades to the
branch, saying when the upgrade covered images only or was vacuous and
whether it migrated the schema, then checks the watcher on the node.
helm, kubectl and kind only ever run in the `deploy/test/k8s-tools` image.

## Phases
Seven phases (see `docs/plan.md`); these rules hold for all. All seven are
built: the repository and CI; sign-in, setup code, scans with three
classifiers, the worker for probes and artwork, browse, search, home, admin
routes and the CLI; play sessions, direct play, HLS repackaging, WebVTT
subtitles, progress and the event stream; video transcoding in software;
transcoding on GPUs (NVIDIA; Intel and AMD through VA-API; Apple silicon through VideoToolbox); deployment (images, the Helm chart,
upgrade tests); email codes, passkeys, TV pairing, accounts without OIDC,
the file watcher and scheduled scans. What remains unproven: every GPU
encoder on real hardware (`gpu_real_test.go`), email through a real mailbox,
passkeys from an Apple device (the tests use a software authenticator),
pairing on a real TV, and downloads (encoded HEVC ones included) saved and
played by Apple's downloader.
