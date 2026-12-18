# MediaVault

One backend for the CueMark (video) and Neptone (music, audiobooks,
podcasts) Apple apps, plus the web app. See `README.md` for the layout.

## Rules

- **Pre-alpha, greenfield.** Nothing has shipped: no compatibility layers,
  no data migrations, no legacy paths. A change that makes old code
  unused deletes it. The schema is one file per database
  (`core/db/migrations/0001_init.sql` and its Postgres twin), edited in
  place until a first release is tagged.
- **The API specs are the contracts.** `core/api/core.yaml` (sign-in and
  accounts, `/core/v1`), `video/api/video.yaml` (`/api/v1`) and
  `shared/audiocore/api/audio.yaml` (`/v1`) are what the apps generate
  their clients from; write the spec first and keep the contract tests
  green.
- **One server, one sign-in.** Products check access tokens in-process
  through `core/auth`; no product calls another over the network, and
  there are no device certificates.
- **Per-area rules still apply.** `video/CLAUDE.md` holds the video
  service's rules (its trust boundary, data conventions and testing
  rules). The audio side's conventions are in `shared/audiocore/docs/`
  (`api-conventions.md`, `search.md`, `storage.md`, `testing.md`); each
  audio product and `media/audiotranscode` has its own `docs/`.
- **The layout is final**: `core video music audiobooks podcasts webApp
  shared media`. No other top-level folder; `shared/` holds one
  descriptively named folder per shared thing; transcoding, probing and
  remuxing live in `media/`.
- **Dependencies are a closed list**: what `go.mod` and
  `webApp/client/package.json` hold today. Adding one needs
  the owner's say-so. `@playwright/test` (exact version) is there for
  the browser tests in `webApp/e2e` only (owner, 2026-12-18): it is a
  development dependency, and nothing of it ships in an image.
- **Package boundaries.** `music`, `audiobooks` and `podcasts` never import
  one another (`shared/audiocore/imports_test.go`); `video/internal` is
  private to `video/`.
  `core` imports no product (`core/db/core_imports_test.go`); its
  packages keep the video service's rules (`video/CLAUDE.md`).
- **Search is in memory.** Each product has one `shared/search` index,
  built from its tables at start-up and kept current by
  `shared/search/feed` from `search_changes`. The rule: a write that
  changes searchable text (or whether a searchable thing exists) records
  a change with `db.RecordSearchChange` in the same transaction;
  `core/db`'s `TestSearchWritesRecordChanges` reads the source for it.
  Search runs no SQL, so there is one query path for both databases:
  no full-text tables, nothing chosen by `db.DialectOf` for search.
- Go 1.27.5 everywhere (go.mod, the Makefile's `GO_IMAGE`, every
  Dockerfile). `gofmt` and `go vet` clean.
- Comments say why, not what. No model names or AI mentions in code.

## Testing

`go build ./... && go vet ./...`, then `make test` (audio) and
`make -C video test` (video and core). Tests that need ffmpeg skip without it.
