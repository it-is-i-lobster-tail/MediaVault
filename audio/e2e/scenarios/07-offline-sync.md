# 07 Offline sync and replay

**Purpose.** An offline client replays its queued writes with the
`Idempotency-Key`s it persisted; lost responses never cause a double apply,
conflicting writes surface as `412`, and an unusable cursor means
"resnapshot".

**Phase.** Parallel. **Test.** `e2e/s07_offline_sync_test.go`.

## Steps

1. Account with `music-main`, `books-main` and `podcasts`; full snapshot;
   delta with the snapshot's cursor.
2. Queue (each with its own key): create a playlist with 2 tracks, add 2
   tracks (`If-Match`), favourite a track. Send each twice ("response
   lost"), then replay the whole queue again.
3. Reuse the create key with a different body.
4. Plays: a batch of 3 plays, its replay under the same key, the same play
   ids under a new key, one play id with different content.
5. Book progress from two devices: create on device 1, update on device 2,
   then device 1 replays its stale update (new key, old `If-Match`).
6. A book bookmark (queued, sent twice), episode progress, an episode
   bookmark and the episode queue.
7. Delta since the snapshot; delete the book bookmark; next delta.
8. Cursors: other `kinds`, another account's, a `{}` cursor, garbage,
   positioned past the change log; then a new snapshot and a
   `kinds=music_track` pass.

## Expected

- The snapshot is `full_snapshot: true`, has every music track, book and
  show, some episodes and the library grants; the delta right after it is
  empty and not flagged as a snapshot.
- The delta carries `book_progress` (1500 ms), `book_bookmark`,
  `episode_progress` (1200 ms), `episode_bookmark` and `episode_queue`
  (id `queue`), each item of its change's kind; the deleted bookmark comes
  back as a `delete` with reason `deleted`.
- Playlists and favourites appear in sync as the contract promises: the
  new playlist as an `upsert` carrying the playlist, the favourite as an
  `upsert` with id `music_track:<id>` carrying the favourite.
- Replays return the stored response with `Idempotent-Replayed: true` (same
  id, same `ETag`, a replayed `If-Match` write never turns into a 412); the
  playlist ends with 4 entries and exactly one playlist exists.
- A reused key with a different request is `422 idempotency_key_reused`.
- Plays: 3 accepted; replay is the stored response; the new key gives 0
  accepted / 3 duplicates; changed content is rejected with
  `idempotency_key_reused`.
- The stale progress write is `412 stale_revision`; the saved position stays
  at device 2's value until device 1 writes with the current revision.
- Every unusable cursor (including another account's, and a real cursor
  with one byte altered or cut short, since cursors are authenticated) is
  `410 cursor_expired`, and a new snapshot works.
- Every cursor fits the contract's `Cursor` pattern (at most 2048
  characters) with three libraries granted.

**Gap.** Real cursor expiry needs the 180-day change-log retention to
pass, and an authenticated cursor cannot be forged from outside, so a
cursor positioned beyond the log is covered by the unit tests only.
