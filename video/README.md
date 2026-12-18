# MediaVault

MediaVault is a video server written in Go. It scans folders of films, TV shows
and downloaded YouTube channels, works out what each file is from its name,
Kodi NFO and yt-dlp `info.json` sidecars, probes the files and makes artwork
with ffmpeg, and serves the result through its own HTTP API
(`api/video.yaml`, OpenAPI 3.0). It is built for one future native SwiftUI
app for iOS, iPadOS, macOS and tvOS. It is not compatible with Jellyfin and
has no web interface; administration is the CLI and the admin API.

Media files are treated as untrusted. Only the separate media worker process
runs ffprobe and ffmpeg on them; the server never decodes media or images, and
every file access goes through `os.Root` on a configured media root. Sign-in is
by OpenID Connect (MediaVault brokers it for the app and the CLI), by a code sent
by email, by passkey, or, for a TV, by a pairing code approved on another
signed-in device; there are no passwords.

## Status

All seven phases (0 to 6) are built. What works today:

- OIDC sign-in for the CLI (and later the app) through MediaVault as a broker,
  device sessions with rotating refresh tokens, a one-time setup code to claim
  the first admin.
- Libraries of three kinds (movies, shows, youtube) over named media roots;
  scans with naming rules, NFO/info.json, external subtitles, local artwork,
  probing and three artwork sizes made by the worker; a scan report for
  everything a person should look at.
- Browse, search, home, per-user watched/favourite state, per-user library
  access, admin routes for users, libraries and scans.
- Playback (phases 2 to 4): play sessions that pick direct play or HLS from
  the client's capabilities; signed media URLs; direct play with byte ranges;
  HLS repackaging to fragmented MP4 (video copied, audio copied or converted:
  TrueHD, DTS and PCM losslessly to FLAC for clients that take it, else to
  E-AC-3 or AAC) by the worker; video the client cannot take as it is
  (codec, size, interlacing, bit depth, bit rate) transcoded to an H.264
  ladder of up to four variants, on a GPU when the worker has one (NVIDIA
  NVENC; Intel integrated and Arc or AMD through VA-API on Linux; Apple
  silicon through VideoToolbox with the worker on macOS) and fewer live
  sessions use it than its pool holds, else in software (the session's
  `video.encoder`, `nvenc`, `vaapi`, `videotoolbox` or `software`, fixed
  for its life); WebVTT subtitles; playback
  progress with continue watching and next up; a server-sent event stream
  (`GET /api/v1/events`) for user data, playback and library changes.
- `mediavaultctl` for all of the above, including `play`, `progress`, `stop`,
  `events` and the scripted checks `check playback`, `check progress` and
  `check downloads`.
