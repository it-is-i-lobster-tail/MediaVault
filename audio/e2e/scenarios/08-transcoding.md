# 08 Transcoding and representations

**Purpose.** Representations describe exactly what each profile serves; an
uncached profile streams live and completes in the background, after which
it is served from the cache with ranges and a SHA-256 ETag; `?t=` seeks;
the documented 400/409 answers hold (`docs/transcoding.md`).

**Phase.** Parallel. **Test.** `e2e/s08_transcoding_test.go`. Any fixture
set: on the synthetic set the tracks are the "Format Matrix" album and the
book is "Chaptered Book"; on another set they are discovered (the shortest
stereo track of each codec in `music-main`, the first `books-main` book
whose first track is over 5 s and over 40 kbps). The cache is shared and content addressed, so the scenario picks
representations that are not cached yet; on a warm stack it logs and skips
the live steps.

## Steps

1. Account granted `music-main` and `books-main`; `GET /v1/me`.
2. Representations of the FLAC and MP3 tracks; request
   every profile the MP3 does not offer.
3. Parameter errors: unknown profile, repeated profile, malformed `t`, `t`
   with `original` or without a profile, `t` 10 s past the end; `profile=original`
   with a range.
4. Pick an uncached lossy profile; `GET` it with `Range: bytes=0-`; read the
   trailer; poll the representations until ready; `GET` it again, a range,
   `If-None-Match`; `GET ?t=1.5`.
5. Pick another uncached profile; `GET` with `Range: bytes=1000-`; poll until
   ready; repeat the range.
6. Pick a third; `HEAD` it; wait 3 s; read its representation.
7. The book's representations; live `?profile=32&t=3`; a music-only
   profile and an unoffered spoken profile.
8. `GET /v1/admin/transcodes` and the `transcode_live_started` counter.

## Expected

- `/v1/me`: `opus-mp4`/`flac-mp4`, live streaming, music ladder `original,
  flac, 320, 160, 96, 24`, spoken `original, 64, 32, 24`.
- FLAC offers the whole music ladder: `original` ready with the audio
  version as `sha256`; `flac` is `audio/mp4; codecs=flac`, lossless with a
  bit depth; lossy profiles are Opus in M4A at their bitrate with no bit
  depth; unready representations have null `bytes`/`sha256`; urls end in
  `?profile=`. The MP3 offers no `flac` and nothing above 90% of its
  bitrate; unoffered profiles are `409 profile_unavailable`.
- Malformed parameters `400 invalid_request`; `t` without a transcode `400
  t_requires_transcode`; past the end `400 start_out_of_range`;
  `profile=original` is the cached original.
- Live: `200`, `X-Neptone-Representation-State: streaming`, `Accept-Ranges:
  none`, `Cache-Control: no-store`, no `Content-Length` or `ETag`, ready
  `false`, start `0.000`, profile, media revision and duration headers, a
  fragmented MP4 body, trailer `ready` or `pending`. Afterwards the profile
  becomes ready and is served `cached` with exact length, `ETag` = `sha256`
  = digest of the body, faststart (`moov` before `mdat`), byte-exact ranges
  and `304`. `?t=1.5` is live with a start time in [1.0, 1.6] and ready
  `true`.
- A later range on an uncached profile is `409 representation_not_ready`
  with `Retry-After: 5`, and the profile completes in the background.
- `HEAD` returns the headers and does not start an encoder.
- The book offers only spoken profiles at most 90% of its bitrate, mono at
  32 and 24; the live stream works; `160` is `400`, an unoffered spoken
  profile `409 profile_unavailable`.
- The admin view shows two workers, four live slots and finished `stream`
  jobs; `transcode_live_started` increased.
