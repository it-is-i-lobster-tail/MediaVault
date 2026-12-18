# Music

Music is its own module (`music`): its own `music_` tables, its own
routes, and no imports of the audiobook or podcast modules (a test enforces
this). Libraries stay the authorization boundary: every catalog query joins the
account's grants, and an ID outside them is `404 not_found`, never `403`.

Request and response shapes follow the planned music and account schemas in
`api/audio.yaml` and the rules in `docs/api-conventions.md`;
`music/contract_test.go` validates every music response against those
schemas, with undeclared fields rejected. Deviations are listed at the end.

## Configuration

A library's primary root is still `libraries.<id>`. Its kind is `audiobook`
unless `library_kinds` says `music`. A library with an audiobook primary root
can also have a music root in `library_roots` (a mixed library: one grant
covers both):

```json
{
  "libraries": {"family": "/srv/media/family", "tunes": "/srv/media/tunes"},
  "library_kinds": {"tunes": "music"},
  "library_roots": {"family": {"music": "/srv/media/family-music"}},
  "ffmpeg": "/usr/bin/ffmpeg"
}
```

- Only `music` can be an additional root, and only on a library whose primary
  kind is not music. Roots must be absolute, clean, and must not overlap one
  another or the service directories.
- Every root holds its own `.mediavault-library` sentinel naming the library.
- `ffmpeg` (optional, absolute, default `/usr/bin/ffmpeg`) is used by the API
  to resize artwork and by the indexer (`-ffmpeg`) to extract embedded
  pictures. Both run confined like ffprobe: the file as fd 3, `-protocol_whitelist file`,
  a format whitelist, a clean environment, a timeout and bounded output.
- The indexer reads the same `library_kinds`/`library_roots` keys from
  `MEDIAVAULT_AUDIO_CONFIG`, or scans one root with `-library ID -root DIR -kind music`.

Manifests: a primary root publishes `<id>.json`; an additional music root
publishes `<id>.music.json`. The API imports every root of a library each
minute; a missing manifest for one root does not block the other.
`GET /v1/admin/scans` lists each library's primary root (`root: "primary"`)
followed by its additional roots (`root: "additional"`, `media_kind:
"music"`), reported by the music module (core `ScanReporter`); failures of a
music root are tracked under the scan key `<id>.music`.

Connection limits: the main listener accepts at most `max_connections`
(default 128) concurrent connections and `max_new_connections_per_second`
(default 32) new ones. Each client run is one TLS connection, so
scripts either pace single calls (the pilots sleep 50 ms) or send many requests
over one connection with a client in batch mode, which reads JSON lines
`{"method","path","body"?,"headers"?}` (headers limited to `If-Match`,
`If-None-Match`, `Idempotency-Key`, `Range`) and prints one
`{"status","etag","replayed","body"}` line per request.

Production images: `deploy/images/build-ffprobe.sh` builds a static ffprobe
with the music demuxers/decoders (mov, mp3, flac, ogg, wav, aac; aac, mp3,
flac, alac, vorbis, opus, PCM) and, from the same configure, a static ffmpeg
limited to artwork (JPEG/PNG still-image input, `scale`, MJPEG output,
`image2pipe`, file input and pipe output). PNG decoding needs zlib headers
in the builder image; without them PNG covers fail to resize (logged as
`music_artwork_failed`; `GET /artwork/{hash}` answers 404 for them, retried at
the next import) while JPEG covers work.

## Scanning

Accepted files, checked by extension against the probed container and codec:
FLAC (`.flac`), MP3 (`.mp3`), AAC or ALAC in MP4 (`.m4a`), Vorbis or Opus in
Ogg (`.ogg`, `.oga`, `.opus`), PCM WAV (`.wav`). Other audio is reported as
`unsupported_codec`; a file with more than one audio stream, or a video stream
that is not an attached picture, is rejected.

Tags come from ffprobe's JSON (format tags over stream tags), read with
duplicate keys preserved and NUL-separated ID3v2.4 values split:

