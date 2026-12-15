# Admin console

`neptone-console` is the fourth long-running container. It serves a compiled
React app to an operator's browser and relays an allow-list of admin calls to
the API using its own operator-root certificate. The browser never holds an
API credential.

```
browser ── TLS 1.3, X25519MLKEM768 only, P-384 console CA ──▶ neptone-console
                                                               │ strict profile: TLS 1.3,
                                                               │ X25519MLKEM768, ML-DSA-65 mTLS,
                                                               ▼ urn:neptone:console:<label>
                                                              neptone-api
```

## Open it locally

```
make fixtures-synthetic   # once
make dev                  # builds images, starts api + console
```

`make dev` prints:

- **URL:** `https://localhost:18445/` (set `NEPTONE_CONSOLE_PORT` to change it).
- **Sign-in secret:** `deploy/compose/.dev/console/bootstrap-secret`.
- **Console CA:** `deploy/compose/.dev/console/ca.pem`.

The console's browser certificate comes from a private, throwaway P-384 CA,
so a stock browser rejects it. Do not add that CA to your system trust store.
Use a throwaway Chromium profile pinned to the CA key instead:

```
spki=$(openssl x509 -in deploy/compose/.dev/console/ca.pem -noout -pubkey |
       openssl pkey -pubin -outform der | openssl dgst -sha256 -binary | base64)
chromium --user-data-dir="$(mktemp -d)" --ignore-certificate-errors-spki-list="$spki" https://localhost:18445/
```

The browser must offer X25519MLKEM768. Current Chrome, Edge and Firefox do;
Safari releases without it are refused at the handshake, and the console
logs `tls_handshake_refused` with the groups the browser offered.

To run a second stack beside someone else's, set
`NEPTONE_COMPOSE_PROJECT=<name>`, `NEPTONE_API_PORT`, `NEPTONE_ENROLL_PORT`,
`NEPTONE_CONSOLE_PORT` and `NEPTONE_DEV_OUT` together.
`make console` reprovisions and restarts only the console.

## Screens

