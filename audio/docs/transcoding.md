# Transcoding, representations and downloads

`media/audiotranscode` makes and caches alternative encodings
("representations") of every kind's audio; `shared/downloads` is the
core module that owns the transcode tables, the representations routes, the
downloads routes and the admin views. Both are kind-neutral: they reach
audio only through core's `MediaResolver` and expand download items through
`DownloadExpander`, so audiobooks, podcasts and music share one
implementation.

## Admin console policies

Open **Downloads & transcoding → Transcoding & cache settings**. Choose
**Music**, **Audiobooks** or **Podcasts**. Edits stay in the form when you
switch media types. **Save settings** applies all three together. The editor
appears when the server has a transcode configuration.

For a FLAC podcast, select **Podcasts → Add rule**, choose **FLAC**, **AAC**
and **64 kbps**, then save. The next request for available qualities on a
FLAC episode offers the original and the 64 kbps AAC conversion. New
numeric-quality downloads use the matching rule even if the listener's
preferred bitrate is lower. An explicit original request still serves the
source. Existing downloads and running encodes keep their original plan.
If an evicted download can no longer be generated, request it again.

| Setting | Behavior |
|---|---|
| On demand (default) | Start the cache job on request and stream live where the server supports it. |
| Wait for cached file | Start the job on request. Clients can retry after the file is ready or play the original. Live offsets are unavailable. |
| Original only | Skip probing and conversion for this media type. |
| Available qualities | Limit the profiles advertised to listeners. Original is always available. |
| Conversion rules | Choose one AAC or Opus in MP4 output per source codec. Choose an enabled bitrate from the media type's ladder. AAC starts at 32 kbps. The encoder's no-upscale checks still apply. |
| Shared cache limit | Set a budget in MiB up to the deployment's configured cache size. Zero uses that size. |
| Cache limit | Cap one media type's share in MiB. Zero allows the entire shared budget. No space is reserved. |
| Max source file | Skip conversion above this size in MiB. Import limits and original playback remain unchanged. |
| Max cached file | Reject conversions above this estimated output size in MiB and check the actual size again at publication. |
| Expire after idle days | Default 30 for music and audiobooks, 7 for podcasts. Zero disables age-based removal. |
| Clear cache | Remove idle files on the current server for one type or all types, including legacy entries when clearing all. Active streams and pinned downloads are skipped. |

Both file limits default to zero for no extra restriction. Changing a budget
can evict files immediately. The server enforces per-type LRU before shared
LRU and checks idle entries periodically. Sidecars created before this
feature have no media type and count only against the shared budget.
Identical encodes share a single object charged to the first publishing type.
Rules apply on demand and leave the library files intact. The default codec
in `/v1/me` describes unmatched sources. Consult each item's representations
for actual codecs and availability.

`GET /v1/admin/transcodes/settings` returns the settings, revision, deployment
ceiling and local usage. Send the revision and settings to `PUT` on the same
path. A stale revision returns `409 settings_changed`. Use
`POST /v1/admin/transcodes/clear` with a JSON body such as
`{"kind":"podcast"}` or `{"kind":"all"}`. Both operations require operator
access and write audit records. Settings persist in the catalog and refresh
on other active replicas every ten seconds. Each replica owns its cache.

SQLite uses the downloads module's version 3 migration. For PostgreSQL
installations at downloads version 2, back up the database and stop all
replicas before applying [the offline upgrade](../internal/pgstore/upgrade-transcode-policy.sql)
as the schema owner. Upgrade all replicas before restarting. New PostgreSQL
installs already include the table.

## Profiles

| Kind | Ladder |
|---|---|
| Music | `original`, `flac`, `320`, `160`, `96`, `24` |
| Audiobooks, podcasts | `original`, `64`, `32`, `24` |

Numbers are target kbps. Planning (`transcode.Plan`) per source:

