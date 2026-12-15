# 02 Music end to end

**Purpose.** A listener with a music library can browse, search, see
artwork, play every codec with byte ranges, and manage playlists with
revision-checked writes, as `docs/music.md` describes.

**Phase.** Parallel. **Test.** `e2e/s02_music_test.go`.

## Steps

1. Create an account granted `music-main` and enroll a device.
2. Page `/v1/artists`, `/v1/albums`, `/v1/genres`, `/v1/music/tracks`; read
   an album, its artist and its tracks; repeat with `If-None-Match`; send a
   malformed cursor.
3. Search tracks by prefix (`kinds=music_track`), albums and artists
   (`kinds=album,artist`); send an empty query.
4. Fetch the album artwork at 1200, 600, 300 and 96; repeat each with
   `If-None-Match`; ask for an unsupported size, an unknown hash, and the
   hash from an account without music.
5. For one track of every codec (FLAC, MP3, Vorbis, Opus, AAC, ALAC, WAV):
   full body, `100-299`, suffix, open-ended, unsatisfiable and multiple
   ranges, `If-None-Match`, mismatched `If-Range`, `HEAD`, `?version=`
   right and wrong; compare with the library file on disk.
6. Playlist: create with two tracks, insert without/with `If-Match` and with
   a stale revision, reorder with a partial and a full list, remove with an
   `Idempotency-Key` and replay it, reuse the key for another body, rename,
   list, search for it, look at it from another account, delete.

## Expected

- Lists page with opaque cursors and strong ETags (`304` on revalidation);
  only `music-main` albums are visible; album track counts add up to the
  track list; album tracks in disc/track order; malformed cursor `400`.
- Synthetic set: "Format Matrix" has 7 tracks, its release MBID and art;
  "Synthetic Compilation" is a two-disc Various Artists compilation.
- Search returns only the requested kinds and finds the album; empty `q`
  is `400 invalid_request`.
- Artwork is `image/jpeg`, `ETag "<hash>-<size>"`, `Cache-Control …
  immutable`, longest edge ≤ the size and never larger than the next size
  up; `304` on revalidation; bad size `400`; unknown or invisible hash `404`.
- Every codec plays: the body's SHA-256 equals `audio_version`, the ETag and
  the file on disk; ranges are `206` with the exact bytes and
  `Content-Range`; past the end `416`; two ranges `416 single_range_only`;
  `If-Range` mismatch returns the whole file; `HEAD` has headers only;
  wrong `version` is `409 media_revision_changed`.
- Playlist writes: `428` without `If-Match`, `412 stale_revision` when
  stale, `409 playlist_order_mismatch` for a partial order; the replay
  returns the stored response with `Idempotent-Replayed: true` and does not
  remove a second entry; a reused key is `422 idempotency_key_reused`; the
  playlist is invisible (`404`, not found by search) to another account and
  `404` after deletion.
