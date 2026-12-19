# MediaVault

A self-hosted server for video, music, audiobooks and podcasts. The Apple
apps are separate repositories: **CueMark** (video) and **Neptone** (music,
audiobooks and podcasts). This repository is the backend and the web app.

## Layout

| Directory | What it holds |
| --- | --- |
| `core/` | What every product runs on: sign-in and accounts (`core/auth`, `core/passkey`, `core/mail`), the database layer and its schema (`core/db`), the strict TLS front door (`core/frontdoor`), the `mediavault` server binary (`core/cmd/mediavault`) and its image and Compose files (`core/deploy`). See `core/README.md`. |
| `video/` | The video service: `video/server` (what the combined server mounts), `video/servercmd` (the `mediavault` command line), `mediavaultctl`, libraries, scanning, playback, its API spec and tests. Its rules are in `video/CLAUDE.md`. |
| `music/`, `audiobooks/`, `podcasts/` | The three audio services, each with its own docs. `podcasts/` also holds the feed collector (`podcasts/feed`, the only part with outbound network access), its TLS profile (`podcasts/collectortls`) and the collector and indexer tools (`podcasts/cmd`). |
| `media/` | Media processing any product can use: `media/audiotranscode` (audio transcoding, e.g. FLAC to AAC or MP3), `media/worker` (the media worker's protocol and client) and `media/mediaworker` (the worker itself: ffprobe and ffmpeg, video transcoding and remuxing, HLS). |
| `shared/` | Code more than one product uses, one folder per thing: `shared/audiocore` (the `/v1` API host of the three audio products, its spec `shared/audiocore/api/audio.yaml` and conventions in `shared/audiocore/docs`), `shared/audioserver` (the three products composed, as `mediavault` mounts them, and the contract tests), `shared/catalog` (library scanning and manifests, with the `mediavault-catalog-indexer` tool), `shared/scan` (the scan framework: walk, diff, safety brakes, report and runner, with a classifier per library kind; video's classifiers use it), `shared/search` (the in-memory search engine every product searches, and `shared/search/feed`, which keeps each index equal to the database), `shared/downloads`, `shared/audiofixtures` (the pinned test corpus), `shared/fuzzsmoke`, `shared/warmcache` (the artwork warm-up after start-up) and `shared/storagelayout` (the start-up log of directories and their storage tiers, `core/docs/storage-layout.md`). |
| `webApp/` | The browser app. `webApp/client` (React) builds two pages, the admin console under `/admin` and minimal media pages (`/video`, `/music`, `/audiobooks`, `/podcasts`); `webApp/host` is the Go handler that serves the build from the one server. |

One Go module (`github.com/it-is-i-lobster-tail/mediavault`, Go 1.27.5)
holds everything.

## One server

`mediavault` (`core/cmd/mediavault`) is one process: the account
directory, video, and music, audiobooks and podcasts, on one plain-HTTP
listener behind the front door.

| Path | Answered by |
| --- | --- |
| `/core/v1/…`, `/.well-known/apple-app-site-association` | the core API (`core/api/core.yaml`, `core/authapi`): sign-in, the account, its devices, setup |
| `/api/v1/…` | video (`video/server`) |
| `/v1/…` | music, audiobooks, podcasts (`shared/audioserver`) |

Every app signs in at `/core/v1` (OIDC through Keycloak, email codes,
passkeys, TV pairing) and sends the access token it gets to every
product's API; the products check it in-process. The core and video APIs
share one HTTP host (`core/httpapi`): the same request ids, access log,
rate limits, route classes and problem responses.

Both apps use one passkey relying party (the public URL's host) and one
redirect allowlist, so list both:

```sh
MEDIAVAULT_OIDC_REDIRECTS=http://127.0.0.1/callback,cuemark://auth/callback,neptone://auth/callback
MEDIAVAULT_APPLE_APP_IDS=TEAMID.<cuemark bundle id>,TEAMID.<neptone bundle id>
```

With `MEDIAVAULT_WEB_DIR` naming a build of `webApp/client`, the same
listener serves the web app on every path the APIs do not own: the admin
console under `/admin`, the media pages elsewhere (`webApp/host`). The
pages sign in through `/core/v1` like the apps, but their tokens travel
only as `HttpOnly` cookies (`core/websession`; the rules are in
`core/api/core.yaml` under "Browser sessions"). The identity provider
sends a browser back to `<origin>/auth/callback` (media pages) or
`<origin>/admin/auth/callback` (console), so both belong in
`MEDIAVAULT_OIDC_REDIRECTS`. Build the pages with
`npm --prefix webApp/client ci && npm --prefix webApp/client run build`
(output in `webApp/client/dist`).

It reads the video settings (`MEDIAVAULT_*`, including `MEDIAVAULT_LISTEN`
and `MEDIAVAULT_TRUSTED_PROXIES`) and, when `MEDIAVAULT_AUDIO_CONFIG` names one, the
audio configuration file; without it `/v1` answers 404. Everything is in
one database, SQLite or PostgreSQL 18, with one set of users and devices
(`shared/audiocore/docs/storage.md`); libraries and library access are
still two sets, video's and audio's.

Search is in memory: one `shared/search` index per product, built from
the product's tables at start-up (a search answers `503 preparing`
until then) and kept current from `search_changes`, which every write
that changes searchable text fills in its own transaction. Search runs
no SQL, so it works the same on both databases. What it costs at five
times the expected library is measured in `core/docs/storage-layout.md`.

## Build and test

```sh
go build ./...
make test                       # audio packages (Makefile at the root)
make -C video test              # video packages
npm --prefix webApp/client ci && npm --prefix webApp/client test   # the web app; also: run typecheck, run lint, run check:api
npm --prefix webApp/client run e2e   # browser tests against a real server (webApp/e2e/README.md)
```

## Deploy

`core/deploy/compose` runs the one server on one machine with Docker
Compose: the front door, the server image (`core/deploy/docker`, with the
web app built in) and the media worker, on SQLite or a PostgreSQL 18
you already run. See
its `README.md`.

`core/deploy/chart/mediavault` is the Helm chart, for one node: the same
server image, the worker, a data claim with its own storage class, the
media roots as separate claims, network policies and, with
`frontdoor.enabled`, the front door in the server's pod with its own
Service. Its values are in `video/README.md`. It still carries the video
server's name.

## Apple clients

- CueMark generates its client from `video/api/video.yaml`
  (`Scripts/sync-spec.sh` in the CueMark repository copies it).
- Neptone generates from `shared/audiocore/api/audio.yaml` and
  `core/api/core.yaml`. The app still has to move from device
  certificates to this sign-in; until it does it cannot talk to this
  server.
