# 26 Playlist moves and per-route body limits

**Purpose.** Long playlists are reordered entry by entry
(`POST /v1/me/playlists/{id}/items/move`), and the routes that carry long
lists take bodies sized to their documented maxima while every other route
keeps 16 KiB (`docs/api-conventions.md`, "Time and numbers").

**Phase.** Parallel. **Test.** `e2e/s26_playlist_limits_test.go`. Tracks
come from the catalog.

## Steps

1. Account granted `music-main`; a 4-entry playlist.
2. Move the last entry before the first, then back after the third; then a
   stale `If-Match`, both `before` and `after`, neither, the entry as its own
   anchor, an unknown entry, an unknown anchor.
3. Create a 5000-entry playlist (track ids repeated) and reorder it with the
   complete reversed order (about 180 KB). Then 5001 entry ids, a 5001-track
   create, the valid order padded past 256 KiB, and a move padded past
   16 KiB. Delete it.
4. Store a 1000-track music queue (about 37 KB); then 1001 tracks, and the
   valid queue padded past 64 KiB.

## Expected

- Moves answer `200` with the new order and unchanged `item_count`; a stale
  revision is `412 stale_revision`; malformed moves are `400
  invalid_request`; unknown entry or anchor is `409 playlist_entry_missing`;
  refused moves leave order and revision unchanged.
- The 5000-entry create and the full reorder succeed and return exactly the
  order sent; every over-bound request is `400 invalid_request` and leaves
  the revision unchanged.
- The 1000-track queue is stored (`current_index` 999); the over-bound
  writes are `400 invalid_request` and the stored queue is unchanged.
