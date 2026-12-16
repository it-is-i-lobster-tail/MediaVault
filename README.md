# MediaVault

A self-hosted server for video, music, audiobooks and podcasts. The Apple
apps are separate repositories: **CueMark** (video) and **Neptone** (music,
audiobooks and podcasts). This repository is the backend and the web app.

## Layout

| Directory | What it holds |
| --- | --- |
| `core/` | What every product runs on: sign-in and accounts (`core/auth`, `core/passkey`, `core/mail`), the database layer and its schema (`core/db`), the strict TLS front door (`core/frontdoor`) and the `mediavault` server binary (`core/cmd/mediavault`). See `core/README.md`. |
| `video/` | The video product (formerly CueMarkD): `video/server` (what the combined server mounts), `cuemarkd`, `cuemarkdctl`, libraries, scanning, playback, its API spec, chart and tests. Its rules are in `video/CLAUDE.md`. |
| `music/`, `audiobooks/`, `podcasts/` | The three audio products (formerly NeptoneD's modules). |
| `media/` | Media processing any product can use: `media/audiotranscode` (audio transcoding, e.g. FLAC to AAC or MP3), `media/worker` (the media worker's protocol and client) and `media/mediaworker` (the worker itself: ffprobe and ffmpeg, video transcoding and remuxing, HLS). |
| `shared/` | Other code more than one product uses, one folder per thing: `shared/catalog`, `shared/downloads`, `shared/transport` (the post-quantum TLS profile the Neptone app embeds until it moves to central sign-in). |
| `webApp/` | The browser app: `webApp/client` (React) and `webApp/server`. |
| `audio/` | Transitional: the music, audiobook and podcast API host from NeptoneD (`audio/core`, binaries, API spec, deployment, docs, end-to-end suites). `audio/server.Serve` is what the combined server runs. It is folded into `core` and the products step by step. |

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
| `/v1/…` | music, audiobooks, podcasts (`audio/server`) |

Every app signs in at `/core/v1` (OIDC through Keycloak, email codes,
passkeys, TV pairing) and sends the access token it gets to every
product's API; the products check it in-process. The core and video APIs
share one HTTP host (`core/httpapi`): the same request ids, access log,
rate limits, route classes and problem responses.

Both apps use one passkey relying party (the public URL's host) and one
redirect allowlist, so list both:

```sh
CUEMARKD_OIDC_REDIRECTS=http://127.0.0.1/callback,cuemark://auth/callback,neptone://auth/callback
CUEMARKD_APPLE_APP_IDS=TEAMID.<cuemark bundle id>,TEAMID.<neptone bundle id>
```

It reads the video settings (`CUEMARKD_*`, including `CUEMARKD_LISTEN`
and `CUEMARKD_TRUSTED_PROXIES`) and, when `NEPTONE_CONFIG` names one, the
audio configuration file; without it music, audiobooks and podcasts
answer 503 `service_unavailable`. Until the Neptone app has moved to
access tokens, the audio side's certificate listeners still run on their
own ports, and each side still has its own database: one account
directory, two stores. `cuemarkd` and `neptone-api` still build and run
on their own.

## Build and test

```sh
go build ./...
make test                       # audio packages (Makefile at the root)
make -C video test              # video packages
npm --prefix webApp/client ci && npm --prefix webApp/client test
```

The audio side's deployment, pilots and operator runbooks are in
`audio/README.md` and `audio/docs/`; the video side's in `video/README.md`
and `video/docs/`. Both are unified into one deployment in later changes.

## Apple clients

- CueMark generates its client from `video/api/cuemarkd.yaml`
  (`Scripts/sync-spec.sh` in the CueMark repository copies it).
- Neptone embeds `shared/transport` and generates from
  `audio/api/neptone.yaml` (`Transport/sync-transport.sh` and
  `API/sync-contract.sh` in the Neptone repository copy them).

Both sync scripts still name the old repositories; they need the new paths
before their next sync.