- `original` is always offered: the stored file, unchanged, with exact
  `bytes` and `sha256`.
- `flac` is offered only for lossless sources (FLAC, ALAC, WAV/PCM). With
  the default lossless row (`flac-mp4`) a FLAC source is **stream-copied**
  into MP4 (bit-identical audio, cheap remux) and other lossless sources are
  encoded. With the native `flac` row a FLAC source is served as itself.
- A lossy profile is offered for a lossy source only when the target, and
  the encoder floor if one applies, is at most 90% of the source bitrate
  (never upscale; the margin keeps a nominal 160 kbps MP3 measured at
  163 kbps from offering `160`). Lossless sources offer every lossy profile.
- Encoder floors: AAC-LC is raised to 32 kbps (`note: "aac_lc_floor_32k"`);
  Opus has none in this ladder. Two profiles that floor to the same output
  collapse into the better-named one.
- Spoken profiles at or below 32 kbps are mono (`-application voip` for
  Opus); music keeps up to two channels. Opus outputs are 48 kHz; AAC uses
  44.1 or 48 kHz (matching the source family), halved at or below 48 kbps.
- Outside conversion rules, downloads asking for a profile a file does not offer get, per file, the
  closest offered profile below it (`original` when the source is already
  at or below the request, or for `flac` from a lossy source). Playback
  requests for an unoffered profile get `409 profile_unavailable`.

## Encoder rows

| Row (`transcode.codec` / `transcode.lossless`) | Output | MIME | Live form | Chapters |
|---|---|---|---|---|
| `opus-mp4` (**default lossy**) | Opus in MP4, `.m4a`, faststart | `audio/mp4; codecs=opus` | fragmented MP4 | yes |
| `aac` | AAC-LC in MP4, `.m4a`, faststart | `audio/mp4; codecs=mp4a.40.2` | fragmented MP4 | yes |
| `opus-ogg` | Ogg Opus, `.opus` | `audio/ogg; codecs=opus` | Ogg | yes |
| `opus-caf` | Opus in CAF, `.caf` | `audio/x-caf` | none (uncached requests answer 409) | no |

`opus-caf` needs an ffmpeg whose CAF muxer accepts Opus (7.1 does; 9.1, the
production build, refuses it). A startup self-test encodes half a second of
silence with the configured rows and verifies the outputs; if it fails, the
service runs original-only and the admin view's `encoder.error` says why.
| `flac-mp4` (**default lossless**) | FLAC in MP4, `.m4a`, faststart | `audio/mp4; codecs=flac` | fragmented MP4 | yes |
| `flac` | native FLAC | `audio/flac` | FLAC | no |

Why MP4: the iOS feasibility test measured AVPlayer seeks landing about
0.5 s late in Ogg Opus (with a misreported duration) and about 0.9 s early
in native FLAC, while Opus-in-MP4 and FLAC-in-MP4 seek accurately. MP3
originals seek noisily on iOS but `original` stays offered.

Every row's arguments, the ffmpeg version line and the encoder spec are part
of the cache key, so changing a row, a flag or the ffmpeg build never serves
stale bytes.

### MP4 details and gapless guidance

- Cached MP4 files are faststart (`moov` before `mdat`); production verifies
  this after every encode and the tests check it on every MP4 output.
- The encoder delay is carried in the edit list: Opus pre-skip (312 samples)
  is in `dOps` **and** as the first edit's `media_time`; AAC priming (1024
  samples) is the edit's `media_time`. Decoded position 0 is source position
  0 (tests measure tone marks within 10 ms on every output).
- The movie timescale is set to the output sample rate, so the edit list's
  `segment_duration` ends on the exact last source sample (the default
  timescale of 1000 would round to a millisecond). Players that honour the
  MP4 edit list (AVFoundation does) play the source length exactly, which is
  what gapless album playback needs; a player that ignores it hears the
  encoder delay at the start and up to one frame of padding at the end.
