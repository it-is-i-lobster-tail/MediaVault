# MediaVault with Docker Compose

One machine, three containers: the front door (the only published port),
the server (sign-in, video, the web app and the admin console) and the
media worker (the only one that opens media files). The database is a
SQLite file, or a PostgreSQL 18 you already run; Compose does not start
one.

## Start

Build the three images from the repository root (the worker builds its
own ffmpeg, about ten minutes the first time):

```sh
make -C video image-mediavault image-mediavault-media
docker build -t mediavault-frontdoor:dev core/frontdoor
```

Without `make` on the machine, the same builds are

```sh
docker build -f core/deploy/docker/mediavault.Dockerfile -t mediavault:dev .
docker build -f video/deploy/docker/mediavault-media.Dockerfile -t mediavault-media:dev .
```

Then, in this folder:

```sh
cp example.env .env      # set MEDIAVAULT_PUBLIC_URL and MEDIAVAULT_MEDIA_DIR
docker compose up -d
```

The first start makes a self-signed certificate for the host in
`MEDIAVAULT_PUBLIC_URL` (`tls/bundle.pem`; `tls/cert.pem` is the part to
trust on your devices). To use your own, put the leaf, its chain and the
key, in that order, into `tls/bundle.pem` before starting. It must be an
ECDSA P-256 certificate: the front door serves TLS 1.3 with
X25519MLKEM768 and AES-256-GCM and nothing else, so a client or
certificate that cannot do that is refused (`docker compose logs
frontdoor | grep tls_refused` says what a refused client offered).

## Where things live

| What | Setting | Belongs on |
| --- | --- | --- |
| Data: the database (with SQLite), artwork, subtitle caches | `MEDIAVAULT_DATA_DIR` (default: the Docker volume `data`) | fast storage (NVMe) |
| Object store: encrypted objects and the library keys' copies (`MEDIAVAULT_STORE=fs`) | `MEDIAVAULT_STORE_DIR` (default: the Docker volume `store`) | the large disks; back it up with the database |
| Media, read-only | `MEDIAVAULT_MEDIA_DIR` | the large disks |

The Docker volumes live under Docker's data root, wherever that is on
your machine; name a folder to put data on the fast disks. The set-up
container gives the folder you name to the service user (65532) and
makes it private to it.

The server's Go heap is capped by `MEDIAVAULT_SERVER_GOMEMLIMIT` (2GiB)
and it has no container memory limit on purpose: artwork it serves stays
in the page cache, which such a limit would cap too. The worker has a
hard limit, `MEDIAVAULT_MEDIA_MEMORY` (7g).

The worker's scratch (HLS segments, transcodes and the download
encode-ahead cache: plaintext media) is a tmpfs, never a disk; the worker
refuses to start on anything else. Its size, `MEDIAVAULT_MEDIA_SCRATCH_SIZE`
(3g), must cover the worker's HLS total (2 GiB), plus its download
cache, which is held beside that total (none by default), plus 512 MiB
for segments being written and the segments an encoded download always
keeps. Its pages count against the worker's memory limit, so
`MEDIAVAULT_MEDIA_MEMORY` must be the scratch size plus about 4g for
ffmpeg (a 2160p download encode and two transcodes). The worker gets no
swap (`memswap_limit` equals its memory limit), so decrypted media never
reaches a swap device; the worker refuses to start when its caps do not
fit in the scratch size.

## Sign-in

Nobody can sign in until one method is configured. Put the settings in
`mediavault.env` beside `compose.yaml` and each secret in a file under
`secrets/` (readable by user 65532), then `docker compose up -d` again.

Keycloak or another OIDC issuer (register
`<public url>/core/v1/auth/oidc/callback` as the client's redirect URI
there):

```sh
MEDIAVAULT_OIDC_ISSUER=https://id.example.com/realms/home
MEDIAVAULT_OIDC_CLIENT_ID=mediavault
MEDIAVAULT_OIDC_CLIENT_SECRET_FILE=/run/mediavault/secrets/oidc-client-secret
# The web app's two pages, then the apps.
MEDIAVAULT_OIDC_REDIRECTS=https://media.home.arpa:8443/auth/callback,https://media.home.arpa:8443/admin/auth/callback,cuemark://auth/callback,neptone://auth/callback
```

Emailed codes through an SMTP relay:

```sh
MEDIAVAULT_SMTP_ADDR=smtp.example.com:587
MEDIAVAULT_SMTP_FROM=MediaVault <media@example.com>
MEDIAVAULT_SMTP_USERNAME=media@example.com
MEDIAVAULT_SMTP_PASSWORD_FILE=/run/mediavault/secrets/smtp-password
```

Every `MEDIAVAULT_*` setting in `video/README.md` can go in that file.
Passkeys work once you are signed in, when the public URL is https with a
host name.

## The first admin

Either sign in and enter the one-time setup code the server logs while no
admin exists (`docker compose logs server | grep setup_code`) on the
account page, or create one directly:

```sh
docker compose run --rm server user create --admin --email you@example.com
docker compose run --rm server user create --admin --oidc-subject <subject at the issuer>
```

Then open `<public url>/admin`, add a library (its folder is named
`media:<folder inside MEDIAVAULT_MEDIA_DIR>`) and scan it.

## PostgreSQL

Compose does not run a database. To use a PostgreSQL 18 you already have
instead of the SQLite file, create an empty database and a user for it
there, put the connection string into `secrets/postgres-url` (readable by
user 65532):

```
postgres://mediavault:<password>@db.home.arpa:5432/mediavault?sslmode=verify-full
```

and start with

```sh
docker compose -f compose.yaml -f postgres.yaml up -d
```

or add `COMPOSE_FILE=compose.yaml:postgres.yaml` to `.env`. Choose before
the first start. The server offers the hybrid post-quantum key exchange
on that link and logs what the database agreed;
`MEDIAVAULT_POSTGRES_PQC=require` in `.env` refuses a link without it
(the database needs `ssl_groups = 'X25519MLKEM768'`).

The database's certificate must be one the server can check: ECDSA or
RSA. A PostgreSQL that presents only an ML-DSA certificate is refused in
the handshake (`tls: handshake failure`; the database logs `no suitable
signature algorithm`), because Go's TLS does not verify ML-DSA
certificates yet. So on this link the key exchange is post-quantum and
the certificate is classical.

## Backups and upgrades

Back up Postgres your usual way; MediaVault has no backup command.
Back up `secrets/keys`, the key file the setup service makes on the
first start (MEDIAVAULT_KEY_FILE), apart from the data: its root key
wraps the library keys, so without it the encrypted media cannot be
read. Every server secret is derived from its `server` line, so a key
file with another server line voids outstanding sign-in and pairing
codes, play and download URLs and sync cursors (clients sign in, start
playback or sync again). Artwork and subtitle caches need no backup: a
scan rebuilds them.

To upgrade: back up, build or pull the new images, `docker compose up -d`.

## What is not here yet

- Music, audiobooks and podcasts. The server has them (`MEDIAVAULT_AUDIO_CONFIG`),
  but their scanner needs an ffprobe that reads audio files, which the
  worker image's trimmed ffmpeg does not; `/v1` answers 404 until that
  image exists.
- GPU transcoding (the worker runs in software here).
- The admin console on its own address: it shares the front door with the
  media pages, under `/admin`.

## Test

```sh
core/deploy/compose/test.sh [mediavault-image] [frontdoor-image]
```

starts the stack on SQLite and then against a PostgreSQL beside it,
without the worker,
and checks it through the front door: the certificate, the TLS profile,
the API, the console, an admin made from the command line, and that nothing but the front door is published.
