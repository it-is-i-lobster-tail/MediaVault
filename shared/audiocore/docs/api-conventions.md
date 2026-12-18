# MediaVault audio API conventions

Applies to every operation in [`api/audio.yaml`](../api/audio.yaml). Operations marked `x-mediavault-status: planned` follow these rules when they ship; until then they return `404 not_found`.

## Identifiers

- **Catalog and state ids** (books, tracks, shows, episodes, editions, artists, albums, genres, playlists, downloads, devices) are opaque, server-generated, 32 lowercase hex characters. Never parse them or derive meaning from them.
- **Labels** chosen by the admin (library ids, podcast source ids) match `^[a-z0-9][a-z0-9-]{0,62}$`.
- **Content digests** are lowercase hex SHA-256: `media_revision` (book track), `audio_version` (music track), artwork hashes, and download file `sha256`.
- A music track has a stable logical `id` (survives moves, retags and admin links) and an `audio_version` that changes whenever its bytes change. Playlists, favourites, ratings and plays refer to the `id`.
- An audiobook is never a podcast: books, shows/episodes and music have separate paths, schemas and kinds. A **library** is the authorization boundary and can hold all three.

## Pagination and cursors

- Lists take `limit` (1–100, default 50) and `cursor`, and return `next_cursor`. An **empty `next_cursor` means the last page.**
- Existing audiobook/podcast lists use the id of the last item as the cursor (`LegacyCursor`). New lists use opaque cursors (`^[A-Za-z0-9_-]{1,512}$`). In both cases send back exactly what the server gave you, with the same filters and sort.
- `GET /sync` is different: its `next_cursor` is never empty (at most 2048 characters, `Cursor`); keep the last one to resume. Sync cursors are authenticated by the server (a truncated HMAC-SHA256 under a key generated once and kept in the database, bound to the account) and only valid for the account that received them; an altered, truncated, foreign or pre-authentication cursor is `410 cursor_expired` like any stale one. `410 cursor_expired` means "drop local catalog state and start again without a cursor". Grant changes are delivered through sync as `access_granted`/`access_revoked` upserts and deletes.
- Sync kinds: catalog `library`, `artist`, `album`, `music_track`, `genre`, `book`, `show`, `episode`, `playlist`; the caller's own state `favourite`, `book_progress`, `book_bookmark`, `episode_progress`, `episode_bookmark`, `episode_queue`. An upsert's `item` is the `{kind, <kind>: object}` wrapper (`SyncItem`). A `show` or `episode` upsert is the caller's view (followed, read, pin, completed, queued, previously_published) and is re-sent when that view changes. Decode `kind` as an open string and skip unknown kinds. See [audiobooks.md](../../../audiobooks/docs/audiobooks.md#change-feed) and [podcast-ingest.md](../../../podcasts/docs/podcast-ingest.md#change-feed).

## Search

- `GET /search?scope=&q=&kinds=&limit=` searches one product: `scope` is required and is exactly one of `music` (kinds `artist`, `album`, `music_track`, `genre`, `playlist`), `audiobooks` (`book`) or `podcasts` (`show`, `episode`). A music search never returns a book, show or episode. `kinds`, when given, must be kinds of the scope, else `400 invalid_request`; a product the server does not run is `404 not_found`.
- Matching: the text is cut into words (lower-cased, Latin diacritics removed, split at anything that is not a letter or a digit). Every word must match the item; the last word may also be the start of a word, and a word of five letters or more may have one typo (a letter added, missing or changed, or two neighbours swapped). Exact matches rank above prefixes, prefixes above typos.
- Results are `CatalogItem` objects, best first, each with a `score` from 0 to 1 (higher is better). Scores of different products compare, so a client may merge lists of several searches by score.
- While a product's index is being built (after a start or a rebuild) the answer is `503 preparing` with `Retry-After`; retry then.
- How a module takes part is in [search.md](search.md).
- Admins see each running index at `GET /admin/system/search-indexes` (ready or building, documents, bytes held, last build time and duration, applied and newest change, lag, last error; `/v1/admin/metrics` carries the same figures as `search_<scope>_*` gauges) and rebuild one with `POST /admin/system/search-indexes/{scope}/rebuild` (`202`, `404 not_found` for a scope that runs no index). A rebuild runs in the background: searches keep answering from the old content until the new build replaces it. The video API has the same status object at `/api/v1/admin/search-indexes`, with unix-millisecond times.

## Revisions, ETags and preconditions

