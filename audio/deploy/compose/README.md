# Local development stack (docker compose)

`make dev` brings up today's workloads with the **production images**
(`deploy/images/Dockerfile` targets `api`, `indexer`, `podcast-indexer`) under
the compose project `neptone-dev`. `make dev-down` stops it and keeps the
volumes. `make dev-clean` also deletes the `neptone-dev_*` volumes and the
throwaway credentials in `deploy/compose/.dev/`. Nothing outside `neptone-*`
is touched.

```sh
make fixtures-synthetic          # or: make fixtures   (real open-licensed corpus)
make dev                         # FIXTURE_SET=synthetic by default; FIXTURE_SET=real for the corpus
make e2e-smoke                   # pilots (local, podcast, music, transcode) in Linux + make dev (full smoke)
make e2e                         # black-box system tests on their own stack (docs/testing.md)
make enroll-code ACCOUNT=me DEVICE=sim   # prints neptone://enroll?... for the iOS simulator
make enroll-test                 # redeem -> /v1/me -> renew -> revoke, plus a host redeem
make scan | make smoke | make dev-logs | make dev-ps | make dev-down | make dev-clean
```

## Administration profiles

The base stack keeps the shared loopback API for synthetic tests. Use
the private overlay to exercise the split locally. Keep this export for
subsequent smoke, enrollment, console provisioning and shutdown commands.

```sh
export NEPTONE_COMPOSE_EXTRA=admin-private.compose.yaml
make dev
make smoke
make dev-down
```

The private overlay publishes strict operator mTLS on
`127.0.0.1:18446` (`NEPTONE_ADMIN_PORT`) and keeps the console on
`127.0.0.1:18445`. Ensure the extra host port is free. The console and
operator tools target `api:8446`. Listener clients continue on 8443.
Both overlays run `serve-admin` and require a single private bridge
IPv4 address inside the API container. They refuse a second
`admin_listen` in the API JSON. The base stack runs `serve`.

### External administration

`admin-public.compose.yaml` is a separate, opt-in serving overlay.
Use a dedicated project, network and initialized volumes with an
operator-managed database, CA hierarchy and bound console identity.
Never use `make dev`, the tools profile, fixture credentials or the
development database for public access. Use a Compose version supporting
`!override`. Set the following variables in a protected deployment
environment. Supply file paths only, keeping secret contents out of the
environment.

- Set `NEPTONE_COMPOSE_PROJECT` to an isolated project and network name.
  Set `NEPTONE_ADMIN_API_IMAGE` and `NEPTONE_ADMIN_CONSOLE_IMAGE` to
  matching reviewed images pinned by digest.
- Set `NEPTONE_ADMIN_HOST_IP` to a specific firewalled host interface.
  Limit inbound TCP 18446 (operator mTLS) and 18445 (browser) at the
  upstream firewall and verify Docker forwarding rules. Keep L4
  passthrough and restrict console outbound access to DNS, API and IdP
  hosts. Compose does not install source or egress firewall rules.
  The listener and enrollment host ports remain on loopback.
- Set `NEPTONE_SERVER_NAME` and `NEPTONE_CONSOLE_NAME` to certificate
  DNS names and `NEPTONE_ADMIN_ORIGIN` to one external HTTPS origin.
  Register its `/auth/callback` and enforce phishing-resistant MFA for
  the configured signed `acr` at the provider. Direct CLI users still
  authenticate independently with operator certificates.
- Set `NEPTONE_ADMIN_CONFIG` to the serving JSON file and
  `NEPTONE_ADMIN_TLS` to its TLS directory. Match the container mounts
  and internal ports in `config/api.json`. Set `NEPTONE_MEDIA_ROOT` and
  `NEPTONE_PODCAST_BUNDLES` for the base topology.