| Screen | What it does | API |
|---|---|---|
| Dashboard | Health, backup age, free space, certificate and issuing-CA expiry warnings, totals, metrics, last scans, recent audit. | status, metrics, scans, accounts, devices, audit |
| Libraries | Roots per library with last scan, file errors and failure codes. Scan trigger. Pending removals with the offline approval command. Unmatched music tracks and linking. | scans, libraries\*, libraries/{id}/scan\*, unmatched, links |
| Accounts | Create listener accounts. Disable (with confirmation) and enable. Per-account devices, grants and enrollments. | accounts |
| Devices | Start an enrollment: QR code, live expiry countdown, copyable payload. Certificate expiry, last seen, revoke (type the label to confirm). Cancel pending codes. | enrollments, devices |
| Permissions | Grid of listener accounts against libraries; saves the whole grant set. | grants |
| Podcasts | Subscribe (public, strict or bundle) and unsubscribe. Source diagnostics, import runs, edition approval. | podcasts/sources\*, podcast-sources, podcast-runs, editions |
| Downloads & transcoding | [Media conversion rules and cache controls](transcoding.md#admin-console-policies), worker status, jobs, downloads and device holdings. | transcodes\*, downloads\* |
| Security | Review and revoke your named sessions. Subject, names, key and signature algorithm, validity and days left for the server leaf, server root, client roots, issuing intermediate and the console's own browser and API certificates, with warnings within 30 days of expiry. Device certificate counts and soonest expiries, pending renewals, enrollment listener limits and counters, and recent security events (revocations, enrollments, renewals, locked enrollments, refused self-lockout and last-operator changes). | security, `/auth/session` credentials |
| System | Read-only. Version, build revision, Go and ffmpeg versions, uptime, database size and migration ledger, transcode cache use and limits, libraries with media counts, backup age and a configuration summary without secrets. | system |
| Audit | Searchable, paged history, newest first. | audit |

\* The contract marks these routes as planned. The screen uses them as soon
as the server implements them. Until then a 404 shows "Not available on this
server".

The console never edits tags, uploads media or plays audio.

The look follows the iOS app's theme (`Neptone/NeptoneTheme.swift`): the
same light and dark palettes, serif screen titles, rounded cards and capsule
buttons. It follows the system's light or dark setting. Every text colour
pair meets WCAG AA in both schemes; `src/test/axe.test.tsx` and
`e2e/a11y.spec.ts` check it.

### Removal approval is offline

A manifest that removes items is held until an operator approves it, and
that approval is deliberately not an API route. Stop and fence the API,
inspect the manifest, then run:

```
neptone-api approve-removal -library <id> -digest <sha256>
```

The Libraries screen shows the pending removal and this exact command (with
the digest, when the server reports it). The console cannot approve a
removal itself.

## Security model

### Browser to console

- **TLS:** TLS 1.3 only. `X25519MLKEM768` is the only key-exchange group:
  plain X25519, P-256, TLS 1.2 and session resumption are all refused.
- **Certificate:** ECDSA P-384 from the private console CA, because browsers
  cannot verify ML-DSA. The served chain is the leaf plus the CA, so a
  browser profile can pin the CA key.
- **Listener:** HTTPS only. There is no HTTP listener and no client
  certificate. HSTS is set.
- **Hot reload:** the certificate files are looked at (at most every 10 s)
  and re-read when they change, so the console picks up a new certificate
  without a restart. A replacement that does not load, or has already
  expired, keeps the previous certificate.
- **Expiry:** an expired certificate is never served. Handshakes fail and the
  console logs `browser_certificate_expired` (rate-limited) until a valid
  certificate is installed.
- **Connections:** at most `NEPTONE_CONSOLE_MAX_CONNS` (default 256) at
  once; further connections wait in the kernel backlog. Per-connection
  warnings (refused handshakes, handshake errors, failed sign-ins) are
  limited to 20 lines per event per minute, followed by one
  `log_suppressed` line with the count.

### Named operators and phishing-resistant MFA

Use one console replica behind private admin access. Register a confidential
OpenID Connect client for exactly one HTTPS console origin. For example,
register `https://admin.example.org/auth/callback` as its only redirect URI
and set `NEPTONE_CONSOLE_ORIGIN=https://admin.example.org`. Allow outbound
HTTPS to the trusted issuer's discovery, token and JWKS endpoints. Exclude
callback query strings from reverse proxy and tracing logs.

Require a fresh user-verified FIDO2 security key or passkey at the issuer.
Reserve an authentication context (`acr`) exclusively for that policy.
Password, OTP, recovery and fallback paths must never produce that value.
The console trusts the issuer's signed assertion. A generic MFA claim alone
does not establish phishing resistance. Before rollout, verify the issuer
rejects those weaker paths and inspect the resulting signed claims using a
test account. Configure rate limits on the private gateway and the provider.

Mount a read-only secret file and set `NEPTONE_CONSOLE_OIDC_CONFIG` to its
path. Omit `NEPTONE_CONSOLE_SECRET` and the bootstrap file. Example with
placeholder values and two immutable, issuer-specific subject IDs:

```json
{
  "issuer": "https://id.example.org",
  "client_id": "neptone-console",
  "client_secret": "replace-from-secret-store",
  "acr": "urn:example:phishing-resistant-mfa",
  "operators": {"issuer-subject-1": "sam", "issuer-subject-2": "lee"}
}
```

- Each subject maps to a unique persistent audit name matching
  `[a-z][a-z0-9_-]{0,62}`. Keep names stable and never reassign one.
  All listed operators share the console's API permissions. Other subjects
  are refused. Missing configuration files, invalid settings and failed
  discovery stop startup. Named mode disables bootstrap sign-in.
- The console uses authorization code flow, S256 PKCE, a single-use state,
  a nonce, and a five-minute Secure HttpOnly SameSite=Lax flow cookie.
  Only the GET callback accepts a cross-site authentication response.
  The ID token must use RS256, PS256 or ES256, match the issuer and sole
  client audience, carry the exact configured `acr` and a fresh `auth_time`
  (30 seconds of clock tolerance). The console requests `max_age=0` and
  `prompt=login`. No provider tokens are stored in the browser or session.
- At most eight authorizations may remain outstanding per IPv4 address
  or IPv6 /64, with 512 total per console. The console admits four
  concurrent provider callbacks by default. Invalid exchanges count
  against the sign-in rate limits. Limits apply to each console process.
  Configure trusted proxies precisely and enforce aggregate traffic
  limits upstream, especially across replicas or on shared networks.
- Idle and absolute session limits are capped at 15 minutes and one hour.
  Sign out ends this browser's console session. In **Security**, revoke
  another session of your own by tag. The console logs the operator,
  session and target tag. Revocation rejects subsequent requests. It
  cannot cancel an operation already dispatched.
- For offboarding or compromise, disable the identity at the issuer, remove
  its subject from the roster, and restart the console immediately. This
  clears all in-memory sessions and pending logins. Issuer logout or a file
  change alone does not invalidate existing sessions.
- The relay adds `X-Neptone-Console-Operator` from the server-side session.
  The API accepts this only from its authenticated console certificate and
  requires a valid session tag. Audit actor values become
  `account:operator-slug`. Protect that certificate and key as credentials
  capable of asserting operator identity.

Run `go test -race ./webApp/server ./audio/core` for the local HTTPS
issuer fixture, negative token cases, callback replay, scoped revocation
and audit tests. Real provider policy and browser MFA require staging
verification.

### Bootstrap sign-in for local and pilot deployments

- **The secret:** a bootstrap secret file of 32 to 512 bytes (one trailing
  newline is ignored). It must also not be predictable: at least 10 distinct
  characters and about 128 bits by a byte-frequency estimate, which rejects
  repeated or near-constant values. Start fails with a clear error
  otherwise. console-prep generates 256 random bits (43 base64url
  characters). The sign-in body limit is derived from the 512-byte maximum,
  so every accepted secret can be typed in. The console keeps only its
  SHA-256 and compares in constant time. The secret is never logged, and
  the console warns at start if the file is world-readable.
- **Per-source limit:** five free failures per source, then lockouts of
  30 s, doubling up to 15 min (`429 signin_locked` with `Retry-After`). A
  failure count is forgotten after an hour without failures.
- **Global budget:** only failures count, never successful sign-ins. After
  30 failures in a minute from all sources together, every attempt is
  slowed by 1 s, growing by 1 s per further 30 failures up to 5 s, instead
  of being refused. That way a distributed guessing run cannot lock the
  operator out. At most 4 slowed attempts wait at once (more get
  `429 signin_busy`). Only past 300 failures in a minute are attempts
  refused outright until the minute ends.
- **Sources:** a source is the client IP address. Behind NAT, a VPN or a
  reverse proxy, every client there shares one source, so one client's
  failures also lock out the others. If the console sits behind a reverse
  proxy, list it in `NEPTONE_CONSOLE_TRUSTED_PROXIES` (CIDRs). Only then is
  `X-Forwarded-For` read, taking the right-most address that is not itself
  a trusted proxy. Without that setting the header is ignored.

### Sessions

- **Cookie:** a random 256-bit id in the cookie
  `__Host-neptone-console; Secure; HttpOnly; SameSite=Strict; Path=/`. Named sign-in also uses a temporary flow cookie.
- **Storage:** sessions live in server memory, keyed by the id's SHA-256, with
  at most 32 at a time.
- **Lifetime:** idle timeout 15 min (`NEPTONE_CONSOLE_IDLE_TIMEOUT`) and an
  absolute lifetime of 8 h (`NEPTONE_CONSOLE_ABSOLUTE_TIMEOUT`).
  `GET /auth/session` does not extend a session.
- **Bootstrap sessions:** sign-in replaces the caller's session. Sign-out ends
  every console session. Restarting the process ends them all too.

### Request guards

- **Safe methods:** GET and HEAD never mutate API resources. The OIDC callback consumes one pending login and can issue a session.
- **Session first:** a request to `/api/*`, `/console/qr` or
  `/auth/signout` without a live session gets `401 signed_out` before any
  other check, so the app returns to sign-in instead of showing a CSRF
  error.
- **Unsafe methods:** every unsafe request needs all of the following, or it
  gets 403:
  - the session's token in `X-CSRF-Token`
  - an `Origin` equal to the configured origin
  - `Sec-Fetch-Site` absent or `same-origin`
- **Host checks:** the request target must be in origin form, and `Host` must
  match the origin (otherwise 421).

### Relay (`/api/*` → `/v1/*`)

- **Allow-list:** an exact method and path allow-list over the contract's
  admin routes plus `GET /v1/me` (`webApp/server/routes.go`).
  `TestRoutesExistInContract` checks every entry against
  `api/neptone.yaml`. The list deliberately excludes
  `POST /v1/admin/devices`: binding arbitrary certificates stays a CLI
  operation.
- **Path checks:** lowercase `[a-z0-9-]` segments only. No `%`, no empty, dot
  or encoded segments. A wrong method gets 405, an unknown path 404.
- **Query checks:** each route allows a fixed set of query parameters,
  validated and re-encoded.
- **Bodies:** request bodies are JSON only, up to 16 KiB, and only on routes
  that take one. Responses are limited to 4 MiB of JSON. Anything else
  becomes 502.
- **Headers:** the upstream request is built fresh. Hop-by-hop headers,
  cookies and authorization headers are never forwarded. Only
  `Content-Type`, `X-Request-ID` and `Retry-After` come back.
  `Idempotency-Key` is forwarded only on routes that accept it, and only as
  a UUID.
- **Session tag:** each relayed request carries
  `X-Neptone-Console-Session: <first 16 hex characters of SHA-256(session id)>`,
  which also appears in the console's own request log. The API accepts the
  header only from a `urn:neptone:console:` identity (16 lowercase hex
  characters, else `400 invalid_request`) and records it in every audit row
  that request writes (`console_session` in `GET /v1/admin/audit`, also
  matched by `q`). An action therefore traces to one browser session. The
  header from any other identity is ignored.
- **Self-lockout:** the relay refuses `PATCH` or grants on the console's own
  account and revoking its own device (`409 self_lockout`, never relayed).
  It learns its account and device from `GET /v1/me` and relays no such
  mutation while that is unknown. The screens hide those buttons. The API
  enforces the same rule for every operator (`self_lockout`). It also
  refuses to disable or revoke the last enabled operator account with an
  active non-console device (`last_operator`). The console never counts as
  that operator.

### Console to API

- **Credential:** the strict profile, with a leaf `urn:neptone:console:<label>`
  under the operator root, bound to an operator-role account. In compose that
  account is `console`, so the audit log names `console` as the actor for
  everything done through the console.
- **Reload:** the credential is re-read when its files change. An invalid
  replacement keeps the old credential.
- **Startup check:** at start the console calls `GET /v1/me` and checks TLS 1.3
  and X25519MLKEM768.
- **Expiry warnings:** when the API leaf or the browser certificate has less
  than 20 % of its lifetime left, the console logs `credential_renewal_due`
  (`credential_expired` once past it) at most every 6 h. `GET /auth/session`
  reports both under `credentials` (`not_after`, `renewal_due`, `expired`),
  and the app shows a banner.
- **Renewal:** `POST /v1/me/certificate` renews listener devices only
  (operators get `listener_required`, see docs/enrollment.md), so the console
  cannot renew itself online. Re-sign its leaves with `make console-renew`
  (`scripts/dev-stack.sh console-renew`): it re-runs console-prep with
  `NEPTONE_CONSOLE_RENEW=1`, which re-signs the browser certificate and the
  API leaf now. The API leaf keeps its key, so the binding stays valid, and
  the running console picks up both within 30 s. Outside compose, re-sign
  the same CSR with
  `neptone-pki sign -role operator -name urn:neptone:console:<label> -ca <operator-ca> -csr request.pem -out api-cert.pem -hours 168`
  and replace `api-cert.pem`. console-prep also re-signs automatically
  whenever it runs after 96 h (API leaf) or 60 days (browser certificate).

### Response headers

Every response carries:

- **CSP:** `default-src 'none'; script-src 'self'; style-src 'self'; …;
  require-trusted-types-for 'script'; trusted-types 'none'`. There are no
  inline scripts or styles, and the QR code is an SVG path rendered as
  elements.
- **Other headers:** `nosniff`, `Referrer-Policy: no-referrer`, COOP and COEP,
  CORP, `X-Frame-Options: DENY`, a locked-down `Permissions-Policy`, and
  `Cache-Control: no-store`. Hashed assets are the exception and are
  cacheable.

All assets are embedded in the binary. The console contacts no external
hosts.

### Container

- **Image:** scratch, user 65532. It runs with a read-only root filesystem,
  `cap_drop: ALL` and `no-new-privileges`.
- **Health:** `neptone-console probe -upstream` is the compose health check.
  It does a local X25519MLKEM768 handshake and `GET /healthz`, then calls
  `GET /v1/me` as the console. An expired or unbound API leaf therefore turns
  the container unhealthy.
- **Logs:** every compose service uses json-file logging with rotation
  (`NEPTONE_LOG_MAX_SIZE`, default 10m; `NEPTONE_LOG_MAX_FILE`, default 3).

## Configuration

| Variable | Default | Meaning |
|---|---|---|
| `NEPTONE_CONSOLE_DIR` | `/etc/neptone-console` | `web-cert.pem`, `web-key.pem`, optional `web-ca.pem`, `api-cert.pem`, `api-key.pem`, `operator-ca.pem`, `server-ca.pem` |
| `NEPTONE_CONSOLE_OIDC_CONFIG` | unset | named operator configuration file, mutually exclusive with bootstrap |
| `NEPTONE_CONSOLE_SECRET` | `<dir>/bootstrap-secret` | bootstrap secret file |
| `NEPTONE_CONSOLE_LISTEN` | `:8445` | HTTPS listen address |
| `NEPTONE_CONSOLE_NAME` | `localhost` | DNS name on the browser certificate |
| `NEPTONE_CONSOLE_ORIGIN` | `https://<name>:<listen port>` | allowed origin(s), comma-separated, https only |
| `NEPTONE_CONSOLE_API` | `api:8443` | API address |
| `NEPTONE_CONSOLE_API_NAME` | `localhost` | API server name |
| `NEPTONE_CONSOLE_IDLE_TIMEOUT` | `15m` | 10 s – 24 h |
| `NEPTONE_CONSOLE_ABSOLUTE_TIMEOUT` | `8h` | at least the idle timeout, at most 24 h |
| `NEPTONE_CONSOLE_TRUSTED_PROXIES` | empty | CIDRs or addresses of reverse proxies whose `X-Forwarded-For` the sign-in limiter believes |
| `NEPTONE_CONSOLE_MAX_CONNS` | `256` | concurrent browser connections |

In compose, `console-prep` (in `deploy/compose/bin/console-prep.sh`) creates:

- the console CA and browser leaf (90 days, renewed after 60)
- the console's ML-DSA-65 leaf (168 h, renewed after 96)
- the secret

`console-provision` binds the console's leaf to account `console` through the
operator test device.

## Development and tests

```
make console-test    # Vitest (screens, client, jsQR decode of the Go QR encoder),
                     # Go console tests with -race, fuzz smoke of path/cookie parsers
make console-lint    # ESLint + tsc
make console-check   # generated client == api/neptone.yaml (run make console-gen after API changes)
make console-build   # web app -> webApp/server/assets/dist, then bin/neptone-console
make console-e2e     # Playwright against an isolated stack (project neptone-console-e2e, ports 28443-28445)
make console-renew   # re-sign the console's certificates on the running dev stack
```

`console-e2e` honours the stack's own overrides (`NEPTONE_COMPOSE_PROJECT`,
`NEPTONE_API_PORT`, `NEPTONE_ENROLL_PORT`, `NEPTONE_CONSOLE_PORT`,
`NEPTONE_IMAGE_TAG`). The older `CONSOLE_E2E_PROJECT` and
`CONSOLE_E2E_*_PORT` names still work as aliases. It cleans only a project
it created itself, recorded in `webApp/client/.e2e/created-project`. It refuses to
touch an existing project it did not create.

