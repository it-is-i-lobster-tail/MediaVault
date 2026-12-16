# MediaVault

A self-hosted server for video, music, audiobooks and podcasts. The Apple
apps are separate repositories: **CueMark** (video) and **Neptone** (music,
audiobooks and podcasts). This repository is the backend and the web app.

## Layout

| Directory | What it holds |
| --- | --- |
| `core/` | What every product runs on: sign-in and accounts (`core/auth`, `core/passkey`, `core/mail`), the database layer and its schema (`core/db`), and the strict TLS front door (`core/frontdoor`). See `core/README.md`. |
| `video/` | The video service (formerly CueMarkD): `cuemarkd`, the `cuemarkd-media` worker, `cuemarkdctl`, its API spec, chart and tests. Its rules are in `video/CLAUDE.md`. |
| `music/`, `audiobooks/`, `podcasts/` | The three audio modules (formerly NeptoneD's `internal/music`, `internal/audiobook`, `internal/podcast` and `internal/podfeed`). |
| `audio/` | What the audio modules share and how they ship: the API host (`audio/core`), catalog, transcoding, downloads, enrollment, binaries (`audio/cmd`), API spec, deployment, docs and end-to-end suites. |
| `shared/` | Code more than one product uses. `shared/transport` is the post-quantum TLS profile the Neptone app embeds. |
| `webApp/` | The browser app: `webApp/client` (React) and `webApp/server` (the Go server that serves it and relays admin calls). |

One Go module (`github.com/it-is-i-lobster-tail/mediavault`, Go 1.27.5)
holds everything.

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