- Point `NEPTONE_ADMIN_CONSOLE_TLS` at the console TLS directory without
  a bootstrap secret and `NEPTONE_ADMIN_OIDC` at a directory containing
  `oidc.json` and the IdP CA bundle `ca.pem`. See
  [console setup](../../docs/console.md). All mounts must be readable
  by UID 65532. Restart after OIDC rotation.

With the firewall closed, validate the effective configuration and start
only the two serving containers from this directory.

```sh
docker compose -f compose.yaml -f admin-public.compose.yaml config --quiet
docker compose -f compose.yaml -f admin-public.compose.yaml up -d --wait api console
```

Verify both role refusals, console MFA and audit attribution before
allowing outside access. To check overlay merging offline from the repo
root, run `python3 deploy/tests/test_admin_compose.py`.

## External PostgreSQL

Use `postgresql.compose.yaml` after one administration overlay for a
**single** API with an external PostgreSQL 18 primary. For a second
pod and a controlled handoff, use the [Helm deployment](../../docs/kubernetes.md#external-postgresql-18).
Use a separate project with initialized, writable volumes and
operator-managed TLS material. Keep it separate from the dev project.

Set the dedicated project, API image, API config and TLS variables
described above. The image must include PostgreSQL support. Set
`NEPTONE_DB_CERTS` to a directory containing `ca.crt`, `client.crt`
and `client.key`, readable by UID 65532 with the key mode 0400.
Set `NEPTONE_DB_INIT` to a bootstrap config file and
`NEPTONE_DB_BOOTSTRAP` to the directory for `bootstrap.json`. The
serving API never mounts this bootstrap directory. Include a storage
object like the following in **both** configs, matching the same
database and client identity.

```json
{
  "storage": {
    "engine": "postgresql", "host": "db.example.net", "port": 5432,
    "database": "neptone", "user": "neptone", "readers": 4,
    "root_ca": "/db-certs/ca.crt", "certificate": "/db-certs/client.crt",
    "key": "/db-certs/client.key", "standby": false
  }
}
```

Restrict API and init outbound access at the host firewall to DNS and
the primary on the configured port. Bootstrap an empty database once.
Do not initialize an existing or migrated database. Use the following
commands for the external administration profile after provisioning all
of its prerequisites.

```sh
stack=(docker compose -f compose.yaml -f admin-public.compose.yaml -f postgresql.compose.yaml)
"${stack[@]}" config --quiet
# First install on an empty target only
"${stack[@]}" run --rm --no-deps api-init
"${stack[@]}" up -d --wait api console
```

## Base stack

Ports, loopback only: API (main listener, strict mTLS) `127.0.0.1:18443`
(`NEPTONE_API_PORT`), enrollment listener `127.0.0.1:18444`
(`NEPTONE_ENROLL_PORT`). `make dev` refuses to start if another process
already listens on either port, since colima/Docker Desktop would otherwise
route host clients to it silently. `scripts/dev-stack.sh` renders
`config/{api,init}.json` into `.dev/config/` with `enrollment.enroll_address`
and `api_address` set to `localhost:<those ports>`, so the QR payload always
matches the published ports.

`make dev` (`scripts/dev-stack.sh up`) runs these steps:

1. `prep` (one-shot, devtools image, root) runs `neptone-pki` to create the
   three ML-DSA-65 roots of `docs/enrollment.md`: **server**, **listener** and
   **operator**. Under the listener root it creates the online **issuing
   intermediate** (180 days, rotated after 60). It issues the server leaf
   (DNS SAN only), the operator leaf `urn:neptone:operator:operator` under the
   operator root, and the `test-a`/`test-b` device leaves
   (`urn:neptone:device:*`) under the listener root, signed offline. Leaves
   last 168 h, the `neptone-pki` maximum, and are renewed after 96 h on the
   next `make dev`. The API TLS directory gets `cert.pem`, `key.pem`,
   `server-ca.pem`, `listener-ca.pem`, `operator-ca.pem`, `issuing-ca.pem` and
   `issuing-key.pem`, with no legacy `client-ca.pem`. `prep` also writes the
   operator bootstrap, sets volume ownership to 65532, and exports client
   bundles to `.dev/devices/`. If the volumes hold an older layout (single
   client CA, no layout marker, or a state database without a matching PKI),
   `prep` changes nothing and `make dev` stops and tells you to run
   `make dev-clean`.
2. `api-init` runs `neptone-api init`, only when the state volume has no
   database yet.
3. `indexer` scans every root of every library into the exchange volume:
   `books-main` (audiobook), `music-main` (music), and `mixed`, which is an
   audiobook primary root plus a music root. `podcast-publish` atomically
   publishes the offline RSS bundles into staging, and `podcast-indexer`
   inspects them. All of these run without a network.
4. `api` starts with a read-only root filesystem, all capabilities dropped and
   the exec readiness probe. Both listeners are published on loopback only.
   Its `transcode` section (`config/api.json`: Opus-in-MP4 and FLAC-in-MP4,
   4 GiB cache, 2 workers, 4 live streams) uses the image's static ffmpeg in
   `/usr/bin` and the `transcode-cache` volume (owned 65532, disposable, not
   under the backup volume) at `/var/cache/neptone/transcode`.
5. `smoke provision` uses the operator to bind `test-a` and `test-b` to
   account `listener` and grant all four libraries.
6. The refusal suite (`deploy/compose/e2e`, build tag `neptone_e2e`) is
   compiled into a static test binary in the toolbox image.
7. `smoke check` runs on the compose network and covers:
   - **Audiobooks:** a ranged fetch with strong-ETag SHA-256 verification and
     decode, the long-seek fixture from 7000 s (real corpus), and the mixed
     library's audiobook root.
   - **Podcasts:** episode playback.
   - **Music:** full pagination of tracks, albums and artists, every album
     detail, genres, and both library roots. For every codec (FLAC, MP3, AAC,
     ALAC, Vorbis, Opus, PCM) it makes an explicit `Range` request (206) and a
     full ranged fetch with decode. It checks artwork (every hash, every size
     for one), search, sync (snapshot and incremental), and playlists
     (idempotent replay, `If-Match`, 412 `stale_revision`, delete).
   - **Transcoding and downloads** (`neptone-http`, the header-capable test
     client): `GET /v1/me` reports Opus-in-MP4/FLAC-in-MP4 and the ladders;
     representations of a FLAC music track, a book and an episode; a live
     stream with `?profile=160&t=1` (streaming headers, decodes); the 96 kbps
     profile once cached served as a `206` range with the representation's
     SHA-256 as ETag; an album download at 96 with idempotent replay, long
     poll to `ready`, every file's SHA-256 checked against its ETag, a wrong
     digest refused (409) and `confirm`; the admin transcodes view; delete.
   - **Enrollment:** a code from the operator API, redeem over the enrollment
     listener with `neptone-pki redeem`, refusal of a consumed code with
     another key, `/v1/me`, renewal (the old key is refused after the new
     key's first use), and revoke (`403 device_denied`).
   - **Handshake refusals on both listeners:** a conventional curl client,
     then `tlstest.RunRefusalSuite`: TLS 1.2, classical and other hybrid
     groups, classical chains, raw ClientHellos, absent, classical and
     foreign-root client certificates, a leaf without its intermediate, and
     no resumption.
8. From the host it repeats the library list and a ranged fetch against
   `127.0.0.1:18443`, then redeems a fresh code using the payload's own
   addresses (`localhost:18444`) and calls `/v1/me` on `127.0.0.1:18443`. That
   is the path the iOS simulator takes.

There is only the strict transport profile: TLS 1.3, X25519MLKEM768, and
ML-DSA-65 chains in both directions. Development never runs weaker TLS.

## Fixture libraries

The stack mounts `fixtures/cache/<set>/libraries/{music-main,books-main,mixed,mixed-music}`
read-only. Each root has a `.neptone-library` sentinel naming its library, so
`mixed-music/.neptone-library` says `mixed`. The configuration
(`config/api.json`, `config/indexer.json`) is:

```json
"libraries":     {"music-main": "/media/music-main", "books-main": "/media/books-main", "mixed": "/media/mixed", "podcasts": ""},
"library_kinds": {"music-main": "music"},
"library_roots": {"mixed": {"music": "/media/mixed-music"}}
```

`mixed` is one library and one grant. Its audiobook primary root and its
music root are siblings that never overlap. The `podcasts` library is
podcast-only and is fed from `fixtures/cache/<set>/podcasts/bundles`. To mount
other media, set `NEPTONE_MEDIA_ROOT` (a directory with those four roots) and
`NEPTONE_PODCAST_BUNDLES`. One state volume must keep seeing the same media
tree, because the catalog refuses unexplained removals and podcast
generations are monotonic. `make dev` refuses to switch trees until you run
`make dev-clean`.

## Reaching the stack from the iOS simulator

The simulator shares the Mac's network stack, so `localhost` on the Mac is
`localhost` in the simulator.

The normal path is enrollment:

```sh
make enroll-code ACCOUNT=me DEVICE=sim-1
# prints: neptone://enroll?v=1&n=localhost&e=localhost:18444&a=localhost:18443&ca=...&c=...&x=...
```

Paste that text into the app. The code is valid for 10 minutes and works
once. The account is created if needed, as a listener account with all four
libraries granted. The app pins the server root by the `ca` hash, redeems on
`localhost:18444`, and then uses `localhost:18443` with its new leaf and
issuing intermediate. Leaves issued this way last 30 days
(`leaf_validity_days` in `config/api.json`), and the app can renew them.

| | |
| --- | --- |
| Main listener | `127.0.0.1:18443` (`NEPTONE_API_PORT`), loopback only |
| Enrollment listener | `127.0.0.1:18444` (`NEPTONE_ENROLL_PORT`), loopback only, no client certificate |
| TLS server name (SNI and verification) | `localhost` (`NEPTONE_SERVER_NAME`) |
| Server leaf SAN | exactly one DNS SAN, `DNS:localhost`. No IP or URI SANs |
| Trust anchor for the server | `deploy/compose/.dev/server-ca.pem` (the root whose DER SHA-256 is the QR `ca`) |
| Static test device | `deploy/compose/.dev/devices/test-a/{cert.pem,key.pem}`: `urn:neptone:device:test-a` under the listener root, account `listener` |
| Second device (resume/conflict tests) | `deploy/compose/.dev/devices/test-b/` |
| Operator (admin API only) | `deploy/compose/.dev/devices/operator/`: `urn:neptone:operator:operator` under the operator root |

Each device directory also holds `client-ca.pem`, `server-ca.pem`,
`fingerprint` (SHA-256 of the SPKI, as bound) and `uri`. `client-ca.pem` is
the bundle's own root and is the player's file name, not a TLS-directory file.
The client must offer TLS 1.3 with X25519MLKEM768 only and present an
ML-DSA-65 certificate. A client stack that cannot do that cannot connect, by
design. Static leaves are valid for 7 days. Run `make dev` again to renew
them; the fingerprint stays the same.

Reference client from the Mac:

```sh
deploy/compose/.dev/neptone-player -tls deploy/compose/.dev/devices/test-a \
  -name localhost -endpoint 127.0.0.1:18443 get /v1/me
```

## Extension points

Commented stubs in `compose.yaml` mark where these go:

- **Admin console**: the `console` service, added by the console work
  package. Loopback only, with its own `urn:neptone:console:<label>` leaf
  under the operator root.
- **Online podcast collector**: `podcast-collector` under an opt-in `online`
  profile, only after origin qualification (`docs/podcast-ingest.md`).
