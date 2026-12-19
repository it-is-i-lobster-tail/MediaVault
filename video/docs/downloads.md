# Offline downloads

Status: Stages A and B are built: grants, `highest`, options and
estimates, the signed `/dl/` route, revocation, offline progress `at`,
`may_download`, `mediavaultctl download` (Stage A), and the encoded levels
`high`, `medium` and `low` as software HEVC (libx265) with their own
worker pool and encode-ahead cache (Stage B). Hardware HEVC is not built.
Where the build differs from the plan below is listed under "Stage A as
built" and "Stage B as built"; the findings that shaped the signed route
are under "Findings".

## How it works

The iOS, iPadOS and macOS app saves an HLS stream with
`AVAssetDownloadURLSession` (tvOS does not download). The server hands out a
**download grant**: a row that authorises one device to fetch one media file
as fMP4 HLS through signed URLs, for 30 days, renewable.

1. The app calls `POST /downloads/options` (`getDownloadOptions`) for the
   chosen file to show which levels exist, what video each delivers and the
   estimated sizes, per audio stream and mode.
2. `POST /downloads` (`createDownload`) makes the grant (201 `Download`,
   `state` `preparing` or `ready`) with `url`
   `/api/v1/dl/{download_id}/{token}/hls/master.m3u8`.
3. Once `ready` (event `download.changed`, or `getDownload`), the app starts
   an `AVAggregateAssetDownloadTask` on that URL with the audio and text
   subtitle media selections it wants, and fetches image subtitles
   (`subs/{key}.sup`, `.sub`, `.idx`) with an ordinary background
   `URLSession` download from the track's `image_url`.
4. When the task finishes (or the person removes the download) the app calls
   `DELETE /downloads/{id}`. The copy on the device is unaffected.

A grant is not a play session: it never ends one, never shows as playing,
sends no `playback.*` event, writes no progress and has no idle timeout.

## Decisions

**Grants belong to a device and its sign-in session.** Rows hold `user_id`,
`device_id`, `auth_session_id`. Every download operation looks only at the
caller's device: another device's grant is 404, also for the same user. The
auth hook that ends play sessions (`auth.BeforeSessionsEnd`) also revokes the
session's live grants (`signed_out`) in the same transaction. Unlike play
sessions the rows are not deleted with the auth session (`auth_session_id`
is set NULL), so a device that signs in again learns what happened. Revoking
a device deletes it and its grants (`ON DELETE CASCADE` on `device_id`).

**Token: an HMAC over the download id only.** Apple's downloader resumes by
URL, so the URL may never change while the grant lives, and renewal moves
the expiry; the expiry therefore cannot be inside the token as it is for
play URLs. `token = base64url(HMAC-SHA256(key, "mediavault-video-download-v1\x00" ||
download_id))` (43 characters), with the existing URL signing key. The
domain-separation prefix keeps a download token from ever verifying as a
play token or the reverse. Verification: HMAC first in constant time (no
database read for a forged token), then the row: it must exist, be
`preparing` or `ready`, and `expires_at` must be in the future. Every
failure is the play route's uniform 404 body. Consequence: replacing the URL
signing key breaks every download in progress (say so where the key is
documented).

**Signed route.** `GET /api/v1/dl/{download_id}/{token}/{resource...}`
(and HEAD), registered by hand with `ClassSigned` like the play route, not in
the spec's paths. Resources mirror the play route minus `file`:
`hls/master.m3u8`, `hls/v/...` (copy), `hls/v0/...` (encoded), `hls/a{n}/...`,
`hls/s{key}/media.m3u8`, `subs/{key}.vtt|.sup|.sub|.idx`. After verification a
request that cannot be answered yet is held open, never answered 503
`preparing` (see "Findings" 1); `worker_unavailable` 503 only once the
worker has been unreachable for a while. Media requests extend nothing.

**States.** `preparing` (keyframe index being built for `highest`; an
encoded level skips it, see "Stage B as built"), `ready`, then one final state:
`failed` (`failure_code`: `source_unsupported`, `encode_failed`), `expired`
(read as expired once `expires_at` passed; a sweeper writes it; no event),
`revoked` (`revoked_reason`). "Complete" is the client's knowledge, not a
state; `encoded_segments` / `total_segments` show the server's side. Final
grants keep their row without `url` for 7 days (listed and readable, so an
absent device learns their fate), then a sweeper deletes them. `create`
never answers 503 `preparing`: it returns a `preparing` grant instead.

**Revocation.** `signed_out` (auth hook), `access_removed` (library access
changes, checked when access grants change and lazily on every signed
request), `file_changed` (the grant stores the file's size and mtime at
creation; a scan that sees them change, or a signed request that finds them
different, revokes), `file_removed` (file or item deleted by a scan),
`downloads_disabled` (an admin sets `may_download: false`, or the server
starts with `MEDIAVAULT_VIDEO_DOWNLOADS=false`). Removing a level from
`MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS` or turning lossy HDR off does not touch existing
grants. Each revocation sends `download.changed` after the commit.