- Live (fragmented) MP4 uses `empty_moov+delay_moov+default_base_moof` with
  ~1 s fragments. `delay_moov` holds the moov until the first fragment is cut
  so it also carries the edit list; without it live AAC played 1024 samples
  late. Live output is for immediate playback only: positions are accurate
  but it is never stored as a download.
- Ogg Opus stores pre-skip in its header; native FLAC has no delay.

### Preserved and dropped

- Duration: within 50 ms of the source (worst measured: Opus/MP4 36 ms,
  Opus/CAF 40 ms, Ogg 22 ms, AAC 16 ms, lossless exact). Production rejects
  an output outside max(100 ms, 0.1%).
- Chapters: kept in MP4 and Ogg rows. The MP4 muxer writes both `chpl` and a
  QuickTime chapter text track (which ffprobe lists as a `data` stream; it is
  what AVPlayer reads). CAF and native FLAC drop chapters.
- Tags including ReplayGain: kept (`-map_metadata 0`; MP4 uses
  `use_metadata_tags`). CAF drops them.
- Cover art, video and subtitle streams: always stripped; an output with
  artwork fails verification.
- Lossless rows decode to exactly the source samples (tested by PCM hash).

## Representations

| Route | Response |
|---|---|
| `GET /v1/music/tracks/{id}/representations` | `{track_id, audio_version, representations, duration_ms, live_streaming}` |
| `GET /v1/books/{id}/representations` | `{book_id, tracks: [{track_id, media_revision, duration_ms, representations}], totals: [{profile, estimated_bytes, ready_tracks, total_tracks}], live_streaming}` |
| `GET /v1/episodes/{id}/representations` | `{episode_id, edition_id, representations, duration_ms, live_streaming}` |

Each representation: `profile, codec, container, mime_type, bitrate_kbps,
sample_rate_hz, bit_depth (lossless only, else null), channels, lossless,
estimated_bytes, bytes (null until cached), sha256 (null until cached),
ready, url` (the audio route with `?profile=`), plus `note` when a floor
applied. `codec` is the contract codec (`pcm` for WAV). `container` is
`mp3`, `m4a`, `ogg`, `flac`, `wav` or `caf`. `live_streaming` is false when
`uncached_original_only` is set (uncached profiles then answer 409 until
cached).

## Streaming semantics (audio routes with `?profile=`)

Applies to `/v1/tracks/{id}/audio`, `/v1/episodes/{id}/audio` and, once the
music module calls the hook, `/v1/music/tracks/{id}/audio`.

Query: `profile` (default `original`), `t` = start time in seconds
(`^[0-9]{1,6}(\.[0-9]{1,3})?$`, transcoded profiles only). Repeated
parameters are `400 invalid_request`. Without `profile` (or with
`original`) and without `t`, the module's own handler serves the original
exactly as before.