- Deployment (phase 5): two hardened container images, a Helm chart for the
  restricted Pod Security Standard with default-deny network policies and
  GPU settings, `mediavault-video backup`, and tests that every earlier schema
  upgrades (see [Deployment](#deployment)).
- Sign-in without a browser and keeping libraries current (phase 6): 8-digit
  codes by email through an SMTP relay, passkeys (WebAuthn, with the
  apple-app-site-association file for the app), TV pairing by code, servers
  with no OIDC at all, a file watcher that scans a library once its changes
  go quiet, and scheduled scans.

What does not exist: HDR transcoding (HDR video the client cannot take is
refused with `playback_unsupported`; it is not tone-mapped). What has not
been proven outside the tests: GPU transcoding on real hardware (NVIDIA,
Intel, AMD or Apple; see [Checking on a GPU host](#checking-on-a-gpu-host)), email through
a real mailbox (the tests use a fake relay), passkeys from an Apple device
(the tests use a software authenticator), and pairing on a real TV.

## Binaries

| Binary | Role |
| --- | --- |
| `mediavault-video` | The server: database, users, libraries, metadata, the API. `mediavault-video serve` (the default), plus local commands that work on the database directly: `user create` (`--email`, `--admin`, `--oidc-subject`), `user list`, `user set-admin`, `user set-downloads` (and `user create --no-downloads`), `backup`, `restore`, `version`, `healthcheck`. |
| `mediavault-media` | The media worker. The only process that runs ffprobe/ffmpeg. No database, no secrets, no outbound network; it answers `mediavault-video` over HTTP. |
| `mediavaultctl` | The CLI: sign-in, browsing, admin commands and scripted checks. Talks only to the public API. |

`make build` builds all three into `bin/` with `CGO_ENABLED=0 -trimpath
-ldflags='-s -w -buildid='`; two builds of the same commit are byte for byte
identical (CI checks this). Go 1.26 is required; ffmpeg and ffprobe must be on
the worker's `PATH` or configured.

## Run it locally

These commands start a worker and a server against a generated fixture
library with a throwaway data directory:

```sh
make build
D=$(mktemp -d)                                  # throwaway; delete when done
go run ./tools/fixtures -out "$D/fixtures"      # about 14 MB, needs ffmpeg
mkdir -p "$D/data" "$D/scratch"

MEDIAVAULT_MEDIA_ROOTS="fx=$D/fixtures" \
MEDIAVAULT_MEDIA_LISTEN=127.0.0.1:8081 \
MEDIAVAULT_MEDIA_SCRATCH="$D/scratch" \
  ./bin/mediavault-media &

MEDIAVAULT_DATA_DIR="$D/data" \
MEDIAVAULT_MEDIA_ROOTS="fx=$D/fixtures" \
MEDIAVAULT_LISTEN=127.0.0.1:8080 \
MEDIAVAULT_LOG_FORMAT=text \
  ./bin/mediavault-video serve &

./bin/mediavaultctl --server http://127.0.0.1:8080 server
MEDIAVAULT_LISTEN=127.0.0.1:8080 ./bin/mediavault-video healthcheck
```

`mediavaultctl server` prints the server name, version, which sign-in methods
are enabled (OIDC, email, passkey) and whether setup is still required.
Without an issuer or an SMTP relay the server runs but nobody can sign in, so
every other command answers "not signed in".

### Sign-in without OIDC

Every sign-in, account and device route is in the MediaVault core API
(`/core/v1`, `core/api/core.yaml`), which the other MediaVault apps share;
the video API at `/api/v1` takes the access tokens it issues.

An SMTP relay is enough. Add to the server's environment (the password, if
the relay wants one, only ever from a file):

```sh
MEDIAVAULT_SMTP_ADDR=smtp.example.com:587
MEDIAVAULT_SMTP_FROM='MediaVault <media@example.com>'
MEDIAVAULT_SMTP_USERNAME=media@example.com
MEDIAVAULT_SMTP_PASSWORD_FILE=/path/to/smtp-password
```

create the first admin in the database, then sign in with the code the
message brings:

```sh
MEDIAVAULT_DATA_DIR="$D/data" ./bin/mediavault-video user create --admin --email you@example.com
mediavaultctl --server http://127.0.0.1:8080 login --email you@example.com
# If you@example.com has an account on ..., a code of 8 digits, valid for 10m0s, is on its way.
# Request id: Q2... (to enter the code later: login --email you@example.com --request-id Q2... --code N)
# Code: 12345678
```

Each request for a code gets a request id, and a code works only with the
id of the request that sent it (and the address). `login --email` keeps
the id in memory while it asks for the code; to enter a code later,
`login --email ADDR --request-id ID --code N` checks it without sending a
new one. Every failure (unknown address, wrong, used or expired
code, a code killed by five wrong tries) is the same `invalid_email_code`,
and an address without an account gets the same answer and no mail. Further
users: `mediavaultctl admin user create --email them@example.com` (the display
name defaults to the address); new users see no library until granted one.
The setup code (`setup claim`) works the same way without OIDC.

An email is a sign-in address only an admin sets, and only on an account
without an OIDC identity: the issuer's email claim is never copied, a user
created with `--oidc-subject` cannot also get `--email`, and setting one on
an OIDC-linked user is refused (`email_oidc_linked`). An address must be
one the mail sender delivers to: ASCII only, no `, ; < > " ( ) : \ [ ]`,
no spaces.

Every request makes its own code, tied to its request id; nothing depends on
where the request comes from. Five wrong tries kill that one code, and no
other. Per address, at most 10 codes go out an hour and 30 a day, and 20
may be live at once; the server holds at most 10000 live codes and makes at
most 100000 a day. Past any of these, a request gets the usual answer and
no mail, and the server logs a warning naming the address only by a keyed
hash. The counts come from the database (a used or dead code is kept 24
hours for them), so a restart does not reset them. Requests are also
limited per client IP (429).

What someone who knows your address can still do, stated plainly: by
asking about 30 times a day they can keep it from receiving new codes
indefinitely, and those messages do arrive in your mailbox. A code you
already hold keeps working, and the ways in meanwhile are a passkey,
another sign-in method, or an admin. Guessing is bounded by the codes:
at most 30 a day, five tries each, 150 guesses a day per address against
10^8 possible codes.

Passkeys need a public URL whose host is a name, not an IP address: an https
`MEDIAVAULT_PUBLIC_URL` (or `http://localhost:PORT` for development); the
relying party id is its host and the only accepted origin its origin.
User verification is required at registration and at every sign-in (an
assertion without it is refused); a passkey registered without user
verification is refused at sign-in and has to be registered again.
mediavaultctl stands in for the app with a software authenticator for tests
(an ES256 key in `<profile>.passkey.json`, 0600, next to the profile; it
reports user verification but verifies nobody), so give it `--server` set to the public URL:

```sh
mediavaultctl --server https://media.example.com login --email you@example.com
mediavaultctl passkey register --name laptop
mediavaultctl passkey list                      # * marks the one this profile holds
mediavaultctl logout
mediavaultctl login --passkey
mediavaultctl passkey rename ID "old laptop"
mediavaultctl passkey remove ID                 # sessions it signed in stay
```

`MEDIAVAULT_APPLE_APP_IDS=TEAMID.bundle.id` lists the apps allowed to use the
server's passkeys at `/.well-known/apple-app-site-association` (a 404 when
unset); a reverse proxy must pass that path through without a redirect.

A TV signs in with a pairing code that someone approves from a device that is
already signed in; the TV's session belongs to the approver, as a new device:

```sh
mediavaultctl --profile tv pair start           # shows ABCD-EFGH and waits
mediavaultctl pair lookup ABCD-EFGH             # (elsewhere) which device asks, from which address, when
mediavaultctl pair approve ABCD-EFGH            # shows the same and asks (--yes skips; required without a terminal); or: pair deny
```

The TV gets a session of the approver's account, admin rights included:
`pair approve` says so when the approver is an admin. A session that was
itself signed in by pairing cannot approve another pairing
(`paired_session_cannot_approve`) nor register a passkey
(`paired_session_cannot_register`); every device in `devices` shows how it
signed in (`oidc`, `email`, `passkey`, `pairing`). At most 20 pairings, and
20 passkey sign-in ceremonies, wait per network (an IPv4 address or an
IPv6 /56), 10000 in all; behind a proxy that is not in
`MEDIAVAULT_TRUSTED_PROXIES` every client looks like the proxy, so those 20
are server-wide (the server logs a warning, at most hourly, when it sees
`X-Forwarded-For` from an untrusted peer). Device names and versions,
passkey names and display names are refused when they hold control or
format characters (bidi overrides included; the joiners U+200C and U+200D
are allowed).

A code lives 10 minutes and is gone once used; `pair start` polls at the
interval the server gives and never prints the TV's secret device code.

To sign in you need an OIDC issuer and a confidential client registered with
it whose redirect URI is `<public url>/core/v1/auth/oidc/callback`, for example
`http://127.0.0.1:8080/core/v1/auth/oidc/callback` locally (plain http is
accepted only for loopback hosts). Then add to the server's environment:

```sh
MEDIAVAULT_PUBLIC_URL=http://127.0.0.1:8080
MEDIAVAULT_OIDC_ISSUER=https://id.example.com
MEDIAVAULT_OIDC_CLIENT_ID=mediavault
MEDIAVAULT_OIDC_CLIENT_SECRET_FILE=/path/to/client-secret
```

The CLI's own redirect is MediaVault's, not the issuer's: `mediavaultctl login`
listens on `http://127.0.0.1:<any port>/callback`, which the default
`MEDIAVAULT_OIDC_REDIRECTS` (`http://127.0.0.1/callback`, any port) allows. While
no admin exists the server logs a one-time setup code; after `mediavaultctl
login`, run `mediavaultctl setup claim CODE`. Alternatively `mediavault-video user create
--display-name NAME --admin --oidc-subject SUB` creates an admin directly in
the database (it needs `MEDIAVAULT_DATA_DIR` and `MEDIAVAULT_OIDC_ISSUER` set).

Then, as admin:

```sh
mediavaultctl admin libraries create --name Movies --kind movies --folder fx:movies
mediavaultctl admin users set-libraries --all USER_ID
mediavaultctl admin scan start Movies --wait
mediavaultctl items
```

`admin scan start --force` lifts the two brakes that protect against a
vanished disk (a folder that suddenly holds no video, or one where 90% or more
of 20+ files vanished at once); see `StartScanRequest` in the spec.

### Playback

```sh
mediavaultctl play ITEM_ID --device-profile appletv-4k   # prints the session and its URL
mediavaultctl play fetch SESSION_ID                       # downloads a little to verify it
mediavaultctl progress SESSION_ID 600000                  # position in ms (--paused)
mediavaultctl stop SESSION_ID
mediavaultctl events --count 5                            # print the event stream
```

Device profiles (`iphone`, `ipad`, `mac`, `appletv-hd`, `appletv-4k`,
`limited`, and `h264-1080`, a browser-like device that plays only H.264 up
to 1080p) claim the capabilities of that class of device; `--prefer hls`
forces HLS for testing, and `--max-video-bit-rate` and `--max-height` lower
the profile's limits (to see a transcode's ladder shrink). A transcoded
session prints its source, its encoder and its variants. When the video of
a GPU session (`nvenc`, `vaapi`, `videotoolbox`) cannot be served (the GPU gone, or a file it will not
take), it answers `playback_unsupported` and new sessions are software for
a while (that file's for 10 minutes); `play` and `check playback` then
start one new session by themselves and say so. Two scripted checks exercise everything a player
would:

```sh
mediavaultctl check playback        # every playable item with every profile
mediavaultctl check playback --profiles mac,limited --max 10
mediavaultctl check progress --peer B   # B: a second profile signed in as the same user
mediavaultctl check downloads --item ID --levels highest,low   # download levels of one item
```

`check playback` creates a session per item and profile and verifies direct
play byte ranges, or the master and every rendition playlist, init, first,
middle and last segments and every subtitle (with ffprobe on `PATH` it also
parses the downloaded segments), then stops the session and checks its URLs
stop working. For a transcode it checks every variant: H.264 at the
advertised size, each fetched segment starting on a keyframe at its planned
time, and two segments made by different encoder runs (a late one fetched
first, then the one before it) joining without a gap. A server behind a reverse proxy's path prefix is given with
the prefix (`--server https://host/mediavault`); play session URLs are paths
that the client appends to that base URL. `check progress` reports progress on this device and checks it
reaches the peer's event stream and continue watching, and that finishing an
episode marks it played and moves next up on. `check downloads` reads an
item's download options (the first playable item by default) and, for each
level, wants an unavailable one refused at create with its reason, and an
available one fetched whole (`download fetch`'s checks, an encoded level's
CODECS against its init segment), an encoded grant `ready` at once with
`encoded_segments` complete after the fetch and its video estimate under
its ceiling; it deletes every grant it made. Encoding a level can take
a while.

## Media roots and links

MediaVault and the worker open every file through the media root it belongs to
(`MEDIAVAULT_MEDIA_ROOTS`), and nothing outside a root can be reached. So:

- A **hard link** works anywhere, since it is the file itself.
- A **symbolic link to a file** works when its target is inside the same
  media root.
- A **symbolic link that leaves the media root**, and any symbolic link to a
  folder, is skipped. The scan report lists it as `symlink_skipped`.

If your downloads are elsewhere, either hard-link them into the library (both
must be on one file system), or add the download folder as a media root of
its own and give the library a folder in it. Mount the same paths into the
worker.

## Deployment

### Images

Two images, both on distroless (no shell), running as UID/GID 65532:

| Image | Contents | Size (linux/arm64, local build) |
| --- | --- | --- |
| `mediavault` (`core/deploy/docker`) | `/mediavault` (the one server; entrypoint, default command `serve`), `/mediavaultctl` and the web app's build in `/web`, static, on `distroless/static`. `HEALTHCHECK` runs `mediavault healthcheck`. | not measured |
| `mediavault-media` | `/mediavault-media`, `/usr/local/bin/ffmpeg` and `ffprobe`, on `distroless/cc` (glibc). | 104 MB |

`make images` builds both for the local platform as `mediavault:dev` and
`mediavault-media:dev` (the first worker build compiles ffmpeg, about 10
minutes; Docker's cache keeps it). The worker's ffmpeg is built from pinned,
SHA-256-checked sources (FFmpeg 9.1, x264, x265 4.1 (8-bit and 10-bit in
one library, for encoded downloads), dav1d, nv-codec-headers 12.1; no
CUDA toolkit) with `--disable-everything` and only the demuxers, decoders,
filters, encoders and muxers the worker uses; everything is linked
statically except glibc and libva, so the NVIDIA driver libraries the node
provides can be loaded. For VA-API the image carries libva and Debian's
user-space drivers (Intel's media driver on amd64, Mesa's for AMD) with
the libraries they load; the node provides only the kernel driver and the
device. The worker's start-up check refuses to start if a required
piece is missing. x264 has no release tarballs: the pinned commit is
fetched with git and checked by commit id and tree hash (GitLab's
on-the-fly archives are not byte-stable), and the tarball made from it is
checked against the tree hash again before the build. The build stage's
Debian packages (compilers, nasm, meson) are not pinned: the ffmpeg binary
is verified by its sources, not bit-reproducible. `make image-sources`
exports the verified source tarballs with `SHA256SUMS` into `dist/sources`.

`make images-smoke` runs both images together the way they are meant to
run (read-only root, every capability dropped, `--user 65532`, the worker
on a network with no way out) and drives a sign-in, scans, browsing and
direct, HLS copy and software transcode playback through the image's own
`mediavaultctl`. `make images-gotest` runs the mediaworker tests against the
image's ffmpeg.

Releases: `.github/workflows/release.yml` runs on a `vX.Y.Z` tag, and
only if the `ci` workflow succeeded on the tagged commit and `Chart.yaml`'s
`appVersion` is `X.Y.Z`. It builds both images for linux/amd64 and
linux/arm64 (cold, without a build cache), pushes them to
`ghcr.io/it-is-i-lobster-tail/mediavault` and `.../mediavault-media` by digest,
tags each multi-arch index `X.Y.Z` (the chart's default) and `vX.Y.Z`, and
signs it with cosign (keyless) recursively: the index and every manifest
in it. BuildKit's SLSA provenance (`mode=max`) and SPDX SBOM are
attestation manifests inside that index, so they are covered by those
signatures; they are not separate cosign or GitHub attestations (GitHub
artifact attestations are unavailable to a private repository). It has
never run: no tag exists yet, and the amd64 images have not been built
locally; only CI's `images` and `chart` jobs build them, on amd64 runners.

**Licence of the worker image.** libx264 and libx265 are GPL, so the ffmpeg in
`mediavault-media` is GPL-2.0-or-later as built. The licence texts of
everything linked are in the image under `/usr/share/licenses`, with a
`NOTICE` (a written offer) pointing at the corresponding source: every
release publishes, as assets of its GitHub release, the exact source
tarballs the worker's ffmpeg is built from (FFmpeg, x264, x265, dav1d,
nv-codec-headers), their `SHA256SUMS` and the worker's Dockerfile, which
is the complete build script. MediaVault's own code does not link ffmpeg; it
runs it as a separate program.

### Helm chart

`../core/deploy/chart/mediavault` installs the server (one replica, `Recreate`: SQLite
has one writer, and the data claim is ReadWriteOnce with either database), the worker (a Deployment and a ClusterIP Service only the
server may reach), their ConfigMaps, the data claim, network policies and,
optionally, an Ingress and the backup CronJob. Every pod passes the
restricted Pod Security Standard: non-root 65532, RuntimeDefault seccomp,
no privilege escalation, read-only root, all capabilities dropped, no
service-account token. Every `MEDIAVAULT_*` variable is set from a value or
derived; secrets come only from existing Secrets, mounted as files.

```sh
kubectl create secret generic mediavault-oidc --from-file=client-secret=./client-secret
helm install cm ../core/deploy/chart/mediavault -n media \
  --set server.publicURL=https://media.example.com \
  --set server.oidc.issuer=https://id.example.com \
  --set server.oidc.clientID=MediaVault \
  --set server.oidc.clientSecret.existingSecret=mediavault-oidc \
  --set 'networkPolicy.oidc.cidrs={203.0.113.10/32}' \
  --set media.roots[0].name=films --set media.roots[0].existingClaim=films \
  --set ingress.enabled=true --set ingress.host=media.example.com \
  --set 'server.trustedProxies={10.244.0.0/16}'   # the ingress controller's pods
kubectl -n media logs deploy/cm-mediavault | grep setup_code   # first admin
```

The main values (`values.yaml` documents all of them; `values.schema.json`
and the chart's own checks fail the render with a message naming the value):

| Value | Default | Meaning |
| --- | --- | --- |
| `server.image`, `worker.image` | `ghcr.io/it-is-i-lobster-tail/mediavault` and `.../mediavault-media`, tag = appVersion | `repository`, `tag`, `digest` (`sha256:...`; used instead of the tag when set), `pullPolicy`. `imagePullSecrets` applies to both. |
| `server.publicURL` | none | `MEDIAVAULT_PUBLIC_URL`; required with an issuer. Passkeys need it with https and a host name (an IP address renders, but the server then turns passkeys off). |
| `server.oidc.*` | none | `issuer`, `clientID`, `clientSecret.existingSecret`/`key`, `scopes`, `redirects`, `adminGroup`, `groupsClaim`, `autoProvision`. |
| `server.urlSigningKey.existingSecret` | none | URL-signing key from a Secret; empty = generated into the data directory (and backed up). |
| `server.authKey.existingSecret` | none | `MEDIAVAULT_AUTH_KEY_FILE` from a Secret (at least 32 bytes); empty = generated into the data directory (not backed up: see [Backups](#backups-and-restore)). |
| `server.caBundle.configMap` | none | Extra CA certificates (PEM) for outbound TLS, e.g. a private issuer's or the database's. The backup job gets them too. |
| `server.hostAliases` | none | Extra `/etc/hosts` entries (`ip`, `hostnames`) for the server and the backup job, for an issuer or database the cluster's DNS does not know. |
| `server.smtp.*` | none | Email sign-in: `addr` (`host:port`), `from` (required with `addr`), `username` with `password.existingSecret`/`key`, `tls` (`starttls` or `tls`), `caBundle.configMap`/`key` (CAs that replace the system roots for the relay), as the `MEDIAVAULT_SMTP_*` variables. With the server's network policy on, `networkPolicy.smtp.cidrs` (holding the relay's port in `.ports`) or `extraEgress` is required. |
| `server.appleAppIds` | `[]` | `MEDIAVAULT_APPLE_APP_IDS` (`TEAMID.bundle.id`). When set and `ingress.path` is not `/`, the Ingress also routes `/.well-known/apple-app-site-association` (Exact) to the server. |
| `server.watch.*`, `server.scanInterval`, `server.scanMissingGrace` | server defaults | `mode` (`auto`, `poll`, `off`), `pollInterval` (at least `1s`), `quiet` (`0` to `1h`), `maxDirs` (0 to 10000000), `scanInterval` (`0` or at least `1m`), `scanMissingGrace` (`0` to `720h`): the `MEDIAVAULT_VIDEO_WATCH*`, `MEDIAVAULT_VIDEO_SCAN_INTERVAL` and `MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE` variables. inotify does not see changes other NFS clients make (only `auto`'s slow poll, every 10 x `pollInterval`, does): use `poll` for NFS roots changed elsewhere. inotify watches count against the node's `fs.inotify` limits. |
| `server.downloads.*` | server defaults | Offline downloads: `enabled`, `levels` (a list of `highest`, `high`, `medium`, `low`), `lossyHDR`, `maxPerDevice` (1 to 10000), `lifetime` (`1h` to `8760h`): the `MEDIAVAULT_VIDEO_DOWNLOADS*` variables. `worker.config.maxDownloadJobs` is `MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS`; `worker.config.maxDownloadEncodes`, `downloadX265Preset`, `downloadCRFHigh`/`Medium`/`Low`, `downloadMaxRateHigh`/`Medium`/`Low` and `downloadCacheBytes` are the `MEDIAVAULT_MEDIA_DOWNLOAD_*` encode variables (the cache counts toward the worker's scratch `sizeLimit`). |
| `server.trustedProxies` | `[]` | `MEDIAVAULT_TRUSTED_PROXIES`, e.g. the ingress controller's pod CIDR: addresses or CIDRs, at least /8 (IPv4) or /16 (IPv6), as the server requires. Required with `ingress.enabled`: behind an ingress without it every client looks like the controller, so per-IP limits become server-wide. |
| `server.allowUntrustedProxy` | false | `true` accepts an Ingress without `server.trustedProxies`, with that consequence. |
| `server.goMemLimit`, `server.resources` | `2Gi`; 1Gi/8Gi | `GOMEMLIMIT` for the server is `goMemLimit`, its heap ceiling, not a share of the memory limit: the limit also holds the page cache of the files the server reads (artwork). It may not exceed `limits.memory`; empty derives it as 90% of the limit. |
| `worker.resources` | 512Mi/4Gi and 4 CPUs | `GOMEMLIMIT` is set to 90% of the memory limit. The worker's job slots default to half its CPU limit. |
| `worker.scratch.*` | 20Gi emptyDir | `sizeLimit`, `medium` (`Memory` counts against the memory limit), or `existingClaim` to put the scratch on a claim of yours (fast storage) instead of the node's disk. |
| `frontdoor.*` | off | The strict TLS front door (`core/frontdoor`) as a second container of the server's pod, with its own Service (`service.type` LoadBalancer, `port` 443, `nodePort` chosen by the cluster unless set, `externalTrafficPolicy` Local): `enabled`, `image`, `tls.existingSecret`/`key` (the PEM bundle: ECDSA P-256 leaf, chain, key; required), `allowFrom` (who the network policy lets in; everyone), `resources`. The server then trusts the pod's loopback as its proxy. |
| `worker.replicas` | 1 | Extra replicas are warm standbys (an HLS job lives in one worker process; the Service uses ClientIP affinity). With a GPU each replica holds its own GPUs, so more than one needs `worker.gpu.allowMultipleReplicas=true`. |
| `worker.config.*` | worker defaults | The `MEDIAVAULT_MEDIA_*` settings, with the worker's own ranges; the HLS scratch caps default to 80% of `worker.scratch.sizeLimit` (20Gi emptyDir; with `medium: Memory` it may not exceed the memory limit). |
| `worker.gpu.*` | disabled | See [GPU](#gpu). |
| `media.roots` | required | Named roots, each exactly one of `existingClaim`, `nfs: {server, path}` or `hostPath: {path}` (optional `subPath`), mounted read-only into both pods at `media.mountBase/<name>` (`/media`; never over the chart's own mounts or system directories). For nfs and hostPath the chart creates a static PersistentVolume and a claim bound to it, because restricted pods may mount only claims; that needs cluster-scoped rights at install. Generated claim names get a short hash of the root name when it had to be changed or shortened. |
| `media.allowHostPath` | false | Required for hostPath roots; see below. |
| `database.type` | `sqlite` | `MEDIAVAULT_DATABASE`: `sqlite` (a file on the data claim) or `postgres` (an external PostgreSQL 18). With `postgres`, `database.postgres.url.existingSecret`/`key` names the Secret holding the connection URL (mounted as `MEDIAVAULT_POSTGRES_URL_FILE` into the server and the backup job), and `networkPolicy.postgres` must say where the database is. The data claim is still needed: artwork, subtitle caches and keys stay files. |
| `database.postgres.pqc` | `prefer` | `MEDIAVAULT_POSTGRES_PQC`: `require` refuses a database link that is not post-quantum (see the variable). |
| `persistence.data` | 10Gi RWO, kept on uninstall | The data directory's claim, or `existingClaim`. |
| `backup.*` | disabled | See [Backups](#backups-and-restore). |
| `rolloutToken` | none | Any new value restarts the server and worker pods; see below. |
| `networkPolicy.enabled` | true | The server's own policy. The default deny (every pod of the release) and the worker's policy are always rendered; `false` leaves the server out of the default deny, unrestricted. |
| `networkPolicy.ingressController` | the `ingress-nginx` namespace and pods | Who may reach the server's port; `extraIngressFrom` adds peers. |
| `networkPolicy.dns` | kube-dns in kube-system | The server's DNS, by pod label; `dns.ipBlocks` adds CIDRs. |
| `networkPolicy.oidc.cidrs`, `.smtp.cidrs` | none | Where the server may connect outside the cluster (ports 443 / 587); `extraEgress` adds rules. With an issuer set, one of `oidc.cidrs` or `extraEgress` is required; with `server.smtp.addr`, one of `smtp.cidrs` or `extraEgress`. |
| `networkPolicy.postgres` | none, port 5432 | With `database.type=postgres`: the database by `cidrs` and/or `peers` (NetworkPolicyPeer entries, e.g. a namespace and pod selector for an in-cluster database), on `ports`, for the server and the backup job. One of the two is required (`extraEgress` covers the server only). |
| `ingress.*` | disabled | `className`, `host` (a lower-case DNS name, no scheme or port), `path`, `tlsSecret`, `annotations`. |

Network policy, as rendered and as the cluster test checks it: the server
accepts its port from the ingress controller and the extra peers only, and
may reach the worker's port, DNS, and the issuer and SMTP CIDRs (or
`extraEgress`); the worker accepts only the server's pods on its port and
has no egress rule at all, so it reaches nothing, not even DNS; the backup
job has no network, except, with `database.type=postgres`, DNS and the
database. DNS is allowed to the kube-dns pods by label: with
NodeLocal DNSCache, or any resolver outside the pod network, the pods ask a
link-local or node address no selector matches, so list it in
`networkPolicy.dns.ipBlocks` (e.g. `169.254.20.10/32`). Traffic through a
NodePort or LoadBalancer Service usually arrives SNATed to a node address
(`externalTrafficPolicy: Cluster`), which the ingress-controller selectors
do not match: allow it with its own `extraIngressFrom` entry (an `ipBlock`
of the nodes' CIDR).

hostPath roots need `media.allowHostPath: true` and may not be `/` or be,
hold or sit under `/run`, `/var/run`, `/var/lib`, `/proc`, `/sys`, `/dev` or
`/etc`; `hostPath.nodeAffinity` (a `local` volume's `nodeAffinity`) pins the
pods to the nodes holding the directory. Know what it grants: a
PersistentVolume cannot be read-only, so anyone who can create pods in the
namespace can mount that claim read-write, and a read-only mount does not
stop a process from connecting to a Unix socket under the path.

Email sign-in needs no issuer: give the relay and the sender, the
password from a Secret, and let the server reach the relay:

```sh
kubectl create secret generic mediavault-smtp --from-file=password=./smtp-password
helm upgrade cm ../core/deploy/chart/mediavault -n media --reuse-values \
  --set server.smtp.addr=smtp.example.com:587 \
  --set 'server.smtp.from=MediaVault <media@example.com>' \
  --set server.smtp.username=media@example.com \
  --set server.smtp.password.existingSecret=mediavault-smtp \
  --set 'networkPolicy.smtp.cidrs={198.51.100.25/32}'
```

The file watcher runs in the server pod: `auto` uses inotify on the
read-only media mounts, which sees changes made through the node's own
mount (a local disk, a hostPath, NFS written from that node) but not those
other NFS clients make; `auto` then still finds them with its slow poll
(10 x `server.watch.pollInterval`), and `poll` lists every library at the
interval itself. The node's `fs.inotify.max_user_watches` and
`max_user_instances` (one instance per library) bound inotify; a library
that does not fit is polled, with a warning in the log.

Secrets, the CA bundle and the configuration are read once, at start. A
ConfigMap change rolls the pods by itself; a rotated Secret does not:
`helm upgrade ... --reuse-values --set rolloutToken=$(date +%s)` restarts
the server and worker pods.

`worker.gpu.nodeSelector` is merged over `worker.nodeSelector` (a key in
both takes the GPU's value).

### GPU

`worker.gpu.vendor` is `nvidia` (the default), `intel` (integrated and Arc
GPUs) or `amd`. A worker uses one GPU encoder; which one it settled on is
in its start-up log and its health answer (`hw_encoder`).

**NVIDIA.** `worker.gpu.enabled=true` sets `runtimeClassName` (`nvidia`), a
`nvidia.com/gpu` limit (`worker.gpu.count`, default 1),
`NVIDIA_DRIVER_CAPABILITIES=compute,video,utility`, the GPU node selector
and tolerations from `worker.gpu.*`, and `MEDIAVAULT_MEDIA_HWACCEL=nvidia`
(a worker without a working NVENC then refuses to start; set
`worker.config.hwaccel=auto` to fall back to software instead), plus
`worker.config.maxGPUTranscodes` and `nvencPreset`. The worker Deployment
then rolls with `maxSurge: 0` so a new pod does not wait for the GPU the
old one holds. The node needs the NVIDIA driver (530.41 or later for the
image's nv-codec-headers 12.1), the NVIDIA container toolkit with a
RuntimeClass named as configured, and the device plugin (the GPU Operator
provides all three). The ffmpeg in the image has `h264_nvenc`, the `cuda`
hwaccel and `scale_cuda` (`make images-smoke` checks), but nothing has run on a real GPU
yet: see [Checking on a GPU host](#checking-on-a-gpu-host).

**Intel and AMD (VA-API).** With `worker.gpu.vendor=intel` or `amd`,
`worker.gpu.enabled=true` requests the GPU from the vendor's device plugin
(`gpu.intel.com/i915` from Intel's GPU device plugin, `gpu.intel.com/xe`
for GPUs on the xe kernel driver such as Arc B-series, or `amd.com/gpu`
from AMD's; `worker.gpu.resourceName` overrides it), sets
`MEDIAVAULT_MEDIA_HWACCEL=vaapi`, and adds `worker.gpu.supplementalGroups`
to the pod: the GID of the group that owns `/dev/dri/renderD*` on the GPU
nodes (`stat -c %g /dev/dri/renderD128`; the `render` group, whose number
differs between distributions), so that user 65532 may open it. Where the
container runtime gives devices the pod's own user and group (containerd
and CRI-O: `device_ownership_from_security_context = true`) no group is
needed. No RuntimeClass and nothing of NVIDIA's. The worker opens
`worker.config.vaapiDevice`, else the lowest-numbered render node it sees,
and tries the low-power (fixed-function) H.264 encoder first, which Intel
Arc and recent integrated GPUs have, then the other, which AMD has. The
node needs the kernel driver (i915 or xe, amdgpu) and the device plugin;
the image brings the user-space drivers. Intel GPUs from Broadwell on and
AMD GPUs with VCN or UVD encode H.264.

**Apple silicon (VideoToolbox).** VideoToolbox exists only on macOS, and
Docker or Kubernetes on a Mac run Linux virtual machines that cannot reach
the media engine, so this chart cannot use it. Run `mediavault-media`
natively on the Mac instead (`GOOS=darwin make build-worker`, or `go build
./cmd/mediavault-media`), with an ffmpeg that has `h264_videotoolbox` and
libx264 (Homebrew's `ffmpeg` has both) and `MEDIAVAULT_MEDIA_HWACCEL=videotoolbox`
(or `auto`), and point the server's `MEDIAVAULT_MEDIA_URL` at it. The worker
has no authentication of its own: keep it on a network only the server
reaches (on the same Mac, listen on `127.0.0.1`).

### Backups and restore

`mediavault-video backup --out DIR [--keep N]` writes `mediavault-<UTC time>.db` into
an existing directory with `VACUUM INTO` (a consistent snapshot; safe while
the server runs and writes; with Postgres, a SQLite file copied from one
read-only snapshot transaction, so a backup is the same kind of file
whichever database the server uses), checks it with `PRAGMA integrity_check`, copies
the URL-signing key beside it when the key lives in the data directory, and
keeps the newest N backups (default 7). A run is all or nothing: on
failure (exit 1) no file with a backup's name is left, and a name already
taken (the same second, a key copy left by a crash) or an unreadable key
refuses the run. Retention goes by the time in the name and never removes
the backup just written; if existing backups carry later times (a clock
that stepped back) they are kept too, with a warning on stderr. The
command's own hidden `.mediavault-*.tmp` leftovers older than a day are
removed. Only the operator should be able to write the output directory's
parent: a directory that is already a symlink is followed. It needs only `MEDIAVAULT_DATA_DIR`
(and `MEDIAVAULT_URL_SIGNING_KEY_FILE` if set; `MEDIAVAULT_DATABASE` and
`MEDIAVAULT_POSTGRES_URL_FILE` with Postgres). Output:
`backup: /backup/mediavault-....db (N bytes, schema version V, integrity ok); ...`.

In the chart, `backup.enabled=true` adds a CronJob (`backup.schedule`, five
cron fields or a macro such as `@daily`, daily at 03:17 by default;
`backup.timeZone`, an IANA name; `backup.keep`) writing to its own claim
(`backup.claim`). It mounts the data claim and is pinned to the server
pod's node, since the data claim is ReadWriteOnce; a `ReadWriteOncePod`
data claim makes the backup job impossible (it can never mount it beside
the server). The server pod carries the backup claim as an unused
read-only volume, so the claim binds at install (`helm install --wait`
works on storage that binds on first consumer) on the server's node. Run
one now with `kubectl create job --from=cronjob/<release>-mediavault-backup
backup-now`. A backup that stops succeeding is silent: alert on the
CronJob's last successful time (`status.lastSuccessfulTime`,
kube-state-metrics' `kube_cronjob_status_last_successful_time`).

Artwork and subtitle caches are not backed up; a scan rebuilds them. Nor
is the auth key (`auth.key`, the HMAC key of email and pairing codes):
those codes live at most 10 minutes, so a restored server simply generates
a new key and only codes still in flight stop working.

Restore: stop the server (`kubectl scale deploy/<release>-mediavault
--replicas=0`) and run `mediavault-video restore --from FILE` with the server's
configuration. It checks the backup, loads it into the configured database
(SQLite or Postgres, whichever the backup came from), migrates it to the
binary's schema, and copies the URL-signing key from beside the backup into
the data directory when there is none there and none is configured. The
target must be empty: a SQLite `mediavault.db` that does not exist yet (move
the old one and its `-wal` and `-shm` files aside first), or a Postgres
database (schema) without MediaVault's tables; nothing is ever overwritten,
and a failed restore leaves only empty tables, which a second run accepts.
Then start the server again. The same command moves an installation
between the two databases: back up, change `MEDIAVAULT_DATABASE`, restore.
For SQLite the old way works too: copy the backup into the data directory
as `mediavault.db` (no `-wal` or `-shm` beside it) and the key as
`url-signing.key`, 0600 and owned by 65532.

### Upgrades

Migrations only go forward, and every earlier schema level is tested to
upgrade with its data. A database written by a newer MediaVault (an unknown
migration) is refused at start-up with an error rather than run, so a
downgrade means restoring a backup made before the upgrade. The rule: back
up, then upgrade; one server replica with `Recreate`, so the old pod has
closed the database before the new one migrates it.

### The cluster test

`deploy/test/kind.sh` (CI job `chart`) proves the chart on a kind cluster.
helm, kubectl and kind run only inside the tooling image
`deploy/test/k8s-tools` (pinned, checksum-verified releases), which drives
the host's Docker through its socket; the script re-runs itself there, so
nothing is installed on the host. It:

1. builds the current images and the "previous release" (`PREV_REF`, else
   the newest `v*` tag, else HEAD until one exists), installed with
   its own chart and images when its tree has them; otherwise its images
   run under the current chart and the script says the upgrade covered
   images only, or was vacuous when the previous release is HEAD,
   creates a kind cluster with Calico (kind's own CNI enforces
   NetworkPolicy but always lets DNS through and does not filter a pod's
   traffic to its own node, where kind's API server listens), checks that
   NetworkPolicy is enforced (a pod reaches a server, DNS, the API server
   and the internet, and none of them under deny policies) and that the
   namespace refuses a pod breaking the restricted standard;
2. starts a test-only fake OIDC issuer behind TLS (its CA through
   `server.caBundle`), puts the fixture library on the node as a hostPath
   media root and installs the chart with the previous release;
3. runs the smoke in a pod with the release's own `mediavaultctl`: sign in,
   claim the setup code, create libraries, scan, browse, at least one
   direct, HLS copy and software transcode session, `check playback` over
   three device profiles, then user data (an item played to the end, a
   favourite);
4. `helm upgrade`s to the current images and runs the smoke again, first
   checking the same user, libraries, played state and favourite are there,
   then checks the watcher (inotify on both libraries, a change on the
   node starting a scan);
5. probes isolation from pods carrying the worker's labels (no DNS, API
   server, server or internet), the server's labels (the worker and DNS
   only), an allowed peer and pods without the release's labels (no worker),
   and checks the worker pod has no token and a read-only root;
6. triggers the backup CronJob and checks the verified backup on its claim.

On failure it prints the pods' logs, descriptions and the events, and it
always deletes the cluster (`KEEP_CLUSTER=1` keeps it). It takes about 6
minutes on a Mac with the images cached, half of it creating the cluster
and starting Calico. Each smoke prints the schema version the server reports, and the
script says whether the upgrade migrated the database (against `main`
today: from schema 2 to 3, the sign-in tables) or ran no migration; every
earlier level's upgrade is also covered by `internal/db`'s tests. The
values set the auth key from a Secret, an SMTP relay (never contacted:
email sign-in is not part of the cluster smoke), inotify watching with a
short quiet period and no scheduled scans; after the second smoke the
script checks the watcher started with those settings on both libraries
and that a directory created on the node starts a scan by itself.

```sh
deploy/test/kind.sh                       # needs only Docker
go test ./deploy/...                      # render goldens (needs the tooling image or Helm 4)
```

## Configuration

Environment variables only. A secret is never read from a variable, only from
the file named by its `_FILE` variable.

### `mediavault-video`

| Variable | Default | Meaning |
| --- | --- | --- |
| `MEDIAVAULT_DATA_DIR` | required | Absolute path of the data directory: `mediavault.db` (with SQLite), `artwork/`, the subtitle cache and generated keys. |
| `MEDIAVAULT_DATABASE` | `sqlite` | `sqlite` (the file in the data directory) or `postgres` (PostgreSQL 18). |
| `MEDIAVAULT_POSTGRES_URL_FILE` | none | Required with `postgres`, refused otherwise: a file holding the connection string (`postgres://user:password@host:5432/db?sslmode=verify-full`, or `key=value` form). The tables go into its `search_path`'s first schema (default `public`), created and migrated at start-up. Setting `MEDIAVAULT_POSTGRES_URL` itself is an error. |
| `MEDIAVAULT_POSTGRES_PQC` | `prefer` | Post-quantum TLS to Postgres. The server always offers the hybrid ML-KEM key exchanges first (X25519MLKEM768, then SecP256r1MLKEM768 and SecP384r1MLKEM1024, then classical groups) and logs at start-up which one the database agreed. The database agrees a hybrid one when its `ssl_groups` lists it, e.g. `ssl_groups = 'X25519MLKEM768:X25519:prime256v1'` (Postgres 18 built with OpenSSL 3.5 or later; Postgres 18's default `X25519:prime256v1` is classical only). `prefer` connects either way and warns when the link is not post-quantum; `require` refuses every connection that did not agree a hybrid exchange, plain text included (pair it with `sslmode=verify-full`). Refused with SQLite. |
| `MEDIAVAULT_LISTEN` | `:8080` | `host:port` to listen on. |
| `MEDIAVAULT_MEDIA_ROOTS` | none | `name=/abs/path,...`; names `[a-z0-9_-]{1,32}`, paths absolute and clean. Must match the worker's names. Library folders are `name:relative/path`. |
| `MEDIAVAULT_PUBLIC_URL` | none | External base URL (`https://host[/prefix]`, http only for loopback). Required with an issuer; the OIDC callback is `<public url>/core/v1/auth/oidc/callback`. |
| `MEDIAVAULT_SERVER_NAME` | `MediaVault` | Name shown to clients (at most 100 bytes). |
| `MEDIAVAULT_MEDIA_URL` | `http://127.0.0.1:8081` | Base URL of `mediavault-media`. |
| `MEDIAVAULT_OIDC_ISSUER` | none | Issuer URL (https unless loopback). Unset disables sign-in. |
| `MEDIAVAULT_OIDC_CLIENT_ID` | none | Client ID; required with an issuer. |
| `MEDIAVAULT_OIDC_CLIENT_SECRET_FILE` | none | File holding the client secret. Setting `MEDIAVAULT_OIDC_CLIENT_SECRET` itself is an error. |
| `MEDIAVAULT_OIDC_SCOPES` | none | Scopes requested in addition to `openid profile email` (e.g. `groups`), comma or space separated. |
| `MEDIAVAULT_OIDC_REDIRECTS` | `http://127.0.0.1/callback` | Comma-separated client redirect URIs allowed at `/core/v1/auth/oidc/start` (exact match; a loopback http URI matches any port). |
| `MEDIAVAULT_OIDC_ADMIN_GROUP` | none | When set, an OIDC user's admin status is what their last OIDC sign-in's groups claim said (never demoting the last admin). The group `name` also matches Keycloak's full path `/name`. Group names match exactly (no trimming). An ID token without the groups claim, or with it `null`, changes nothing, and the server warns (at most once an hour) to check `MEDIAVAULT_OIDC_GROUPS_CLAIM`: Keycloak adds the claim only with a group membership mapper set to add it to the ID token. A group change or a user disabled at the issuer takes effect at their next OIDC sign-in; until then their passkeys and paired devices keep working. To cut access at once, disable the user in MediaVault (`admin user update ID --disabled`), which ends their sessions and refuses every sign-in method. |
| `MEDIAVAULT_OIDC_GROUPS_CLAIM` | `groups` | ID token claim holding the groups. |
| `MEDIAVAULT_OIDC_AUTO_PROVISION` | `true` | Create a user (with no library access) on first sign-in. |
| `MEDIAVAULT_URL_SIGNING_KEY_FILE` | none | File holding the key that signs media URLs (`/api/v1/play/...`, signed once when the play session is created and valid until its 24 hour cap). It is read as text and trimmed of surrounding whitespace, so it must be a text key such as base64 or hex of at least 32 random bytes (`openssl rand -base64 48 > key`), never raw binary; at least 32 bytes after trimming. Unset: a key is generated once and kept at `<data dir>/url-signing.key`; an existing file there that is empty, short or over 64 KiB stops start-up. Setting `MEDIAVAULT_URL_SIGNING_KEY` itself is an error. |
| `MEDIAVAULT_TRUSTED_PROXIES` | none | Addresses or CIDR prefixes (at least /8 IPv4, /16 IPv6) whose `X-Forwarded-For` is honoured. |
| `MEDIAVAULT_LOG_LEVEL` | `info` | `debug`, `info`, `warn` or `error`. |
| `MEDIAVAULT_LOG_FORMAT` | `json` | `json` or `text`. |
| `MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES` | `2147483648` (2 GiB) | Byte budget of the artwork warm-up: some 10 s after start-up the server reads the `small` and `medium` artwork under `<data dir>/artwork` once, one file at a time with a pause between files, so the page cache holds them, and logs one line (files, bytes, duration) when done. `0` turns it off; at most 1 TiB. See `core/docs/storage-layout.md`. |

Sign-in besides OIDC:

| Variable | Default | Meaning |
| --- | --- | --- |
| `MEDIAVAULT_SMTP_ADDR` | none | `host:port` of the relay that carries email sign-in codes. Unset disables email sign-in. The relay is the only outbound connection besides the worker and the issuer. |
| `MEDIAVAULT_SMTP_FROM` | none | Sender address (RFC 5322, e.g. `MediaVault <media@example.com>`); required with a relay. |
| `MEDIAVAULT_SMTP_USERNAME` | none | User for SMTP AUTH; goes with `MEDIAVAULT_SMTP_PASSWORD_FILE`. |
| `MEDIAVAULT_SMTP_PASSWORD_FILE` | none | File holding the SMTP password. Setting `MEDIAVAULT_SMTP_PASSWORD` itself is an error. |
| `MEDIAVAULT_SMTP_TLS` | `starttls` | `starttls` (refused if the relay does not offer it) or `tls` (implicit, port 465). Plain text is not offered; the certificate is always verified. |
| `MEDIAVAULT_SMTP_CA_FILE` | system roots | Absolute path of a PEM file of CA certificates that verify the relay instead of the system roots (a private relay). |
| `MEDIAVAULT_AUTH_KEY_FILE` | generated | File holding the key (at least 32 bytes) of the HMACs under which email and pairing codes are stored. Unset: generated once into `<data dir>/auth.key` (0600); `mediavault-video backup` does not copy it (a lost key only voids codes at most 10 minutes old). Setting `MEDIAVAULT_AUTH_KEY` itself is an error. |
| `MEDIAVAULT_APPLE_APP_IDS` | none | Comma list of `TEAMID.bundle.id` served at `/.well-known/apple-app-site-association` as `webcredentials` apps. |

Watching and scheduled scans:

| Variable | Default | Meaning |
| --- | --- | --- |
| `MEDIAVAULT_VIDEO_WATCH` | `auto` | `auto`: inotify on Linux, plus a slow poll (ten times the poll interval) of every library as a net; elsewhere polling. `poll`: only polling. `off`: no watching (scheduled and manual scans still run). |
| `MEDIAVAULT_VIDEO_WATCH_POLL_INTERVAL` | `60s` | How often a polled library's directories are listed (at least `1s`). |
| `MEDIAVAULT_VIDEO_WATCH_QUIET` | `30s` | How long a library must see no change before its scan starts (`0` to `1h`). Changes that never stop do not hold it back for ever: the scan starts at the latest max(10 x quiet, 5 min) after the first change it has not covered. |
| `MEDIAVAULT_VIDEO_WATCH_MAX_DIRS` | `100000` | Directories watched with inotify over all libraries; a library that does not fit is polled (also when the kernel's own limit is reached). |
| `MEDIAVAULT_VIDEO_SCAN_INTERVAL` | `24h` | Period of scheduled scans, each library at its own stable offset, skipped when a scan of it started within the period (a recorded scan time after the slot, a clock error, does not count) or while a scan of it runs; `0` turns them off (at least `1m` otherwise). |
| `MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE` | `24h` | How long a vanished file must have been missing before a watch or scheduled scan deletes it (`0` to `720h`); until then such scans keep it marked missing, with its item, ids and users' progress, and say so in their report (`missing_grace`). A manual or forced scan deletes as before: on the second scan that cannot find it. `0` makes unattended scans do the same. |

Offline downloads (see [docs/downloads.md](docs/downloads.md)):

| Variable | Default | Meaning |
| --- | --- | --- |
| `MEDIAVAULT_VIDEO_DOWNLOADS` | `true` | Offer download grants. `false` hides them (`ServerInfo.downloads.enabled`) and ends every live grant when the server starts. A user also needs `may_download` (`mediavault-video user set-downloads`, the admin API), true for new users. |
| `MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS` | all | Comma list of the levels offered: `highest` (the source video copied), `high`, `medium`, `low` (encoded as HEVC by the worker's libx265; `encoder_unavailable` while the worker has none). |
| `MEDIAVAULT_VIDEO_DOWNLOADS_LOSSY_HDR` | `true` | Offer the encoded levels of HDR sources. |
| `MEDIAVAULT_VIDEO_DOWNLOADS_MAX_PER_DEVICE` | `200` | Live grants (`preparing` or `ready`) one device may hold, 1 to 10000. |
| `MEDIAVAULT_VIDEO_DOWNLOADS_LIFETIME` | `720h` | A grant's life from its creation or last renewal, `1h` to `8760h`. Ended grants are listed for 7 days, then forgotten. |

A grant's URLs are signed with the URL-signing key: replacing
`MEDIAVAULT_URL_SIGNING_KEY_FILE` (or the generated key) breaks every
download in progress, and the devices must create new grants.

inotify does not see changes that another machine makes on an NFS server.
For media on NFS keep `auto` (whose slow poll catches them, late) or use
`poll` with a poll interval you can afford: a poll lists every directory of
the library. Watcher and scheduled scans run through the same path as
`admin scan start` with its safety brakes, are never forced, and show
`trigger` `watch` or `schedule` in `mediavaultctl admin scan list`. Nobody
reads their reports between two of them, so they do not delete what
vanished until it has been gone for `MEDIAVAULT_VIDEO_SCAN_MISSING_GRACE`: a folder
moved away and back, or a share that drops out for an hour, keeps its
items. To clear files that are really gone sooner, run `admin scan start`
twice.

### `mediavault-media`

| Variable | Default | Meaning |
| --- | --- | --- |
| `MEDIAVAULT_MEDIA_ROOTS` | required | Same format and names as the server's. |
| `MEDIAVAULT_MEDIA_LISTEN` | `:8081` | `host:port` to listen on. Keep it on an internal network. |
| `MEDIAVAULT_MEDIA_SCRATCH` | the system temp dir | The worker works in its own subdirectory `mediavault-media` of this directory (created 0700, emptied at start-up); nothing else in it is touched. |
| `MEDIAVAULT_MEDIA_MAX_CONCURRENT` | half the CPUs, at least 1 | Simultaneous ffmpeg/ffprobe jobs. |
| `MEDIAVAULT_MEDIA_MAX_INTERACTIVE` | `4` | A separate pool of job slots for work a player waits on (HLS job start-up, subtitle conversion and keyframe indexing for a play session), 1 to 64, so a library scan cannot starve playback. |
| `MEDIAVAULT_MEDIA_MAX_HLS_JOBS` | `12` | HLS jobs (one per playing rendition) that may exist at once, 1 to 1024. A play session that already holds a job may go a few jobs over it, so it is not refused its audio. |
| `MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS` | `6` | HLS jobs that serve download grants, 1 to 1024, counted apart from play sessions' `MEDIAVAULT_MEDIA_MAX_HLS_JOBS` so downloads cannot take a player's jobs. A grant may go a few jobs over it for its other renditions. An idle download job is closed after 5 minutes. |
| `MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES` | `1` | Encodes of downloads' encoded levels (`high`, `medium`, `low`; HEVC with libx265) that run at once, 1 to 16, a pool of their own beside the transcode pools; they run at a lower CPU priority (nice 10) so live playback wins. A request that finds the pool full waits its turn. |
| `MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES` | `0` | Encode-ahead cache for downloads, in the scratch directory: 0 encodes only while a device fetches (5 segments ahead), else at least 64 MiB, which the worker fills while devices are away. |
| `MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET` | `fast` | libx265 preset of download encodes (the same names as `MEDIAVAULT_MEDIA_X264_PRESET`). |
| `MEDIAVAULT_MEDIA_DOWNLOAD_CRF_HIGH`, `_MEDIUM`, `_LOW` | `20`, `19`, `19` | x265 CRF of each encoded level, 1 to 51 (lower is better and larger). |
| `MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_HIGH`, `_MEDIUM`, `_LOW` | `25000000`, `10000000`, `5000000` | Bit-rate ceiling of each encoded level in bits/s, 1000000 to 240000000 (VBV buffer 1.5 s of it). A grant keeps the settings it was made with. |
| `MEDIAVAULT_MEDIA_HLS_SCRATCH_BYTES` | 4 GiB | Produced segments one HLS job may keep in the scratch directory, at least 64 MiB. |
| `MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES` | 16 GiB | Produced segments all HLS jobs together may keep in the scratch directory, at least 64 MiB. |
| `MEDIAVAULT_MEDIA_X264_PRESET` | `veryfast` | libx264 preset for video transcoding: `ultrafast`, `superfast`, `veryfast`, `faster`, `fast`, `medium`, `slow`, `slower` or `veryslow`. Slower presets give better pictures at the same bit rate for more CPU. |
| `MEDIAVAULT_MEDIA_MAX_TRANSCODES` | `2` | Transcoding ffmpeg processes that may run at once, 1 to 64. Beyond it a segment request is told to retry (503 `worker_unavailable`), except that a session's own idle transcode makes room for its new variant. |
| `MEDIAVAULT_MEDIA_HWACCEL` | `auto` | `auto`: use the first GPU encoder whose start-up encode check passes, trying NVIDIA, then VA-API (Linux), then VideoToolbox (macOS). `nvidia`, `vaapi` (Intel or AMD) or `videotoolbox` (Apple silicon): that one, refusing to start without it. `none`: never look. |
| `MEDIAVAULT_MEDIA_VAAPI_DEVICE` | lowest render node | The DRM render node VA-API uses, `/dev/dri/renderDN`. |
| `MEDIAVAULT_MEDIA_MAX_GPU_TRANSCODES` | `3` | GPU transcoding runs at once (1 to 16), a pool beside `MEDIAVAULT_MEDIA_MAX_TRANSCODES`. Keep it within the GPU's encoder session limit. |
| `MEDIAVAULT_MEDIA_NVENC_PRESET` | `p4` | h264_nvenc preset, `p1` (fastest) to `p7` (best quality). |
| `MEDIAVAULT_MEDIA_FFMPEG` | `ffmpeg` on `PATH` | ffmpeg binary. |
| `MEDIAVAULT_MEDIA_FFPROBE` | `ffprobe` on `PATH` | ffprobe binary. |

The worker passes its own `CUDA_VISIBLE_DEVICES`, `LD_LIBRARY_PATH`,
`LIBVA_DRIVER_NAME` and `LIBVA_DRIVERS_PATH`, if set (an empty
`CUDA_VISIBLE_DEVICES`, hiding every GPU, included), to the ffmpeg
processes that use the GPU. A worker whose ffmpeg has GPU encoders but
whose encode checks fail at start-up (no GPU) logs it once and runs
software; it re-checks on health requests at gaps doubling from 60 s to
1 h. The first encoder whose check passes is the worker's until it
restarts.

### Checking on a GPU host

No GPU path has run on real hardware yet. On a machine with the GPU, its
driver, and an ffmpeg for it on `PATH` (NVIDIA: NVENC, NVDEC (cuda) and
scale_cuda; Intel or AMD: h264_vaapi, the vaapi hwaccel, scale_vaapi and
hwupload; Apple silicon: h264_videotoolbox):

```
MEDIAVAULT_TEST_GPU=nvidia go test -count=1 -run 'GPUReal|NVIDIAReal' -v ./internal/mediaworker/
MEDIAVAULT_TEST_GPU=vaapi go test -count=1 -run 'GPUReal' -v ./internal/mediaworker/
MEDIAVAULT_TEST_GPU=videotoolbox go test -count=1 -run 'GPUReal' -v ./internal/mediaworker/
```

It transcodes the test sources with that encoder on both decode paths and
checks keyframes at the planned starts, identical init segments, the level
against CODECS and gapless joins; that 4K HEVC to 1080p runs faster than
real time, two at once; and, on NVIDIA, that hiding the device turns NVENC
off. Without the variable these tests skip (`MEDIAVAULT_TEST_NVIDIA=1` still
means `nvidia`).

### `mediavaultctl`

`MEDIAVAULT_CTL_SERVER` (or `--server`) is the server base URL;
`MEDIAVAULT_CTL_PROFILE` (or `--profile`, default `default`) picks the saved
sign-in under `<user config dir>/mediavaultctl/` (`$XDG_CONFIG_HOME` when set).
A profile name is 1-64 letters, digits, `.`, `_` or `-`, starts with a letter
or digit, and does not end in `.passkey`.
A profile's software passkey is `<profile>.passkey.json` in the same
directory; it survives `logout`.

## Tests

```sh
go test ./...            # everything, including the end-to-end suite
go test -short ./...     # skips the fixture library and end-to-end runs
go test -race -skip TestXRealPlayback ./...   # what CI's test job runs (needs cgo)
go tool staticcheck ./...
```

Tests that need ffmpeg/ffprobe skip when they are not installed; nothing needs
network access or a GPU. The worker's tests and the end-to-end suite need an
ffmpeg with the pieces the worker checks for at start-up (the mp4, segment,
framecrc and webvtt muxers, the aac, eac3, flac and webvtt encoders, the subtitle
decoders and iconv); the fixtures also use libx264 and libx265. `go run ./tools/fixtures -out DIR` generates the
fixture library (`-list` shows what it would make, `-verify` checks it against
the manifest); it is never committed. `test/e2e` builds the three binaries,
generates the fixtures and drives them through `mediavaultctl` with a fake OIDC
issuer and a fake SMTP relay in the test process (`E2E_BINDIR=DIR` reuses
binaries built earlier): email codes, passkeys over `http://localhost`,
pairing (approved, denied, expired), the watcher picking up a new file, and a
server with no OIDC configured from first admin to browsing.

`TestXRealPlayback` in `test/e2e` is the phase 2 check as far as it can be
automated: every playable fixture with every device profile, downloaded,
decoded and timed (about 25 minutes). On a Mac it also opens one session per
item with AVFoundation, headless, through `test/e2e/avcheck/avcheck.swift`
(needs Xcode or the command line tools for `swiftc`; off macOS that step
skips):

```sh
go test ./test/e2e -run TestXRealPlayback -count=1 -v -timeout 90m
AVCHECK=/path/to/avcheck go test ...   # reuse a compiled avcheck
```

### Passkeys under a real host name

WebAuthn refuses an IP address as relying party id, and the end-to-end suite
can only use `http://localhost`. `make passkey-test` (or
`deploy/test/passkey.sh IMAGE` with a built `mediavault` image; CI job
`passkey`) needs only Docker. On an internal Docker network with no way out,
the image under test runs behind a small TLS-terminating proxy
(`deploy/test/passkey`, with a test CA made for the run) that answers under
the network aliases `mediavault.test` and `other.test`; the server has
`MEDIAVAULT_PUBLIC_URL=https://mediavault.test`, the proxy in
`MEDIAVAULT_TRUSTED_PROXIES` and a fake SMTP relay in its network namespace.
mediavaultctl from the same image runs in two client containers that trust the
test CA through `SSL_CERT_FILE`. No host file, hosts entry or package is
touched; the script removes only its own containers, network, volumes and
tooling image, and prints neither codes nor tokens.

It proves: server info and the sign-in options give relying party id
`mediavault.test`; the apple-app-site-association file lists the configured
app; a first admin from `mediavault-video user create --admin --email` signs in by
email code; a passkey registers, is listed, signs in after `logout` and the
session works for admin calls; from `other.test` registration is refused,
and so is a sign-in with the same key claiming that origin; after `passkey
remove` the sign-in fails; a public URL with an IP address turns passkeys
off (and plain http to one is refused at start-up); no log holds a code or
token. It does not prove a platform authenticator: the passkey is
mediavaultctl's software test authenticator, not an Apple device's, and
nothing here checks the app's associated-domains entitlement against the
file.

Generated code: `go generate ./internal/api/...` (API server, models and
client from the spec) and `go tool sqlc generate -f internal/<pkg>/sqlc.yaml`
for `auth`, `library` and `playback`. CI fails if either is out of date.

## Layout

```
api/video.yaml          the API spec (source of truth)
cmd/mediavault-video               server
cmd/mediavault-media         media worker
cmd/mediavaultctl            CLI
internal/config           environment configuration for the binaries
internal/db               SQLite and Postgres open, embedded migrations, copy
internal/auth             users, OIDC broker, email codes, passkeys, pairing, devices, tokens, setup code, rate limits
internal/passkey          the one wrapper of the WebAuthn library; passkeytest/ is the software test authenticator
internal/mail             the SMTP sender of sign-in codes; mailtest/ is a fake relay for tests
internal/watch            file watcher (inotify on Linux, polling) and scheduled scans
internal/library          libraries, items, people, artwork rows, user data, search, home
internal/naming           file and folder names -> titles, years, episodes, versions, extras
internal/metadata         NFO, info.json, sidecar discovery
internal/worker           worker protocol types and HTTP client
internal/mediaworker      the worker's ffprobe/ffmpeg side
internal/scan             scan framework and the movie, show and YouTube classifiers
internal/playback         play sessions, playback decision, signed URLs, playlists, progress
internal/events           event hub and server-sent event stream
internal/api              HTTP handlers and middleware; apigen/ is generated
internal/ctl              mediavaultctl commands
tools/fixtures            fixture library generator
test/e2e                  end-to-end suite over the real binaries
clients/swift             Swift package generated from the spec (CI build check)
internal/backup           mediavault-video backup
deploy/docker             the two images
../core/deploy/chart/mediavault     the Helm chart
deploy/test               render goldens, image smoke, kind cluster test, passkey test, tooling images
```