**Levels.** `highest` copies the video by the play-session copy rules
(`playback.Decide` with HLS forced), except that `max_video_bit_rate` is
ignored (local playback); a copy refusal is `video_unsupported` and 422
`download_unsupported`. `high`/`medium`/`low` encode HEVC at a shorter side
of at most 2160/1080/720 lines of the display picture (anamorphic and
rotation as in the transcode ladder), even dimensions, aspect kept. Level L
is `above_source` when the source's shorter side is not larger than the
next lower level's lines (so a 1080 source has no `high`; a 1440 source has
`high` at 1440); `low` never is. Output larger than the client's
`max_width` x `max_height` is `video_unsupported`; so is a client without
`hevc`. HDR: HDR10, HDR10+ (dynamic metadata dropped), Dolby Vision with an
HDR10 base (profiles 7 and 8.1: base layer only) become Main 10 HDR10 with
the static metadata (mastering display, MaxCLL/MaxFALL) kept; HLG and DV 8.4
become Main 10 HLG; DV without a compatible base (profile 5) and any HDR
source with `dynamic_range: sdr` or a client lacking the range in `hdr` are
`needs_tone_mapping` (for `highest`, `sdr` of an HDR source is
`needs_tone_mapping` and a client lacking the range is `video_unsupported`).
SDR becomes Main 8-bit. Every unavailable reason except `video_unsupported`
is 422 `download_level_unavailable` at create, the reason in `detail`
(the Problem schema allows no extra members; options gives the enum).
`not_permitted` means the level is not in `MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS`.
Order of reasons when several apply: `not_permitted`, `above_source`,
`video_unsupported`, `needs_tone_mapping`, `hdr_disabled`,
`encoder_unavailable`.