| Case | Status | Headers / body |
|---|---|---|
| Profile not in the kind's ladder, malformed `t` | `400 invalid_request` | |
| `t` with `original` (or a passthrough `flac`) | `400 t_requires_transcode` | |
| `t` ≥ duration | `400 start_out_of_range` | |
| Valid profile the file does not offer | `409 profile_unavailable` | |
| Passthrough (`original`, native-row `flac` of a FLAC source) | as the original | `X-Neptone-Representation-State: cached`, `X-Neptone-Profile` |
| Cached representation, no `t` or `t=0` | `200`/`206`/`304`/`412`/`416` exactly like originals | `Accept-Ranges: bytes`, `Content-Length`, strong `ETag` = quoted SHA-256 of the bytes, `If-Range`, `If-None-Match`, `If-Match`; `X-Neptone-Representation-State: cached`; with `t=0` also `X-Neptone-Start-Time: 0.000` (the cached file starts at the source start, so it is served as is) |
| Uncached, no `Range` or a range starting at byte 0 | `200` live | chunked; **no** `Content-Length`, **no** `ETag`; `Accept-Ranges: none`; `Cache-Control: no-store`; `X-Neptone-Representation-State: streaming`; `X-Neptone-Representation-Ready: false`; `X-Neptone-Start-Time: 0.000`; trailer `X-Neptone-Representation-Final: ready|pending` on a complete stream |
| Uncached, `Range` starting after byte 0 (no `t`) | `409 representation_not_ready` | `Retry-After: 5`; background completion has been started |
| `Range: bytes=-0` (zero-length suffix) | `416 range_not_satisfiable` | cached or not |
| Any request with `t` > 0 (cached or not) | `200` live from `t` | as live above; `X-Neptone-Start-Time` = the actual source time of output position 0 (seconds, 3 decimals); `X-Neptone-Representation-Ready: true` when a complete cached file exists (the client may switch to it with ranges) |
| The encoder refuses or fails before the first 32 KiB of output | `409 encode_failed` (or `409 output_verification_failed` when the whole output was produced but misses the source duration) | never `500`; the failure is remembered (below) |
| The same profile failed deterministically within the last 10 minutes | `409 encode_failed` / `409 output_verification_failed` | the encode is not re-run |
| `uncached_original_only` set, or a row without a live form, and uncached | `409 representation_not_ready` | `Retry-After: 5` |
| Live slots exhausted | `429 transcode_limit` | `Retry-After: 5` |

Always on profile responses: `X-Neptone-Profile` (served profile),
`X-Neptone-Media-Revision` (source digest the bytes derive from),
`X-Neptone-Duration-MS` (source duration). `HEAD` returns the same status
and headers a `GET` would, answered from the plan: it never starts an
encoder, queues a job or takes a live slot (uncached profiles and `t`
included).

Live output is held until 32 KiB (or the whole output, for a short source)
is encoded before the status line is sent, so a source that fails to decode
early is a `409`, not a `200`. ffmpeg reports the final output time, and a
live output that ends cleanly but misses the source duration by more than
the verification tolerance (max(100 ms, 0.1%) — a truncated or corrupt
source the decoder skipped over) counts as a failure. Any failure after the
status line was sent aborts the response (HTTP/2 stream reset, or the
HTTP/1.1 connection closed before the terminating chunk): the client sees a
transport error and **no** `X-Neptone-Representation-Final` trailer. The
trailer is only sent on a complete stream, so its absence means failure;
`ready|pending` only says whether the cached file exists yet.

Encode failures that would repeat for the same source and profile
(`encode_failed`, `output_verification_failed`) are remembered for 10
minutes per cache key (source digest, profile, encoder row): streams, `HEAD`
and downloads answer them at once instead of re-running the encode.
Transient failures (`timeout`, `cancelled`, `cache_full`, `disk_full`) are
retried immediately.

Lossy targets are capped at what the encoder accepts for the output channel
count (libopus: 256 kbps per channel; native AAC: 6144 bits per frame per
channel), noted `capped_<n>k`; rungs that collapse onto the same bitrate are
dropped. Mono music offers `320` at 256 kbps; 5.1 is downmixed to stereo. Live and cached streams count toward the core
stream limits (4 per device, 64 total, `429 stream_limit`), end when the
certificate expires, and are cut immediately on device revocation or grant
change (the connection is aborted, so a truncated live body never looks
complete). A live request starts (or joins) background completion of the
same representation, which keeps running if the listener leaves; the next
request is served from the cache with ranges. Live seeks are input seeks;
the tests measure the first tone mark after `t` within 30 ms of where it
should be, for Opus/MP4, AAC/MP4 and Ogg Opus.

## Downloads

All routes are listener routes on the calling device.

