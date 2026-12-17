# MediaVault

One backend for the CueMark (video) and Neptone (music, audiobooks,
podcasts) Apple apps, plus the web app. See `README.md` for the layout.

## Rules

- **The apps' contracts don't break.** `core/api/core.yaml` (sign-in and
  accounts, `/core/v1`), `video/api/cuemarkd.yaml` and
  `audio/api/neptone.yaml` are what the apps call. A change to a
  path, a field, a status code or the TLS profile those apps rely on needs
  the owner's say-so. `shared/transport` is copied verbatim into the
  Neptone app: keep it free of imports from the rest of this module.
- **Per-area rules still apply.** `video/CLAUDE.md` holds the video
  service's rules (its trust boundary, data conventions and testing
  rules). The audio side's conventions are in `audio/docs/` (notably
  `api-conventions.md`, `storage.md`, `testing.md`).
- **Dependencies are a closed list**: the union of what CueMarkD and
  NeptoneD used (`go.mod`, `webApp/client/package.json`). Adding one needs
  the owner's say-so.
- **Package boundaries.** `music`, `audiobooks` and `podcasts` never import
  one another (`audio/core/imports_test.go`); `video/internal` is private
  to `video/`.
  `core` imports no product (`core/db/core_imports_test.go`); its
  packages keep the video service's rules (`video/CLAUDE.md`).
- Go 1.27.5 everywhere (go.mod, the Makefile's `GO_IMAGE`, every
  Dockerfile). `gofmt` and `go vet` clean.
- Comments say why, not what. No model names or AI mentions in code.

## Testing

`go build ./... && go vet ./...`, then `make test` (audio) and
`make -C video test` (video and core). Tests that need ffmpeg skip without it.