- Mutable per-account state (book and episode progress, episode and music queues, playlists, downloads) carries a `revision`; the response `ETag` is the quoted revision (`"<32 hex>"`).
- Writes take exactly one precondition: `If-None-Match: *` to create, or `If-Match: "<revision>"` to replace. Neither → `428 precondition_required`; both or malformed → `400`; stale → `412 stale_revision`. On 412, fetch, show the listener, never auto-retry. Playlist edits always require `If-Match`.
- Media and download files use a **strong ETag equal to the quoted SHA-256 of the exact bytes**. Verify a completed download against it. `If-None-Match` → `304`; `If-Match` mismatch → `412 media_revision_changed` (a JSON problem body, like every error); `If-Range` mismatch → full `200`; a range that cannot be satisfied (starting past the end, malformed, or the zero-length suffix `bytes=-0`) → `416 range_not_satisfiable` with `Content-Range: bytes */<size>`.
- Long polls (`GET /me/downloads/{id}?wait=N`) send `If-None-Match` with the last ETag; the server answers `200` on change or `304` after `N` seconds (max 30).

## Idempotency

Every state-changing listener operation accepts `Idempotency-Key: <UUID>` (v4 or v7, lowercase). Generate one per logical action and **persist it with the queued request** so offline replays reuse it.

- Scope: the authenticated account plus the key. Retention: 45 days, which bounds the table's size while covering ordinary retries and offline spells. It is not tied to any offline limit (there is none: a device may stay offline indefinitely).
- A replay that arrives after its record has expired runs again as a new request, and stays safe as follows: plays are de-duplicated by `play_id` for good; favourites, follows and deletes are naturally idempotent (a repeated delete answers `204` or `404`, both meaning done); replacements carry `If-Match`, so a stale replay is `412 stale_revision` and never overwrites newer state. Creates that rely only on the key (bookmarks) are the exception: before replaying a queued create older than 45 days, the client fetches its state (`GET /sync` or the list) and drops creates already present.
- The server stores a fingerprint of the request (method, path template and parameters, canonical JSON body, precondition headers) and the final response (status, body, `ETag`, `Location`) for 2xx and for 4xx other than 401, 403, 408 and 429. 5xx and those 4xx are not stored, so a retry runs again.
- Same key and same fingerprint → the stored response is replayed with `Idempotent-Replayed: true`, even if the state has moved on since (a replayed `If-Match` write does not turn into a 412).
- Same key, different fingerprint → `422 idempotency_key_reused`. The same key while the first request is still running → `409 idempotency_in_progress` with `Retry-After`.
- `PUT /me/favourites/...`, follows and `DELETE` of favourites are naturally idempotent; the header still makes their replays cheap. `POST /me/plays` additionally de-duplicates each play by its `play_id`. Enrollment redemption is idempotent by code + CSR key instead.

## Errors

Every JSON error is a `Problem`: `{"code": "...", "request_id": "..."}`. `request_id` equals the `X-Request-ID` header; include it in bug reports. Each error response in the contract lists its possible codes in `x-mediavault-error-codes`; `ProblemCode` enumerates all of them. Decode `code` as an open string and map it to `ProblemCode` with a fallback, so new codes never break old clients. Branch on `code`, not on the HTTP status alone (several 409s exist per operation).