- `POST /v1/me/downloads` body `{"items":[{"kind","id","profile"}]}` (1-100
  items; kinds `music_track`, `album`, `playlist`, `book`, `episode`;
  `profile` required). All or nothing: every item is validated, expanded
  and planned first, then every new download is created in one transaction,
  so a bad item or the device limit creates nothing. Answers `201
  {"downloads":[Download...]}`, one per item in request order. An existing
  download on this device with the same item and profile that is neither
  `failed` nor `stale` is returned instead of a duplicate (repeated items in
  one request answer the same download). Items are expanded by the owning
  module (`DownloadExpander`); unknown or ungranted items are `404`. `409
  download_limit` when the new downloads would take the device past 500;
  more than 1000 files in one item is `413 download_too_large`.
- `GET /v1/me/downloads?device=self|all&state=&cursor=&limit=` pages of
  `DownloadSummary` (no `files`), newest first, opaque cursor,
  `next_cursor` empty on the last page.
- `GET /v1/me/downloads/{id}` returns the `Download` with `ETag` = quoted
  `revision`. Long poll: `If-None-Match` with the last ETag and `wait=1..30`
  holds until the revision changes (`200`) or the wait ends (`304`). A
  matching `If-None-Match` without `wait` is `304`.
- `GET /v1/me/downloads/{id}/files/{fileId}`: a complete file with ranges,
  `Content-Length`, `ETag` = quoted `sha256`, `If-Range`;
  `X-Neptone-Representation-State: cached`, `X-Neptone-Profile`,
  `X-Neptone-Media-Revision`. `409 download_not_ready` (with
  `Retry-After`) while queued/transcoding/failed, `409
  media_revision_changed` when stale.
- `POST /v1/me/downloads/{id}/confirm` body `{"files":[{"file_id","sha256"}]}`
  (1-5000). Every listed file must be ready (`409 download_not_ready`) and
  match (`409 digest_mismatch`); sets `confirmed_at` per file and releases
  its cache pin. Unknown file ids are `404`.
- `DELETE /v1/me/downloads/{id}`: `204`; absent is `404`.

`Idempotency-Key` (lowercase UUID v4/v7) is honoured on POST, confirm and
DELETE through core's `App.Idempotent` (one implementation for every
module): the same key and request replay the stored response, every 2xx and
every 4xx except 401, 403, 408 and 429, with `Idempotent-Replayed: true`;
another request with the key is `422 idempotency_key_reused`; the same key
while the first request runs is `409 idempotency_in_progress` with
`Retry-After: 1`. Keys are scoped to the account and kept 45 days.

File states: `queued` → `transcoding` → `ready`, or `failed` or `stale`
with a `failure_code` from this closed set (the contract enum; a test keeps
the code, the contract and this list equal):

| State | `failure_code` | Meaning |
|---|---|---|
| `failed` | `encode_failed` | the encoder refused or failed on the source |
| `failed` | `output_verification_failed` | the output did not match the source (duration, codec, channels, chapters), e.g. a truncated or corrupt source |
| `failed` | `timeout` | the encode ran past its time limit |
| `failed` | `cancelled` | the job was cancelled |
| `failed` | `cache_full` | the cache could not make room (pinned entries) |
| `failed` | `disk_full` | the filesystem was full twice |
| `failed` | `transcode_queue_full` | the account had too many queued downloads |
| `failed` | `transcode_stopping` | the server was shutting down |
| `failed` | `profile_unavailable` | the transcoder became unavailable |
| `stale` | `item_removed` | the library no longer offers the item: deleted, or marked unavailable by a rescan (the module-level `media_unavailable` is reported as this) |
| `stale` | `access_revoked` | the grant was removed |
| `stale` | `media_revision_changed` | the source digest changed (also during the encode) |
| `stale` | `representation_changed` | the encoder row or plan changed for the file |
| `stale` | `episode_audio_unavailable` | the podcast episode's audio is no longer available |

