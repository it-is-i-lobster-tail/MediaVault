# 09 Downloads

**Purpose.** A device downloads an album, a book and a podcast episode
through the whole lifecycle — request, long poll, fetch with resume,
confirm — sees a download go stale when its source changes, and deletes
downloads (`docs/transcoding.md`, "Downloads").

**Phase.** Parallel. **Test.** `e2e/s09_downloads_test.go`. Any fixture
set: on the synthetic set the album is "Format Matrix" and the book "Two
Part Book"; on another set the album is the `music-main` album with the
fewest tracks that mixes lossless and lossy ones, and the book the
`books-main` book of two or more tracks with the least audio. `lab-dl` is
seeded from the synthetic set on every run. The stale step changes a file in the `lab-dl` library, which only
this scenario uses.

## Steps

1. Account granted `music-main`, `books-main`, `podcasts`, `lab-dl`; devices
   D1 and D2.
2. On D1 request, with an `Idempotency-Key`: the album at `flac`, the book
   at `32`, the lab-dl MP3 at `original`, and an available
   baseline episode at `24`; replay the request; request the album again
   without a key; request an unknown album.
3. Long poll each download (`If-None-Match` + `wait`) until ready; poll an
   unchanged ready download with `wait=2`.
4. Check the file plans; fetch every file, resume its second half with a
   matching `If-Range`, send a mismatched `If-Range`.
5. Confirm the album with a wrong digest, an unknown file, then correctly
   (with a key) and replay.
6. List D1's downloads, D2's (`self` and `all`), `state=stale`; read one of
   D1's from D2; operator `/v1/admin/downloads` and device holdings.
7. Re-encode the lab-dl MP3 in place (tags kept), scan, wait for the new
   `audio_version`; read the lab-dl download and its file; list stale;
   request the track again and fetch it; re-read the other downloads.
8. Delete with a key and replay; read the deleted download and a file;
   delete it again; delete the rest.

## Expected

- `201` with one download per item in order, bound to D1; the replay has
  `Idempotent-Replayed: true`; the repeated album request returns the same
  download; an unknown item is `404`.
- Downloads become `ready`; `ETag` = revision; an unchanged long poll holds
  for the wait and answers `304`.
- Album files follow album order; lossless tracks are `flac`
  (`audio/mp4; codecs=flac`), lossy tracks `original`; book files are
  `book_track` at `32` or a lower offered profile; the episode is one
  `episode` file.
- Every file: `200`, exact `Content-Length`, `ETag` = `sha256` = body
  digest, `cached`, profile and media-revision headers; originals' digest
  equals `media_version`; resumed ranges are byte-exact; a mismatched
  `If-Range` returns the whole file; `bytes` is the sum of the files.
- Confirm: wrong digest `409 digest_mismatch`, unknown file `404`, success
  sets `confirmed_at`, the replay is marked replayed.
- Summaries carry no `files`; D2 lists none for itself and all of D1's with
  `device=all`, but cannot read D1's download (`404`); the operator sees
  them and D1's `holdings.confirmed_files`.
- After the change the lab-dl download is `stale` with
  `media_revision_changed` (no `offline_until` field), its file is `409
  media_revision_changed`; a new request creates a fresh download of the
  new version; the other downloads stay `ready`.
- Delete `204` (replayed `204`), then `404` for the download, its files and
  a second delete; nothing is left.