Errors any operation can return: `401 unauthenticated` (no access token, or one that is unknown, signed out or of a disabled account), `401 token_expired` (refresh it at `/core/v1` and retry), `403 forbidden` (an `/admin` operation, and the account is not an admin), `503 auth_unavailable` (retry), `400 invalid_request` (URL over the route's query bound, 2048 bytes unless noted, or a 400-byte path), `404 not_found` (unknown route, or an item outside your grants: invisible items are indistinguishable from absent ones), `429 request_limit` (600 requests/minute/device), `500 internal_error`. Every error has a JSON body.

## Time and numbers

- New fields: RFC 3339 UTC, second precision, `Z` suffix, no fractional seconds (`2026-12-12T09:30:00Z`), named `*_at`. Swift's default ISO 8601 decoder accepts exactly this.
- Legacy fields keep their units in the name: `*_unix` (seconds), `*_ns` (nanoseconds). `Episode.published_at` is the feed's RFC 3339 text (any offset, optional fractions) or empty.
- Durations are integer milliseconds (`*_ms`), sizes integer bytes (`*_bytes`, `bytes`), bitrates integer kbps.
- Request bodies are at most 16 KiB of JSON and are decoded strictly: unknown fields, trailing data and wrong types → `400`. Responses may gain fields; clients must ignore unknown ones.
- A few routes take more, sized to their documented maxima (registered with a per-route limit, never raised globally): playlist create, replace and full reorder 256 KiB (5000 entries), playlist add and remove 32 KiB (500 ids), `PUT /me/music-queue` 64 KiB (1000 tracks), `POST /me/plays` 256 KiB (500 plays). `GET /music/tracks` accepts a 4096-byte query (`ids=` with 100 ids); every other route keeps the 2048-byte query bound. To reorder a long playlist, move single entries with `POST /me/playlists/{id}/items/move` instead of resending the order.

## Profile ladder (transcoding)

| Kind | Profiles |
|---|---|
| Music | `original`, `flac` (only from a lossless source: FLAC in MP4, stream-copied from FLAC), `320`, `160`, `96`, `24` |
| Audiobooks, podcasts | `original`, `64`, `32`, `24` |

Numbers are target kbps. A lossy source is never transcoded above 90% of its own bitrate, so a 128 kbps MP3 offers `original`, `96`, `24` (music) or `original`, `64`, `32`, `24` (spoken). Lossy profiles use Opus in faststart MP4 (`.m4a`, `audio/mp4; codecs=opus`) by default and `flac` is FLAC in MP4, because AVPlayer seeks accurately in both; the operator can switch lossy output to AAC in M4A, Ogg Opus or Opus in CAF, and lossless to native FLAC. `GET /me` reports the codec and ladder, but each `Representation` (from `.../representations`) is authoritative for its `codec`, `container`, `mime_type`, bitrate, `estimated_bytes`, `ready`, and exact `bytes`/`sha256` once ready. Downloads asking for an unavailable profile get the closest offered profile below it, per file.

## Ranges and streaming

- Audio routes take `?profile=` (default `original`) and one byte range per request (`Range: bytes=a-b`, `bytes=a-`, `bytes=-n`). Multiple ranges → `416 single_range_only`.
- **Complete representations** (the original, a cached transcode, every download file): `Accept-Ranges: bytes`, known `Content-Length`, strong SHA-256 `ETag`, `206` with `Content-Range: bytes a-b/total` for ranges. `X-MediaVault-Representation-State: cached`.
- **Uncached transcodes** start promptly as a live stream: `200`, `Transfer-Encoding: chunked`, **no `Content-Length`, no `ETag`, `Accept-Ranges: none`**, `X-MediaVault-Representation-State: streaming`. A `Range` starting at byte 0 is ignored (full stream). A range starting later returns `409 representation_not_ready` with `Retry-After`; the client can wait, play `original`, or poll the representations until `ready`. A live stream is for playback only: never store it as a download.
- `X-MediaVault-Profile` names the profile actually served. A server that predates transcoding ignores `profile` and omits the header, which means `original`. Transcoded responses also carry `X-MediaVault-Representation-Ready` (whether a complete copy is cached), `X-MediaVault-Duration-MS`, `X-MediaVault-Media-Revision` and, on live streams, `X-MediaVault-Start-Time` and the trailer `X-MediaVault-Representation-Final` (`ready` when the stream ended with a complete copy cached, else `pending`).
- `?t=<seconds>` (up to 3 decimals) starts a live transcode at that position, for seeking into an uncached profile: `X-MediaVault-Start-Time` says where it started. `t` with `profile=original` is `400 t_requires_transcode`; beyond the duration is `400 start_out_of_range`. A profile the source cannot offer is `409 profile_unavailable`; a full transcoder is `429 transcode_limit` with `Retry-After`.
- Streams count toward 4 concurrent per device and 64 in total (`429 stream_limit`), and are cut immediately when the device signs out or loses access (`403 stream_ended`) or its grants change.
- Download files (`/me/downloads/{id}/files/{fileId}`) are always complete: known length, ranges, ETag = `sha256`. Confirm held files with `POST /me/downloads/{id}/confirm`. Downloaded files stay playable offline indefinitely: there is no offline time limit. Sign-out still applies on contact: once the device reconnects, a signed-out device is refused and downloads whose access was revoked become `stale` (`access_revoked`), and the client deletes them.

## Permanent creation identity

A server returning `X-MediaVault-Durable-Creates: 1` on `GET /v1/me` supports
`POST /v1/me/durable/bookmarks` and `POST /v1/me/durable/playlists`.
Persist the selected route, UUID and payload before the first send. Every
retry must use the same route, key and payload, including across upgrades.
Never switch to ordinary POST to recover an uncertain outcome.

The permanent record contains the account, key, fingerprint, module and
object ID. The record commits with the creation and is retained after
deletion. A matching retry returns 201 with the current authorized
representation. A deleted object returns 410, a different fingerprint 422.
Current grants still apply. Ordinary mutation receipts expire after 45 days.