Transcode jobs (`GET /v1/admin/transcodes`) fail with `encode_failed`,
`output_verification_failed`, `timeout`, `cancelled`, `cache_full`,
`disk_full` or `media_revision_changed`. Download state: `stale` if any file is stale; `failed`
if a file failed and none is in progress; `transcoding` while any file is in
progress (or some are done and others queued); `queued` before anything
started; otherwise `ready`. `bytes` is the exact total once every file is
ready. There is no offline time limit: held files stay playable offline
until the client learns, on contact, that the download is stale or the
device is revoked.
A stale download is final: delete local copies or request again (a new
request creates a fresh download). A ready file whose cache entry was
evicted before the device confirmed it goes back to `queued` and is made
again (identical bytes for an unchanged source and encoder).

Device revocation deletes the device's downloads inside the revocation
transaction (`DeviceObserver`) and releases their holds and pins.

Playlist downloads are a snapshot of the playlist at creation (its granted,
available entries in order, first occurrence of a repeated track). The app
re-requests the playlist when it changes; the old download stays as it was
until the app deletes it.

`GET /v1/me` reports the transcoder through core's `TranscodeReporter`:
features `transcoding` (and `live_transcoding` unless
`uncached_original_only`), and `transcoding: {lossy_codec, lossless_codec,
live_streaming, profiles: {audiobook, podcast, music}}` with each kind's
offered ladder (`null` when the transcoder is unavailable). The admin
device views (`GET /v1/admin/devices`, `GET /v1/admin/accounts/{id}`) carry
`holdings: {downloads, confirmed_files, confirmed_bytes}` per device
through `HoldingsReporter`.

## Admin

- `GET /v1/admin/transcodes?state=&cursor=&limit=`: `{workers, running,
  queued, cache: {used_bytes, limit_bytes, entries, pinned_bytes,
  free_bytes, evictions, reconciled}, jobs: [TranscodeJob], next_cursor,
  encoder, live_streams, uncached_original_only}`. Jobs list active jobs
  (running first) then the last 500 finished (`done`, `failed`,
  `cancelled`), newest first. `reason` is `stream` or `download`.
- `GET /v1/admin/downloads?account=&device=&state=&cursor=&limit=`: pages of
  `AdminDownload` (with `confirmed_files`).

These list routes and `GET /v1/me/downloads` parse their query strictly
(`core.StrictQuery`): a malformed escape, a repeated key or a key not listed
above is `400 invalid_request`.

Metrics: `transcode_jobs_{queued,completed,failed,cancelled,requeued}`,
`transcode_live_{started,refused,failed,aborted}`, `transcode_disk_full`,
`transcode_cache_corrupt`, `downloads_created`, `download_files_revoked`.

## Scheduling

- Cache fills run on a bounded worker pool (`workers`, niced 10, one ffmpeg
  thread each). Live streams have their own semaphore (`live_streams`, not
  niced), so downloads never delay playback.
- Priorities: stream fills before download jobs; round robin across
  accounts within a priority; an account runs at most
  `max_running_per_account` jobs while others wait (work-conserving when
  nobody else is waiting) and queues at most `max_queued_per_account`
  download jobs.
- Deduplication by cache key: identical requests (any account, any item with
  the same source digest) share one job.
- Downloads hold their jobs; when the last hold goes (download deleted,
  device revoked) a queued job is dropped and a running one is killed.
  Stream fills run to completion.
- Timeout per job: 1 min + duration × `job_timeout_factor` (default 0.2).
- Jobs are persisted (`transcode_jobs`); after a restart they are requeued
  and download files take their holds again. Partial outputs in the cache's
  `tmp/` are deleted at start.
- Disk full: one retry after evicting room (2 × estimate + 16 MiB); then the
  file fails with `disk_full`. The API keeps serving originals.

## ffmpeg confinement

- The source is opened by the server through the confined `os.Root` of its
  library, size/mtime checked and SHA-256 verified (in parallel for live
  streams), and passed to ffmpeg as descriptor 3 (`/proc/self/fd/3`); ffmpeg
  never sees a library path or any user string.