| Field | Keys |
| --- | --- |
| artists | `artists` (every value), else `artist`; split on `;` and on spaced ` / ` |
| album artist | `album_artist`, `albumartist`, `album artist` |
| compilation | `compilation`, `itunescompilation`, `tcmp`, `cpil` |
| disc / track | `disc`/`discnumber`/`disk`, `track`/`tracknumber`; `3`, `03`, `3/12`, `3 of 12`; totals also from `disctotal`/`totaldiscs`, `tracktotal`/`totaltracks` |
| year | first four digits (1000 or later) of the first of `date`, `year`, `tdrc`, `tyer`, `releasedate`, then `originaldate`, `originalyear`, `tdor`, `tory` that holds one; original year from the latter group |
| genres | `genre`, split like artists; numeric ID3v1 `(17)` dropped |
| ReplayGain | `replaygain_{track,album}_{gain,peak}`; gains within ±64 dB, peaks 0–10 |
| MusicBrainz | recording `musicbrainz_trackid`, release track `musicbrainz_releasetrackid`, release `musicbrainz_albumid`, release group, artist and album-artist IDs (UUIDs only) |

Paths: any clean relative path of valid UTF-8 is accepted, including `:` and
`\` (ordinary bytes on Linux media filesystems; every open is confined by
`os.Root` and nothing else parses paths). A path that is not valid UTF-8 or
is over 4096 bytes is reported as `invalid_path` (shown with U+FFFD
replacements) and skipped; symlinks, FIFOs, sockets and devices are reported
as `special_file` and never followed or opened. A sub-folder that cannot be
listed (permissions, I/O error) is reported once as `unreadable_directory`
and skipped; the import keeps every track it knew under that folder, so an
unreadable folder never reads as a removal and never counts toward the
cumulative removal bound. Only an unreadable root fails the scan. None of
these fails the scan; the audiobook scanner does the same.

Size: a music manifest lists at most 250,000 files (tracks plus reports) in
at most 256 MiB. A typically tagged track encodes to about 0.7 KB and holds
about 2.5 KB of heap once decoded (200,000 tracks: 129 MB, 491 MB in use), so
a full manifest is about 170 MB and about 0.6 GB while imported. Files past
the bound are counted in the manifest's `overflow` and the scan still
publishes; an overflowing manifest never removes the files it leaves out.
`GET /v1/admin/scans` shows `overflow_files` and `file_error_codes` (reports
by code). Audiobook manifests keep their 50,000-entry bound.

Missing tags fall back to the layout `Artist/Album/[Disc N/]NN Title.ext`
(`fallback` in the manifest lists which fields came from the path).

Cover art: an embedded picture (extracted with confined ffmpeg), else
`cover|folder|front.(jpg|jpeg|png)` in the album folder (or its parent for a
`Disc N` folder). The manifest lists each image once by SHA-256; the API
verifies the source again, stores resized JPEGs (longest edge 1200, 600, 300
and 96, never upscaled) under `state/artwork/hh/<hash>-<size>.jpg`, and serves
them from `GET /v1/artwork/{hash}?size=` with `ETag: "<hash>-<size>"` and
`Cache-Control: private, max-age=31536000, immutable`, only to accounts that
can see a track or album using that hash. Artwork failures never fail an
import.

## Identity

A logical track ID is stable across rescans; each file is an audio version
identified by its SHA-256 (`audio_version`). Each incoming file is matched in
order:

1. the digest of a recorded file (unchanged, renamed, moved);
2. the MusicBrainz recording ID (and release ID when both sides carry one) of
   a recorded track (retagged or re-encoded);
3. the path of a recorded file whose track nothing else claimed (retag or
   re-encode in place);
4. otherwise a new track. New files sharing recording and release become
   versions of one track.

Several files of one logical track are one track; the default version is the
best copy (lossless, then bit depth, sample rate, bitrate, then path). When a
scan both loses tracks and creates new ones, the new ones are listed by
`GET /v1/admin/libraries/{id}/unmatched` with scored candidates (title .5,
artist .2, album .2, duration within 2 s .1), and
`POST /v1/admin/libraries/{id}/links {"track_id","replaces_track_id"}` moves
the new files onto the vanished track, which keeps its ID and so every
playlist entry, favourite, rating, play and queue entry (audited as
`music-link`; `409 link_conflict` unless the new track is available and the
replaced one is not).

A track with no file left becomes `available: false` and stays in playlists
and favourites. Removing every active track needs the offline removal
approval of that manifest's digest, as for audiobooks; so does any removal
once the tracks removed without approval since the last approval (or since
the first import), this manifest's included, reach three and a fifth of the
largest track count over that time. Small repeated removals therefore
cannot erode a library: an approval resets the count. Album IDs are a digest of library and MusicBrainz release
(else album artist and title); artist IDs a digest of MusicBrainz artist ID
(else normalized name); genre IDs a digest of the normalized name. Tracks
without an album artist are grouped by folder and album title: several
distinct primary artists, or a compilation flag, make a "Various Artists"
compilation. Tracks of one folder without a release ID join the release the
folder's tagged tracks name.

Artist names: a MusicBrainz artist ID carries the name most track credits
give it (ties: the smallest), so spelling variants share one row and the
row's name never depends on file order. An album artist credited under
another artist's ID with a different name (a duo under one member's ID, a
tagging slip) is its own name-based artist and never renames that artist.
The album artist name "Various Artists" and MusicBrainz's Various Artists ID
(`89ad4ac3-…`) both mean the one name-based compilation artist.

## Routes

All under `/v1`, listener unless marked. Lists take `limit` (1–100, default
50; genres up to 500, default 200) and an opaque `cursor`; an empty
`next_cursor` is the last page. Sorts: `name|title|artist|album|year|added`
with `-` for descending, or `random&seed=N`: each row's random key mixed
with the seed (splitmix64), so the same seed pages stably and neighbouring
seeds give unrelated orders.
Catalog responses carry a strong `ETag` and answer `If-None-Match` with 304.

| Route | Response (schema) |
| --- | --- |
| `GET /artists?library=&genre=&favourite=&role=any|album_artist&sort=` | `{artists: [Artist], next_cursor}` |
| `GET /artists/{id}` | `ArtistDetail {artist, albums, appears_on}` |
| `GET /albums?library=&artist=&genre=&year=&year_from=&year_to=&favourite=&compilation=&sort=` | `{albums: [Album], next_cursor}` |
| `GET /albums/{id}` | `AlbumDetail {album, tracks}` (tracks in disc/track order) |
| `GET /genres?library=` | `{genres: [Genre], next_cursor}` |
| `GET /music/tracks?ids=a,b&library=&artist=&album=&genre=&year…&favourite=&sort=` | `{tracks: [MusicTrack], next_cursor}`; `ids` (≤100) also returns unavailable tracks, for resolving playlists and queues |
| `GET /music/tracks/{id}` | `MusicTrack` |
| `GET /music/tracks/{id}/audio?version=&profile=` | the default version's bytes with ranges; `Content-Type` from the container, `X-MediaVault-Profile: original`, `X-MediaVault-Representation-State: cached`; `version` mismatch `409 media_revision_changed`; any profile but `original` is `409 profile_unavailable` until the transcoding package sets `Module.Profiles` |
| `GET /me/playlists?sort=name|updated` · `POST /me/playlists` | `{playlists: [PlaylistSummary], next_cursor}` · `201 Playlist` with `Location` and `ETag` |
| `GET|PUT|DELETE /me/playlists/{id}` | `Playlist` (entries hold `{entry_id, track_id, added_at, available}`) · `PUT {name, description, track_ids?}` · `204` |
| `POST /me/playlists/{id}/items` `{track_ids, index?}` · `POST …/items/remove` `{entry_ids}` · `PUT …/items/order` `{entry_ids}` · `POST …/items/move` `{entry_id, before|after}` | `Playlist`; order must name every entry once, else `409 playlist_order_mismatch` |
| `GET /me/favourites?kind=` · `PUT|DELETE /me/favourites/{kind}/{id}` | `{favourites: [{kind, id, favourited_at, item}], next_cursor}` · `204`; kinds `artist`, `album`, `music_track`; a track whose files are gone stays listed with `available: false` |
| `GET|PUT /me/ratings/{kind}/{id}` | `{kind, id, rating, rated_at}`; kinds `album`, `music_track`; `rating` 1–5, `null` clears |
| `GET|PUT /me/music-queue` | `MusicQueue {track_ids ≤1000, current_index, position_ms, shuffle, repeat off|one|all, context {kind, id}, revision, updated_at, updated_by_device_id}`; create with `If-None-Match: *` |
| `POST /me/plays` `{plays ≤500}` | `{accepted, duplicates, rejected: [{play_id, code}]}`; `play_id` deduplicates; only `music_track` here; any age is accepted (a device may be offline indefinitely); a start more than an hour in the future is `invalid_request` |
| `GET /search?scope=music&q=&kinds=&limit=` | `{results: [CatalogItem with score], next_cursor: ""}`; kinds `artist`, `album`, `music_track`, `genre`, `playlist`, never another product's; artists, albums, tracks and genres from the in-memory index `music` (see [Search](#search)), the caller's own playlists from the database (substring); best first by score, artists before albums before tracks before genres on equal score |
| `GET /sync?cursor=&kinds=&limit=` | `SyncPage {changes, next_cursor, has_more, full_snapshot}` |
| `GET /me/home` | `{recently_added, recently_played, continue_listening}`; music continue-listening is the queue's current track at its position, else the latest unfinished play |
| `GET /artwork/{hash}?size=1200|600|300|96` | JPEG, always whole (`Range` ignored) |
| admin `GET /admin/libraries/{id}/unmatched?limit=&cursor=` | `{tracks: [UnmatchedTrack], next_cursor}`, by path, 50 per page (≤100) |
| admin `POST /admin/libraries/{id}/links` | `{track_id, audio_version, audit_id}` |

Mixed-kind lists use the contract's wrapper `{kind, <member>: object}`:
`{"kind":"music_track","track":{…}}`, `{"kind":"album","album":{…}}`,
`{"kind":"artist","artist":{…}}`, `{"kind":"genre","genre":{…}}`.

Writes to playlists and the queue take `If-Match: "<revision>"` (428 without,
412 `stale_revision` when stale). Every state-changing music route accepts
`Idempotency-Key` (lowercase UUID, core `App.Idempotent`): records are per
account for 45 days; the same request replays the stored response with
`Idempotent-Replayed: true`, a different request is `422
idempotency_key_reused`, a concurrent one `409 idempotency_in_progress`
(`Retry-After: 1`); 5xx, 401, 403, 408 and 429 are not stored.

Request limits follow the documented maxima, per route: playlist create,
replace and reorder 256 KiB (5000 entries), add and remove 32 KiB (500 ids),
queue 64 KiB (1000 tracks), plays 256 KiB (500); `GET /music/tracks` takes a
4096-byte query (`ids=` with 100 ids). Other routes keep 16 KiB and 2048
bytes. Long playlists reorder with `POST …/items/move`, one entry before or
after another (`409 playlist_entry_missing` when either is not in the
playlist), without resending the order.

## Change feed

`GET /v1/sync` without a cursor is a full snapshot: every page of it says
`full_snapshot: true`, every later page (deltas, grant changes) `false`.
Cursors are bound to the account (another account's cursor is `410`) and to
the requested kinds; an empty or partial cursor object is `410`. Cursors are
at most 2048 characters; the grant list is carried once in the outer cursor
and a module cursor whose synced libraries equal it does not repeat them.

The music feed also carries the caller's own playlists and music
favourites. A `playlist` upsert carries the `PlaylistSummary` (no entries);
creating, renaming, any entry change (add, remove, move, reorder, replace)
and an admin link re-pointing an entry re-send it, and deleting it is a
`delete` with reason `deleted`. A `favourite` change has id
`<kind>:<item id>` (for example `music_track:<id>`); an upsert carries the
`Favourite` in the `favourite` member, unfavouriting is a `delete` with
reason `deleted`, and a favourite whose library is no longer granted is a
`delete` with reason `access_revoked` (re-sent as an upsert when access
returns). Both are paged into the first snapshot after the libraries and
again whenever a library is paged in or out, since their visible content
follows the grants.

The music part of the opaque cursor
records the change-log position and the set of libraries already synced. A
newly granted library is paged in as upserts with reason `access_granted`; a
revoked one is paged out as deletes with `access_revoked`, except items still
visible through another library, which stay upserts. Library grants themselves
appear as `library` changes. Log entries are written by imports and links for
every changed track and album and the artists and genres linked to them;
entries are kept 180 days, and an older or malformed cursor is `410
cursor_expired` (resync from scratch).

## Search

Music search is the in-memory index `music` (`shared/search`), built at
start-up and kept current by the search change feed; until its first build
a search answers `503 preparing`. Fields: the name or title (weight 1.0)
and an extra text (0.5): an album's artist, a track's artists and album
title. Equal scores order artists, albums, tracks, then genres.

- **Documents.** An available track or album is one document whose scope
  is its library. Artists and genres are not per library, so each has one
  document per library it has visible music in (a `music_artist_stats` or
  `music_genre_stats` row), id `<artist or genre id>@<library>`: the
  index filters them by the caller's grants like tracks, and an artist
  known only in an ungranted library never takes a place among the top
  hits. A search passes the caller's granted libraries, asks for four
  times the limit, folds the per-library copies of an artist or genre
  into one hit, then loads the hits under the grants as before, best
  first and a limit's worth at a time until the limit is reached (a hit
  no longer visible is dropped), and keeps the index's score. Loading
  costs far more per hit than the index (about 50 µs a track and 75 µs an
  album at 375k tracks on SQLite, against 0.5 ms at the median and 3.9 ms
  at p95 for the index's whole answer), so loading all four times the
  limit had been most of a search's time. Measured at five times the
  expected library: `core/docs/storage-layout.md`.
- **Writes.** An import records, in its transaction, each track whose
  fingerprint changed and each album, artist and genre of the library
  whose search text or presence changed (compared before and after the
  write); a renamed artist or genre also records its documents in other
  libraries and the albums and tracks whose text names it, and a renamed
  album its tracks. Each document is recorded once per transaction. A
  link records both tracks and compares the library the same way. This
  is the change-feed rule every product keeps (a write that changes
  searchable text records a change in the same transaction); search runs
  no SQL, so it is the same on SQLite and PostgreSQL.
- **Playlists** belong to one account, which a library scope cannot
  express, so they stay a database lookup (case-insensitive substring of
  the name). Their score follows the index's rule for a one-field
  document of weight 1: per query word 1.0 for a word of the name, 0.8
  for a prefix of one (the last word only), 0.5 otherwise (a substring
  inside or across words), times the index's length factor
  (0.9 + 0.1 / words in the name), averaged over the query words; so
  every matched playlist scores in (0.45, 1] and merges by score with the
  index's hits (index hits first among equals).

## Scale

`make test-scale` (`SCALE=50000` by default) imports a generated manifest,
re-imports it with 10% retagged, 1% moved and 1% removed, times eight
concurrent clients on every list, sort, search and sync first page, and
prints each query's `EXPLAIN QUERY PLAN`. Bounds on Linux: first import
under 60 s and re-import under 30 s at 50k (scaled linearly), page p95 under
150 ms. Measured in the toolbox at 50k: first import 11.8 s, re-import
11.1 s; p95 tracks first page 10 ms, `-added` 4 ms, by artist 8 ms,
`random` 30 ms, albums 18–21 ms, artists 3 ms, genres 1 ms, search `a`
97 ms (the database search the index replaced; with the index, on a
shared host: `a` 60 ms, `track 001` 78 ms, the index applying the first
import's 56,008 changes in 0.45 s), sync first page 13 ms; favourite PUT 74 µs. List pages take ids from covering sort indexes
(no grants join when one library is granted) and then load rows;
`music_genre_stats` and `music_artist_stats` are refreshed per import; an
import writes one `search_changes` row per search document it changed
(nothing else for search), and the test logs, apart from the import time,
how long the in-memory index takes to apply them.

## Schema (music migrations 1–3)

`music_scans` (accepted generation per library), `music_artists`,
`music_albums`, `music_tracks` (logical tracks with the default version's file
attributes, availability, `unmatched`, a change fingerprint and a per-row
random `shuffle` key), `music_files` (every audio version by library and path),
`music_track_artists`, `music_genres`, `music_track_genres`, `music_changes` and `music_feed`
(change log and prune point), `music_playlists`, `music_playlist_entries`,
`music_favourites`, `music_ratings`, `music_queues`, `music_plays`.
## Deviations from the contract

- Favourites, ratings, plays, unmatched and links are registered by music but
  the contract treats them as cross-kind: books and episodes are rejected
  (`invalid_request`, plays `rejected`) until those modules join.
- Search and home list only complete `CatalogItem` objects; a module hit
  without an object is left out.
- Removing a favourite of an unknown or invisible item is `204` (absent), so
  nothing about other libraries is revealed.

Handler panics are recovered by core: logged with the request id and route
pattern (no raw path), counted as `handler_panics` in `/admin/metrics`, and
answered `500 internal_error`.

## Pilot

`scripts/music-pilot.sh` builds the binaries, generates synthetic tones in
every format with cover art (folder and embedded), configures one mixed
library, and checks over the real API and player: browse, range-play and
decode of every track, artwork at every size, playlists with idempotent replay
and stale-write refusal, favourites, ratings, queue, plays and home, a rename
keeping identity and playlist entries, the change feed, and grant/revocation
isolation for a second account, continue listening, playlist search, the
music root in admin scans and `batch -` over one connection.
`MEDIAVAULT_TEST_MUSIC_FIXTURES=<dir>` copies an open-licensed corpus into the music
root instead of generating media. It runs in `make pilots`.

`make test-corpus` (CORPUS_SET=real by default, `synthetic` works too) runs
`TestCorpus` (scanner + import + API over `fixtures/cache/<set>/libraries/music-main`,
zero rejected files, multi-disc folders as one album, folder covers used,
artwork at every size, every track range-playable) and the pilot over the same
root; it skips when the corpus is absent (`make fixtures`).