The Playwright suite runs axe-core (`@axe-core/playwright`, pinned) on the
sign-in page, every screen, a confirmation dialog and a 390 px account page,
and fails on any violation. It also checks that long, unbreakable and
right-to-left names do not widen the page at 390 px.

`webApp/client/go.mod` is an empty module. It keeps the Go tool (`go vet ./...`,
`go test ./...`, gopls) out of `webApp/client/node_modules`, where npm packages
can ship `.go` files.

The web app builds into `webApp/server/assets/dist`, which git ignores.
A Go build without it serves a placeholder page.

Playwright trusts the console CA in two scoped ways. Chromium gets
`--ignore-certificate-errors-spki-list` with the CA's key hash. The Node side
gets `NODE_EXTRA_CA_CERTS`. Verification is never turned off, and one test
checks that Chromium refuses the console without the pin.

The key-exchange evidence comes from two places. CDP reports
`securityDetails.keyExchangeGroup`, and the console logs `tls_handshake`
with `group` and `offered_groups`. Both are written to
`webApp/client/test-results/tls-evidence.json`. The session-expiry test restarts the
console with a 20 s idle timeout.

## Restricting administration to an internal network

With `admin_listen` omitted, operators and listeners use the same mTLS API. To split them, set `"admin_listen": "127.0.0.1:8446"` in the API configuration when the console runs on the same host and network namespace. A dedicated private IP works for a separate management network. The value must specify an IP and nonzero port. Empty, null, wildcard and public addresses are rejected. Failure to bind stops startup.

Set `NEPTONE_CONSOLE_API` and the operator CLI endpoint to the new address. Keep the certified DNS name in `NEPTONE_CONSOLE_API_NAME`. The public API and enrollment addresses advertised to devices stay unchanged. The public socket refuses every operator account, including the console identity. The private socket accepts operators only. The console still uses `GET /v1/me` for its own identity. Both sockets use the same rotating server identity, client trust policy and separate connection budgets.

Restrict both the operator API and browser console at the network boundary. A private IP alone does not enforce this. Bind `NEPTONE_CONSOLE_LISTEN` on the management network and restrict firewall, proxy and load balancer rules. Check that an external operator cannot reach either interface and that listener enrollment, playback, downloads, sync and renewal remain available. Check an authorized operator from inside the firewall. The bundled Compose and Helm profiles still use the shared API by default. This setting does not change browser authentication or provision firewall rules.