- `-nostdin`, `-protocol_whitelist file` (input) and `file`/`pipe`
  (output), an explicit demuxer (`-f`, `-format_whitelist`) and decoder
  (`-codec_whitelist`, `-c:a`) per source, `-threads 1`, bitexact flags, and
  a server-generated output path in the cache's `tmp/`.
- Minimal environment (`LANG=C`), `Pdeathsig` SIGKILL, rlimits on Linux
  (address space 2 GiB, no core, 64 files, CPU time, output size), nice for
  background work, and a per-job timeout.
- Accepted sources: MP3 (mp3float), MP4/M4A/M4B (AAC, ALAC), FLAC, WAV (PCM
  s16/s24/s32/f32), Ogg (Vorbis, Opus, FLAC). Anything else offers only
  `original`.
- If ffmpeg/ffprobe are missing or broken at startup, or the self-test of
  the configured rows fails, the service runs with only `original` and
  reports the error in the admin view.

## Cache

- Content addressed: key = SHA-256 over source digest, profile, encoder
  fingerprint (row, muxer and codec arguments, movie timescale) and the
  ffmpeg version line. Layout `objects/<kk>/<key>.<ext>` plus a
  `<key>.json` sidecar (size, SHA-256, MIME, profile, source digest); files
  are read-only (0400).
- Publish is atomic: hash and fsync the temp file, make room, write the
  sidecar, rename data then sidecar, fsync the directory.
- LRU by last use (sidecar mtime, touched at most once a minute) under
  `cache_max_bytes`. Entries being served are never evicted; entries pinned
  for unconfirmed downloads go last.
- Reconciliation at start: orphan data or sidecars, size mismatches and
  `tmp/` leftovers are deleted. A corrupt entry found while serving is
  removed and remade.
- Safe to lose: deleting the whole cache only costs re-encoding (the pilot
  does this). The cache directory must not overlap the state, backup,
  exchange, TLS, scratch, library or podcast directories (validated), so it
  is never part of backups.

## Configuration

```json
"transcode": {
  "cache_dir": "/var/cache/neptone/transcode",
  "cache_max_bytes": 107374182400,
  "ffmpeg": "/usr/bin/ffmpeg",
  "ffprobe": "/usr/bin/ffprobe",
  "codec": "opus-mp4",
  "lossless": "flac-mp4",
  "workers": 3,
  "live_streams": 6,
  "max_queued_per_account": 256,
  "max_running_per_account": 1,
  "job_timeout_factor": 0.2,
  "uncached_original_only": false
}
```

Only `cache_dir` and `cache_max_bytes` (1 MiB..1 PiB) are required. Without
a `transcode` section only `original` is offered and the downloads routes
still work with `original`. Defaults: ffmpeg/ffprobe in `/usr/bin` (where the API image has them), workers =
max(1, CPUs/2), live streams = max(2, CPUs), running per account =
max(1, workers/2). `codec` ∈ `opus-mp4|aac|opus-ogg|opus-caf`; `lossless` ∈
`flac-mp4|flac`.

## ffmpeg build for the API image

The API and indexer images carry one static FFmpeg 9.1 build (`ffmpeg` and
`ffprobe` in `/usr/bin`) made by `deploy/images/build-ffprobe.sh` from
digest-pinned sources: FFmpeg 9.1, libopus 1.6.1 and zlib 1.4, all static,
built with `--network=none` (`scripts/fetch-ffmpeg-source.sh` downloads and
verifies them). One configure serves the indexer (scan), artwork (music)
and transcoding; the transcoding part is:

```
--enable-libopus --enable-encoder=libopus,aac,flac \
--enable-demuxer=caf --enable-decoder=pcm_s32le,pcm_f32le \
--enable-muxer=mp4,ogg,flac,caf --enable-parser=aac \
--enable-filter=aresample,aformat,anull,atrim --enable-protocol=file
```

