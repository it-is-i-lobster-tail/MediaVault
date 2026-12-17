# Music, audiobooks and podcasts

The audio side of the MediaVault server: `audio/core` (the API host for
`/v1`, shared listener state, streaming), `audio/server` (what
`mediavault` mounts), the API contract (`audio/api/neptone.yaml`) and its
contract tests. The products themselves are `music/`, `audiobooks/` and
`podcasts/`; downloads are `shared/downloads`, transcoding
`media/audiotranscode`.

Callers sign in at the account directory (`/core/v1`) and send that access
token here. Which audio libraries an account may read is a grant an admin
sets (`PUT /v1/admin/accounts/{id}/grants`).

Three command-line tools remain: `neptone-indexer` (reads a library and
publishes its manifest; no network), `neptone-podcast-collector` (the only
part with outbound network access) and `neptone-podcast-indexer`.

Docs: [API conventions](docs/api-conventions.md), [storage](docs/storage.md),
[testing](docs/testing.md), [audiobooks](docs/audiobooks.md),
[music](docs/music.md), [podcast ingestion](docs/podcast-ingest.md),
[transcoding](docs/transcoding.md).