**Audio.** Mode default: `lossless` for `highest`, `surround` otherwise; any
mode with any level. `lossless` = the HLS rules (copy, else FLAC when the
client lists `flac`, else E-AC-3/AAC). `surround` = AAC, channels
min(source, 6, `max_audio_channels`), 64 kb/s a channel (384 kb/s for 5.1,
the worker's existing default formula); `stereo` = AAC at most 2 channels,
128 kb/s. An AAC source within the channel limit is copied. AAC 5.1 is new:
the worker's AAC is stereo-only today, and the channel layout must be the
standard 5.1 (side or back mapped to AAC's 5.1) with an `EXT-X-MEDIA`
`CHANNELS="6"`. Default `audio.streams` = every audio stream; the default
rendition is the file's default stream if included, else the first listed.

**Subtitles.** Default = every deliverable text track plus every PGS/VobSub
track; `[]` = none; a key for a track that is neither is 400.

**Multi-part.** One grant per file (part); `part_index`, `part_count`,
`part_offset_ms`, `next_media_file_id` as in `PlaySession`. Without
`media_file_id` the first part of the first version (not the resume part).

**Limits and permissions.** At most `MEDIAVAULT_VIDEO_DOWNLOADS_MAX_PER_DEVICE`
grants per device in `preparing`/`ready` (409 `download_limit`, the
`passkey_limit` convention; checked in the insert's transaction). Per-user
`users.may_download` (default 1; `User`, `AdminUser`, create/update user);
false gives 403 `downloads_not_permitted` on create, options and renew, and
revokes live grants. Server switch off: 404 `downloads_disabled` on create,
options and renew (the `*_disabled` convention); list, get and delete keep
working. Renewing a final grant is 409 `download_ended`.

**Encoding, cache and priority (worker).** One worker job per (grant,
rendition), job ids minted by MediaVault as for play. Encoded levels use the
fixed 6-second segment plan of transcodes (tail under 3 s folded in), so
`total_segments` is known at create and the playlists can be served before
encoding. Download encodes have their own pool
(`MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES`), never take or stop a live playback
slot, and run their ffmpeg at a lower CPU priority (setpriority on the child)
so live transcodes win. With a cache (`MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES`
> 0, under `<scratch>/mediavault-media`) a job encodes ahead while the device
is away; when the cache is full it pauses (stop, restart at the next
segment, like the transcode lookahead). A segment a device is waiting for is
always encoded, whatever the cache holds, so one grant's backlog cannot
starve another device that is fetching. A served segment stays until the
grant's next 10 later segments were served, or the grant ends (Apple's
downloader retries a failed segment); a request for an evicted segment
restarts encoding at it. With cache 0 the job encodes only while the device
fetches, with the transcode lookahead (5 segments) in scratch, and gives up
its slot after 60 s without requests. The worker restarting empties the
cache; jobs restart where requested. Deleting a grant drops its jobs and
cache. Worker health reports `running_encodes`, `max_encodes`,
`cache_bytes`, `cache_max_bytes` (for `ServerStatus.downloads`) and whether
it has a download encoder (else levels are `encoder_unavailable`).

**Estimates.** `highest`: video from the keyframe index (`gop_bytes` sum)
else stream bit rate x duration; copied audio bit rate x duration; FLAC by
the existing estimate (source + 10%, else 700 kb/s a channel). Encoded
levels: see "Estimates" under Stage A as built (the first rule,
min(level ceiling, source video rate scaled by pixel ratio) x 0.6, fell
short by multiples on hard sources). AAC: its rate
x duration. Text subtitles count as 0. All are estimates and say so.

**Offline progress (`at`).** New column `user_data.progress_at` (nullable
unix ms): the effective time of the last applied played-state change
(progress, played, unplayed). Neither existing column fits:
`updated_at` also moves for favourites, and `last_played_at` is not set by
`markUnplayed`. Rule: `eff = min(at, now)` when `at` is given, else `now`;
if `progress_at` is not NULL and `eff < progress_at` the change is skipped
(200 with current `UserData`, no event); otherwise it applies as today and
sets `progress_at = eff`, and `last_played_at` (where the change sets it)
to `eff`. Equal times apply. Play-session progress sets `progress_at = now`.
On a container each leaf is compared on its own (one transaction; one
`user_data.changed` for the container if any leaf changed). Migration
backfills `progress_at = last_played_at` (NULL stays NULL: any change
applies). Clamping every future `at` to now (rather than allowing a few
minutes of skew) keeps `progress_at` at or before the server clock, so a
change sent without `at` is never skipped.

## Findings

1. **Apple's downloader and 503.** `AVAssetDownloadURLSession` does not
   honour `Retry-After`: it asks again about 5 s after a 503 and fails the
   whole download task on a second one. It also gives up on a request that
   has sent nothing for about 10 s and asks again, indefinitely. So the
   download route never answers 503 `preparing`. While a grant is
   `preparing` (its keyframe index being built), or a resource waits on
   background work (a subtitle conversion) or on a busy worker, the request
   is held, re-resolving the grant every second (a grant deleted or revoked
   meanwhile ends the hold with the uniform 404). The work runs in the
   background under the playback service's lifetime, not the request's, so
   it carries on across the downloader's re-asks. Bounds
   (`api.DownloadHoldOptions`): an unreachable worker is waited for up to
   30 s per request, then 503 `worker_unavailable`; once download work has
   found the worker unreachable for 2 minutes with no success since,
   requests answer 503 `worker_unavailable` at once. A worker that answers
   busy is up (see Finding 5): its answer stops the outage clock, and the
   request is held like one on a preparing grant (up to 10 minutes). Trade-off: holding
   forever would hide a worker outage behind requests that never end and
   tie up server connections; failing fast after 2 minutes costs the app
   one failed task, which it resumes on the same URL once the worker is
   back. A grant still preparing after 10 minutes (far longer than any
   keyframe index takes) is answered 503 `preparing` so no request is held
   without bound. `createDownload` waits up to 5 s (or the service's
   prepare wait, if shorter) for the grant to become `ready`. The play
   route is unchanged (it answers 503 `preparing` with `Retry-After`, which
   AVPlayer honours).
2. **Play sessions on the same device.** A grant is independent of play
   sessions: creating, using and stopping a play session on the grant's
   device (also on the same file) leaves the grant and its URLs working; a
   grant never ends a play session, is not listed by `listPlaySessions`,
   sends no `playback.*` event and writes no progress, so continue watching
   follows the play sessions only. The auth hook ends both on sign-out, as
   two separate operations. Tested in `internal/playback/download_test.go`
   (`TestDownloadIndependentOfPlaySessions`,
   `TestDownloadAuthHookKeepsPlaySessionsSeparate`),
   `internal/api/downloads_test.go` (`TestDownloadIndependentOfPlaySessions`,
   over HTTP with the event stream), and end to end in
   `test/e2e/step_downloads_test.go` (a full `mediavaultctl download fetch`
   running while the same device starts and stops play sessions).
3. **"Unknown" audio renditions.** The multivariant playlist always writes
   `NAME` (from the stream's title, else its language, else its format) and
   writes `LANGUAGE` only when the stream has one. The app labels renditions
   by `NAME`; a rendition without a language tag in the file has no
   `LANGUAGE`, and a player that labels by language shows "Unknown". Not a
   server defect: nothing changed. The app should keep labelling by `NAME`
   (the `audio_tracks[].name` of the grant are the same strings).
4. **Stable URLs.** A grant's segment plan (the cut points) is computed
   once when it is prepared and stored in the grant's plan
   (`Plan.Segments`), and its job ids are stored too, so the playlists and
   every segment URI are the same for the grant's whole life, across server
   restarts and a rebuilt keyframe index. The token is an HMAC over the id
   only, so renewal keeps the URL. `mediavaultctl download fetch` checks that
   the multivariant playlist reads the same before and after a full fetch,
   and the e2e test compares two full fetches byte for byte.

5. **Idle grants filled the worker's download jobs** (found by an
   independent tester). Preparation created a worker job for every copied
   audio rendition and left it; the worker's download job cap
   (`MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS`, 6) is shared by every grant and an
   idle job lived 5 minutes, so a few grants made and not yet fetched
   made a grant that was being fetched answer 503 `worker_unavailable`
   after the 30 s hold, which fails the app's download; and the busy
   answers counted toward the 2-minute outage clock, after which every
   request failed at once. Fixed so that a grant being fetched is never
   blocked by grants that are not:
   - Preparation still creates each copied audio job (the worker's
     coverage check is the verdict that decides copy or convert), but
     deletes it again before the grant becomes `ready`: a ready grant
     holds no worker job until it is fetched.
   - The worker admits a download job at the cap by removing the least
     recently requested *idle* download job: no request for
     `DownloadEvictAfter` (20 s, above the downloader's ~10 s re-ask), no
     request in progress, no run producing. The evicted grant's next
     request finds `job_not_found` and MediaVault re-creates the job, which
     resumes at the segment asked for. Play sessions' jobs are never
     evicted for downloads (their caps are separate).
   - Only a cap full of jobs in use answers busy. `busy` is now
     `playback.ErrWorkerBusy` (still an `ErrWorkerUnavailable` for the
     play route): it stops the outage clock instead of starting it, and
     the download route holds the request (up to 10 minutes, the
     downloader re-asking meanwhile) instead of answering 503 after 30 s.
   Tests: `TestHLSDownloadEvictsIdle` (worker: the tester's scenario, LRU
   order, a job in use never evicted), `TestDownloadPrepareHoldsNoJobs`,
   `TestDownloadBusyIsNotAnOutage` (service),
   `TestDownloadRouteHoldsOnBusyWorker` (route).
6. **A file that is missing is not a grant that ended.** A scan that does
   not find a file marks it missing and only a later scan that still does
   not find it removes it. Before, a grant of a missing file stayed
   `ready` while its URLs answered 404, which the app reads as "the grant
   ended", only to find it `ready`. Now, while the file is marked missing
   (or cannot be opened: a media root remounting), the grant stays live,
   its URLs are held up to 30 s and then answered 503 `media_unavailable`
   (retryable: the app resumes later on the same URL), preparation waits
   (never revokes), and `Download.source_missing` is true while a scan has
   it marked missing. The removal by a later scan revokes the grant
   (`file_removed`) as before; a file that comes back with another size or
   mtime revokes it (`file_changed`). Tests: `TestDownloadRevocations`
   (`file marked missing keeps the grant`, `preparing grant of a missing
   file`), `TestDownloadRouteMissingFile`.
7. **Encoded grants: inits, cache, stopped encoders, retries, Range**
   (found by an independent tester on Stage B). Each fixed at its cause,
   with a regression test that fails without the fix:
   - *`encode_failed` "init segment differs between runs"* (5 of 18
     tester combinations: 1080p25 with video starting at 0.04 s and 720p
     at 59.94 fps at `low`, PAL 720x576 SAR 16:15 at `low`, 2160p30 at
     `high`). Cause: an init request with no run started a one-frame run
     (`-frames:v 1`); libx265 hands a lone frame a garbage decoding time,
     from which the muxer writes an edit list with an absurd empty edit
     (version 1, two entries, media time -1) instead of the one-entry
     list every real run writes. Fixed twice over: an encoded job's init
     request starts a real run at the newest requested segment (or 0), so
     no one-frame run exists for libx265 at all; and every transcoding
     init (libx265 and libx264) is made canonical before it is compared
     or stored (`canonicalTranscodeInit`): an edit list of empty edits
     followed by one edit from media time 0 to the end becomes the one
     form `[(0, 0, 1.0)]`, which says the same thing (fragments carry the
     timeline in `tfdt`), empty `sdtp` boxes go, and any other edit list
     is refused as a malformed init rather than rewritten. A mismatch
     left after that is the worker's own muxing failing, a transient
     failure retried like a killed run (below), never a verdict. Tests:
     `TestCanonicalTranscodeInit`, `TestEncodeInitStableReal` (the
     tester's four shapes, scaled where that keeps them: the init of a
     one-frame run, of the first run and of runs started at later
     segments are identical after canonicalisation, the concatenated
     stream's sample times read from the boxes are continuous, B-frames
     stay on), `TestTranscodeInitStableReal` (the same for libx264).
   - *Cache thrash.* A run paused only once its job was over its share,
     so on a full cache it encoded a segment, `trimCache` dropped it, the
     resumer (every 5 s) started a run that encoded it again, for ever.
     Now a run goes past the 5-segment lookahead of the newest request
     only while the cache has room for its *next* segment (the largest it
     has written, plus a quarter, capped at the level's per-segment bound;
     the bound alone before it has written any), the resumer starts a job
     only under the same rule, `trimCache` never drops a segment within
     the lookahead of the newest request or one a request waits for, and
     the resumer is woken by what can make room (a request, a run's or
     job's end, a freed slot) with a one-minute net instead of a 5-second
     poll, so a paused job uses no CPU. Tests: `TestEncodeCacheSettles`
     (one grant, three sharing, a cache smaller than one segment's share:
     the simulation reaches a fixed point where nothing is encoded twice),
     `TestEncodePauseNeedsRoom`, `TestEncodeCacheSettlesReal` (a real
     4 MiB cache: no segment encoded twice, no ffmpeg left running).
   - *A stopped encoder's partial segment served whole.* The segment
     muxer's open file counted as complete when the run ended, whatever
     its exit. Now a segment is complete only when the muxer has moved to
     the next file or the run exited successfully; an encoded segment's
     pictures must also reach the next planned start (sample durations
     summed from its `trun` boxes, give or take two frames); a short one
     is retried, and accepted only if a retry ends it at the same time (a
     source with a gap there). The copy and libx264 paths share the exit
     rule. Tests: `TestEncodeStoppedRunReal` (SIGTERM and SIGKILL in the
     middle of a segment: the segment served afterwards has every planned
     frame), `TestEncodeShortSpan`.
   - *One killed encoder failed a 30-day grant.* An encode run that fails
     is retried at the segment it failed at (1 s pause, doubling):
     failures with an outside cause (killed by a signal, the OOM killer
     included; stopped by SIGTERM; out of disk, memory or descriptors; an
     init mismatch; a short segment) up to 5 times, then the job fails
     `CodeInternal`, which MediaVault treats as an outage (the grant stays);
     other failures only after 3 runs in a row fail at the same segment.
     Progress past that segment starts the count again. A worker that lost
     its encoder (no `downloads` block in health) refusing a create is a
     retryable 503 `worker_unavailable`, held on the download route, never
     a 422 or a verdict. Tests: `TestEncodeRetryRules`,
     `TestOutsideFailure`, `TestEncodedGrantWorkerWithoutEncoder`.
   - *MediaVault's `encoded_segments` memory* only grew and was cleared
     wholesale at 10000 entries; it is now forgotten when a grant ends
     (delete, expiry, revocation, failure), only live ready grants are
     remembered, and a full map drops its least recently changed entry.
     Test: `TestEncodedCountsForgotten`.
   - *Ceiling and estimate.* The estimate was min(ceiling, scaled source
     rate) x 0.6, which a detailed source (noise, grain) beats: x265 then
     encodes at the ceiling. It is now min(ceiling, scaled source rate x
     0.6), and the hard bound is `worker.EncodedMaxBytes`: per segment the
     VBV allows `maxrate x duration + bufsize`, plus 3% for x265's VBV
     slack and per-segment and per-frame box overhead. Tests:
     `TestEncodedEstimateUnderCeiling` (the estimate never exceeds the
     bound; a detailed source's estimate is the ceiling),
     `TestEncodedSizeBoundReal` (real encodes of noise stay under the
     bound). Since superseded: the ceiling is now lowered to fit the
     source's bytes and the estimate is a different model (see Peak and
     Estimates under Stage A as built).
   - *Range across two encodes.* A downloader resuming a segment by Range
     after a worker restart could join the start of one encode to the end
     of another (libx265 output is not guaranteed identical across runs
     of different start points or builds). Every download segment now
     carries a strong ETag (SHA-256 of its bytes, 128 bits), and the
     download route honours a single `Range` only with an `If-Range`
     equal to that ETag; otherwise it answers 200 with the whole segment.
     Tests: `TestDownloadRouteSegmentRanges`, `TestEncodeSegmentETagReal`.

## Stage A as built

Where the build differs from the plan above, and why:

- **No 503 `preparing` on the download route**: requests are held (Finding
  1). The spec's "Downloads" description and `DownloadState` say so.
- **`file_changed` and `file_removed` without scan hooks.** The grant
  stores the file's size and mtime; every signed request compares them (a
  file that cannot be read is a 404 without revoking, so a briefly
  unmounted root does not end grants), and the minute sweep checks the
  live grants' files in batches of 200 with a rotating cursor and revokes
  grants whose file or item the library removed or hid, or whose user
  lost access or `may_download`. Hooking the scanner would have tied
  `library` to `playback`; the sweep reaches the same states within a
  minute or two, and the signed route catches a change at once.
- **Preparation checks the copy jobs.** For `highest`, preparation builds
  the keyframe index (no time limit: a long file's index may take
  minutes), stores the segment plan, and creates each copied audio
  rendition's worker job to learn whether the worker copies it, then
  deletes it (Finding 5). A copied audio track the worker refuses (audio
  that does not cover the video) is switched to the HLS conversion at
  that point, under a new job id, before the grant is `ready`, so the
  delivery never changes after the first fetch. A source the worker cannot read fails the grant
  (`source_unsupported`).
- **AAC surround mapping.** `surround` takes the source's channels up to 6:
  mono stays mono, stereo stays stereo, and anything with 3 to 8 channels
  becomes 5.1 when `max_audio_channels` is at least 6 (the worker maps the
  source layout onto standard 5.1), else stereo. Bit rate: 64 kb/s a
  channel, at least 128 kb/s, at most 512 kb/s.
- **Worker download jobs** (`HLSJobRequest.Download`): their own job cap,
  `MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS` (default 6, with the same per-group
  allowance as play sessions), so downloads never take a player's jobs and
  play sessions never starve downloads; their start-up probe uses the
  worker's ordinary pool, not the interactive one players wait on; they
  are kept 5 minutes without requests (60 s for play), may be evicted
  for another grant's job after 20 s without requests when the cap is
  full (Finding 5), and keep 8 produced segments behind the newest
  request (4 for play). A download job never
  transcodes video. Encoded-level settings (`*_DOWNLOAD_MAX_ENCODES`,
  cache, x265) are Stage B.
- **`ServerStatus.downloads`** reports the grant counts; the worker
  fields (`running_encodes`, `max_encodes`, `cache_bytes`,
  `cache_max_bytes`) are absent until Stage B.
- **Events.** `download.changed` is sent when a grant becomes `ready`,
  fails or is revoked. Expiry sends none (as planned) and neither does
  `deleteDownload` (the caller's own action, on its own device).
- **`mediavault-video user set-downloads ID true|false`** and
  `user create --no-downloads` manage `may_download` locally; a running
  server ends the user's grants at its next sweep or the next request.
- **Signing key.** A grant's token uses the URL-signing key; replacing it
  breaks every download in progress (README says so next to the
  variables).

## Stage B as built

Where the encoded levels differ from the plan above, and why:

- **Software only.** Every encoded grant is `encoder: software`
  (libx265); hardware HEVC (NVENC, VA-API, VideoToolbox) is deferred. The
  plan stores the encoder, so a hardware encoder can be added later
  without touching existing grants.
- **`ready` at once.** An encoded level needs no keyframe index: its
  segments are the transcode's fixed 6-second plan (`FixedSegments`,
  ending with the video stream), so the grant is `ready` as soon as its
  plan and job ids are stored, before anything is encoded, and
  `total_segments` is known at create. Segment requests are held (the
  download route's busy hold, up to 10 minutes per request) until the
  segment is encoded; the encode goes on when the request goes away.
  The worker answers a segment still encoding after its segment wait as
  busy (`segment still encoding`), never as a timeout verdict, and an
  encode run counts as stuck only after 30 minutes without finishing a
  segment (a player's run after the segment wait).
- **What is encoded.** One variant, `v0` (so its playlists are
  `hls/v0/media.m3u8`), HEVC tagged `hvc1` in fMP4: Main 8-bit 4:2:0 for
  SDR, Main 10 for PQ (HDR10, HDR10+ without its dynamic metadata, Dolby
  Vision 7 and 8.1 by their base layer) and HLG (HLG, Dolby Vision 8.4),
  transfer, primaries and matrix kept; PQ keeps the mastering display and
  MaxCLL/MaxFALL, which the worker reads from the source (ffprobe side
  data) when it creates the job rather than from the stored probe, so a
  probe stored before those fields existed still carries them. Rate
  control is the level's CRF with a VBV ceiling (`vbv-maxrate` the
  level's peak: its maximum rate, or lower for a source whose video is
  smaller, see Peak; `vbv-bufsize` 1.5 s of it); the level is chosen
  by `worker.PickHEVCLevel` (Main tier) and named the same way in CODECS
  (`hvc1.1.6.L<n>.90` or `hvc1.2.4.L<n>.90`) and in the stream, and the
  multivariant playlist carries `VIDEO-RANGE` (`SDR`, `PQ`, `HLG`). The
  buffer is 1.5 s rather than the planned 2 s because 2 s of 25 Mb/s
  exceeds level 5.1's MaxCPB and would make every 2160p grant level 5.2,
  which fewer devices decode. Only IDR frames forced at the planned
  starts are keyframes (no scene-cut or periodic keyframes), as in
  transcodes, so runs started at any segment splice. Every run's init is
  made canonical before it is compared or kept (Finding 7: the edit list
  in one form, empty `sdtp` boxes dropped), and an init request without
  a run starts a real run, never a one-frame one. The source is
  deinterlaced and rotated as in transcodes.
- **Settings pinned per grant.** The CRF, preset and range are copied
  from the worker's health into the grant's plan when it is made and sent
  on every job create, so reconfiguring the worker does not change a
  grant mid-download. The libx265 build itself is not pinned: replacing
  the worker image during a download may change the bytes of later
  segments of that download.
- **Pool and fair waiting.** Download encodes take one of
  `MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES` slots, separate from both
  transcode pools: they never take or stop a live run, and live runs
  never take theirs. A request that needs a run and finds no free slot
  waits in line (first come, first served) instead of being told busy;
  a run that has held its slot 30 s stops after its current segment
  when someone waits in line and nobody waits on it, so every grant being
  fetched gets turns. The encode's ffmpeg runs at nice 10 (the whole
  process group), so live transcodes win the CPU.
- **Cache.** With `MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES` 0 a job encodes
  the transcode lookahead (5 segments) past its newest request and stops.
  With a cache, each live encoded job may hold its fair share (the cache
  divided among them) and goes past that lookahead only while its share
  and the cache have room for its next segment (Finding 7); a resumer,
  woken by anything that can make room, goes on with such jobs whenever
  a slot is free, without any request; a cache over its size (shares
  shrink when a job arrives) drops the farthest-ahead unrequested
  segments beyond the lookahead of the jobs most over their share; a job
  with a cache is kept 6 hours without requests. A segment a request
  waits for is always encoded and kept, so the cache can briefly exceed
  its size by what requests hold. Served
  segments stay until 8 later ones were requested (every download job's
  keep-behind), not 10 as planned: the downloader re-asks only the
  segment it is fetching, so 8 is ample.
- **Worker restart.** The worker loses its jobs and cache; the next
  request of a grant gets `job_not_found`, MediaVault re-creates the job
  from the stored plan, and encoding resumes at the segment asked for.
- **`encoded_segments`** is held in MediaVault's memory (no migration): the
  longest run of segments from the start that were served or that the
  worker reports stored (`GET /v1/hls/jobs/{id}/status`, asked for within
  1 s when a grant is read). After a MediaVault restart it counts only what
  the worker still holds until segments are served again, so it can go
  down; the client must not treat it as the device's progress.
- **`encode_failed`.** A verdict on the `v0` encode (unsupported or
  failed at create, init or segment, after the worker's retries: Finding
  7) fails the grant with `encode_failed`, but only while the worker
  still offers an encoder; a worker that lost its encoder (an image
  without libx265) refuses every encode, which says nothing about the
  file, so the grant stays `ready` and its video requests are held, then
  answered 503 `worker_unavailable`, until a worker with an encoder is
  back.
- **Segments are whole and tagged.** A segment is served only once the
  encoder moved past it or finished successfully, and an encoded one only
  when its pictures reach the next planned start; download segments
  carry a strong ETag, and a Range is honoured only with a matching
  `If-Range` (Finding 7).
- **Offer.** Encoded levels are `encoder_unavailable` while the worker's
  health (cached a few seconds) has no `downloads` block (no libx265 that
  passes its start-up check, or no answer), and `video_unsupported` also
  when the source cannot be decoded, is outside the encoder's size
  range, or has no duration. The level ceilings in options and estimates
  are the worker's configured maximum rates.
- **Peak.** A level's VBV peak (`max_bit_rate`, `vbv-maxrate`) is its
  ceiling, or lower: the highest rate (a multiple of 1000 b/s) whose
  bound, `worker.EncodedMaxBytes` over the planned segments, is within
  the source video's own bytes (the keyframe index's sum, else the
  video bit rate over the video's span), so a lossy level never comes
  out larger than `highest`'s copy; never under 500 kb/s; a source of
  unknown size keeps the ceiling (`encodedPeak`). A tester's synthetic
  2160p HDR10 HEVC source at 12.7 Mb/s came out of `high` (CRF under
  25 Mb/s) at 61 MB, `highest` at 31.7 MB; its peak is now about
  10 Mb/s. The peak is decided once, at create, and stored in the plan
  with its buffer (`worker.EncodeBufSize`), level and CODECS, which the
  worker and the multivariant playlist's BANDWIDTH read from it; it is
  never recomputed for a grant. For a long film the bound's buffer per
  segment makes the peak about 0.78 of the source's average rate.
- **Estimates.** x265 at the levels' CRF modelled as the source's video
  rate times the pixel ratio to the power 0.75 (bits fall more slowly
  than pixels when a picture is scaled down), times 0.6 for a source
  coded less efficiently than HEVC (1 for HEVC, AV1, VP9), held between
  0.6 x the peak and the peak (0.6 x the peak for a source without a
  rate), times the duration. The old rule (min(ceiling, scaled rate) x
  0.6) put that HEVC source's `high` at 18.9 MB against 61 MB made:
  hard sources (noise, grain, synthetic patterns) encode at the peak
  whatever the model says, and the floor keeps the estimate within
  1/0.6 of a continuous encode at the peak. The honest upper limit is
  `worker.EncodedMaxBytes`: the peak times the duration plus one VBV
  buffer (1.5 s of the peak) per 6 s segment, plus 3% and box
  overhead; the estimate never exceeds it (Finding 7). A short stretch
  can run above the peak by up to the buffer, which is why the bound
  is per segment. A grant's estimate at create no longer shows the
  source's indexed size for an encoded level. Tests:
  `TestEncodedPeakFollowsSource`, `TestEncodedEstimateModel`,
  `TestDownloadOptionsEstimates`.
- **Image.** The worker image builds libx265 4.1 (8-bit and 10-bit in one
  library) into ffmpeg; it is GPL like x264. Its checksum was taken from
  the one download site reachable here; the image was not built here.
- **CLI.** `mediavaultctl download fetch` checks that the variant's CODECS
  match the init segment's `hvcC`, copied HEVC (`highest`) included; `check downloads` holds every level of
  an item to its option (refused with its reason, or fetched whole, an
  encoded grant ready at once, its estimate under its ceiling); `admin
  status` prints the download encode line (running, limit, cache).
- **Copied HEVC CODECS.** A tester's `highest` grant of x265 sources was
  refused by that check: the playlist said `hvc1.….B0`, a constraint byte
  assumed for every HEVC file, while x265 writes `90` (it never sets the
  non-packed flag). The probe now carries the stream's own profile
  space, tier, profile, compatibility flags, constraint bytes and level
  (`VideoStream.HEVC`), which the worker reads with a second ffprobe call
  per HEVC stream (`-show_data` of its extradata): from an hvcC's header
  as it is, since ffmpeg's MP4 muxer writes that header unchanged into
  the copy's hvcC, or from Annex B VPS and SPS combined as the muxer
  combines them. MediaVault names exactly that in CODECS
  (`HEVCConfig.Codecs`), play sessions included. A probe without it
  falls back to the old assumptions with `90`; migration 0007 has the
  next scan probe again every file whose stored probe has HEVC video
  without it. A grant's CODECS is fixed in its plan, so a grant made
  before the rescan keeps the old string: delete and make it again.
  Tests: `TestHEVCConfigMatchesCopiedInit` (real x265 in Matroska, MP4
  and MPEG-TS against the worker's copy init), `TestParseHEVCConfig`,
  `TestXCodecStrings`, `TestReprobeHEVC`.

## For the app

- URL shapes: `url` is `/api/v1/dl/{download_id}/{token}/hls/master.m3u8`
  (append to the server base URL, as play URLs). Inside it:
  `hls/v/media.m3u8` (video of `highest`; `hls/v0/media.m3u8` for an
  encoded level), `hls/a{stream}/media.m3u8` (one per audio
  track), `hls/s{key}/media.m3u8` (text subtitles, pointing at
  `subs/{key}.vtt`), init sections `init.mp4`, segments `{n}.m4s`. Image
  subtitles come from the track's `image_url` (`subs/{key}.sup`, or
  `.sub` with `image_index_url` `.idx`), fetched separately. The URL is
  the same for the grant's whole life; store it.
- States: `preparing` then `ready` (usually `ready` straight from
  `createDownload` for `highest`), then `failed`, `expired` or `revoked`.
  The app may start the download task as soon as it has the URL: a
  request for a preparing grant is held until it is ready. Expect slow
  responses, not 503 `preparing`. A 503 `worker_unavailable` means the
  media worker is down, and a 503 `media_unavailable` that the server
  cannot find the file now (`source_missing` on the grant says when a
  scan saw it missing): resume the task later on the same URL. A 404 on
  a URL means the grant ended: read the grant (`getDownload`) for why.
- Timing: a held request answers within about 10 minutes at worst
  (preparation, a busy worker) and 30 s (an unreachable worker, a
  missing file); the downloader re-asks after its
  own ~10 s silence, which is fine: the work continues in the background.
- Encoded levels are HEVC (`hvc1`): Main for SDR, Main 10 for HDR10 and
  HLG, with `VIDEO-RANGE` in the playlist; check `video.codecs` against
  the device before offering a level. They are `ready` at once, but each
  segment is encoded when needed (or ahead, if the server has a cache):
  a request can be held for minutes on a busy server, the downloader's
  re-asks are expected, and `encoded_segments` / `total_segments` is the
  server's progress, not the device's (it can go down after a server
  restart). `failed` with `encode_failed` means this file cannot be
  encoded at this level; try another level or `highest`.
- Delete the grant (`deleteDownload`) when the task finished or was
  abandoned; renew it (`renewDownload`) to keep fetching past
  `expires_at`. Neither touches the copy on the device.
- Offline progress: send `at` (unix ms, the device's time of the change)
  with `setItemProgress`, `markPlayed` and `markUnplayed` made offline;
  an older change than the server's last is answered 200 with the
  current `UserData` and ignored.

## Configuration

| Variable | Binary | Default | Meaning |
| --- | --- | --- | --- |
| `MEDIAVAULT_VIDEO_DOWNLOADS` | server | `true` | Downloads offered at all |
| `MEDIAVAULT_VIDEO_DOWNLOADS_LEVELS` | server | `highest,high,medium,low` | Levels offered |
| `MEDIAVAULT_VIDEO_DOWNLOADS_LOSSY_HDR` | server | `true` | Encoded levels of HDR sources (`hdr_disabled` when false) |
| `MEDIAVAULT_VIDEO_DOWNLOADS_MAX_PER_DEVICE` | server | `200` | Live grants per device (1 to 10000) |
| `MEDIAVAULT_VIDEO_DOWNLOADS_LIFETIME` | server | `720h` | Grant life from creation or renewal (1h to 8760h) |
| `MEDIAVAULT_MEDIA_DOWNLOAD_MAX_JOBS` | worker | `6` | HLS jobs of download grants, apart from play sessions' (built in Stage A) |
| `MEDIAVAULT_MEDIA_DOWNLOAD_MAX_ENCODES` | worker | `1` | Simultaneous download encodes, 1 to 16 (a worker whose libx265 check fails offers none: encoded levels `encoder_unavailable`) |
| `MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES` | worker | `0` | Encode-ahead cache; 0 = encode only while fetching, else at least 64 MiB |
| `MEDIAVAULT_MEDIA_DOWNLOAD_X265_PRESET` | worker | `fast` | libx265 preset (an x265 preset name) |
| `MEDIAVAULT_MEDIA_DOWNLOAD_CRF_HIGH` / `_MEDIUM` / `_LOW` | worker | `20` / `19` / `19` | x265 CRF per level, 1 to 51 |
| `MEDIAVAULT_MEDIA_DOWNLOAD_MAXRATE_HIGH` / `_MEDIUM` / `_LOW` | worker | `25000000` / `10000000` / `5000000` | Bit-rate ceiling, bits/s, 1000000 to 240000000; VBV buffer 1.5 s of it |

Separate from live playback's `MEDIAVAULT_MEDIA_X264_PRESET`. The chart gets
matching values (`server.downloads.*`; the worker's are
`worker.config.maxDownloadEncodes`, `downloadX265Preset`,
`downloadCRFHigh`/`Medium`/`Low`, `downloadMaxRateHigh`/`Medium`/`Low` and
`downloadCacheBytes`) with the same ranges in its schema; the cache is held
beside the HLS total in the worker's memory scratch, whose `sizeLimit` must
hold both plus 512Mi, and may not exceed the total. The cache default is 0
so an upgrade never takes a node's memory unasked; the preset default favours speed because with cache 0
the encoder must keep up with the device.

## Stage A (grants, `highest`, options, progress `at`)

- Migration 0006 (+ Postgres twin): `downloads` table (id, user_id,
  device_id FK cascade, auth_session_id FK set null, item_id, media_file_id,
  file size and mtime, level, audio_mode, dynamic_range, the stored plan
  JSON, state, failure_code, revoked_reason, created_at, expires_at,
  ended_at; indexes on (device_id, created_at, id) and (state, expires_at));
  `users.may_download INTEGER NOT NULL DEFAULT 1`; `user_data.progress_at`.
  Regenerate the three sqlc packages.
- Config (server variables above) with every problem reported at once.
- `playback`: a download service beside play sessions sharing `Decide` (a
  download variant: HLS only, bit rate ignored, mode/stream/subtitle
  choices), the copy segment plan and the keyframe index flight; the
  signer's download token; the auth hook; the sweeper (expiry, 7-day
  removal); scan hooks for `file_changed`/`file_removed`; access checks.
- `api`: the six handlers, the signed `/dl/` route (`ClassSigned`, route
  table and access matrix entries), problem codes in `problems.go`, `may_download`
  stored and served, `ServerInfo.downloads` and `ServerStatus.downloads` from
  config and the database, `at` on the three user-data operations. Remove the
  501s and the `pendingOps` entries.
- Encoded levels answer `encoder_unavailable` (options) and 422
  `download_level_unavailable` (create).
- `events`: `download.changed`.
- `mediavaultctl download options|create|list|get|renew|delete|fetch`
  (fetch walks the playlists like `check playback`); e2e over the fixtures
  (fetch all, revoke on sign-out, `file_changed`, limit, `at` ordering);
  access matrix, conformance, uniform signed 404s, golden playlists.

## Stage B (encoded levels)

- Worker: an HEVC download job (`HLSVideo` with a download profile):
  libx265 Main 10 with `hdr10-opt`, master-display and max-cll copied from
  the probe, HLG transfer kept, Main 8-bit for SDR; forced IDR at planned
  starts as in transcodes so runs splice; CRF with `vbv-maxrate` /
  `vbv-bufsize`; golden argument lists; start-up check that libx265 is in
  the image (the ffmpeg build adds `--enable-libx265`, still GPL).
  PR 15 (branch `claude/gpu-vendors`) is adding a generic hardware encoder
  layer; once merged, build the HEVC download path on it so hardware HEVC
  (NVENC, others) can be added as encoders of that layer, software first.
- AAC 5.1 in the worker (layout mapping, `CHANNELS="6"`), used only by
  downloads until play sessions want it.
- The download pool, lower CPU priority, encode-ahead cache with the eviction
  rule above, health fields, `encoded_segments` reporting.
- Server: estimates for encoded levels, `encoder_unavailable` from health.
- Chart values and schema for the worker variables; scratch sizing.

## Open points

- Dolby Vision profile detection needs the probe to report the DV profile
  and base-layer compatibility id; until it does, treat every
  `dolby_vision` source as `needs_tone_mapping` for encoded levels.
- New enum values (`DownloadRevokedReason`, `DownloadUnavailableReason`,
  `DownloadFailureCode`) break older Swift clients' decoding; add values
  only with an app release that knows them.
- The hold bounds (30 s busy worker, 2 min outage, 10 min preparation)
  are reasoned from the downloader's behaviour, not measured against a
  real device; check them with the app on a slow worker.