on top of the scan set (demuxers `mov`, `mp3`, `flac`, `ogg`, `wav`, `aac`;
decoders `aac`, `mp3float`, `flac`, `alac`, `vorbis`, `opus`, PCM; parsers;
`--enable-swresample`) and the artwork set (JPEG/PNG with zlib, `scale`,
MJPEG encoder, `image2pipe`, `pipe` output), with `--disable-everything
--disable-autodetect --disable-network`. The build fails unless the binaries
are static, offer exactly the `file` and `pipe` protocols and list every
required component, and unless it can encode a silent WAV with each default
row (Opus and AAC in MP4, FLAC in MP4, Ogg Opus, native FLAC) and probe the
results.

This is the tested configuration: `make test-linux` and `make pilots` run in
the toolbox image, which carries this exact build at `/usr/bin/ffmpeg` and
`/usr/bin/ffprobe` (`NEPTONE_FFMPEG`/`NEPTONE_FFPROBE` name it for the
tests). The server under test, the indexer and the transcode pilot use it;
Debian's full ffmpeg (first on `PATH` in the toolbox) only synthesizes and
analyses the test media, because MP3, Vorbis, ALAC and 24-bit sources need
encoders production leaves out.

## Music

Music uses the same mechanism as books and episodes: the music audio route
hands `?profile=` requests to `App.ServeProfile` (after checking
`?version=`), and `music/downloads.go` expands `music_track`,
`album` (disc, track order) and `playlist` (the owner's playlist, a
snapshot) to granted, available tracks. Music tracks use the music ladder,
with `flac` = FLAC-in-MP4 (stream copy from FLAC, encoded from WAV and
ALAC) and lossy profiles never above 90% of a lossy source's bitrate. An
album download at `flac` takes lossy tracks as their `original`.

## Tests

- Unit: planning matrix (24 sources × rows), encoder table, JSON shape,
  profile/`t`/range parsing (fuzzed), cache keys, LRU, pins, in-use,
  reconciliation, restart, sidecar decoding (fuzzed), scheduler priorities,
  round robin, per-account caps.
- Module (fake encoder): streaming headers and status codes, dedupe, holds
  and cancellation, queue limits, fills surviving client exit, live limits,
  revocation, the whole download lifecycle (long poll, 304, resume,
  confirm, pins), paging, idempotency, authorization, stale, eviction,
  restart requeue, disk full, concurrency under `-race`.
- Real ffmpeg (`TestReal*`, Linux reference image; set
  `NEPTONE_REQUIRE_FFMPEG=1` to fail instead of skip): 13 synthesized sources
  through every offered profile and every row, verified with ffprobe as
  described above, live seek accuracy, first bytes on a two-hour source
  (about 40 ms from 0 and 100 ms from 1.5 h), and an end-to-end HTTP
  download and live stream.
- `scripts/transcode-pilot.sh` (part of `make pilots`): the real API,
  indexer and production ffmpeg over mTLS with a header-capable client
  (`media/audiotranscode/pilot`), including a music leg (ladder, no upscale,
  live seek, album download with bit-exact FLAC-in-MP4).
- Contract (`audio/contracttest`): every representations, transcoded
  audio, downloads and admin transcodes/downloads operation through its
  success and error statuses, validated against `api/neptone.yaml`.

## Deviations from the API contract

The contract (`api/neptone.yaml`) now describes what is built: Opus-in-MP4
and FLAC-in-MP4 defaults, `?t=`, the streaming headers and trailer, the 409
and 429 codes, stale-with-reason, playlist snapshots, `GET /me`
transcoding and device holdings. Remaining differences:

- `edition_id` in episode representations and `media_version` of episode
  files is the audio digest, because the media resolver does not expose
  podcast edition ids.
- `503 transcode_stopping` is only answered on the download file path
  during shutdown; audio routes answer `429 transcode_limit` then.
