# 03 Audiobook end to end

**Purpose.** Books, chapters, streaming, progress synchronised across two
devices of one account with revision conflicts, continue listening and
bookmarks behave as the contract says.

**Phase.** Parallel. **Test.** `e2e/s03_audiobook_test.go`.

## Steps

1. Create an account granted `books-main`; enroll devices A and B.
2. List books, search `q=chap`, read "Chaptered Book" (one M4B track, two
   chapters) and "Two Part Book" (two tracks).
3. Stream the chaptered track with the range checks of scenario 02.
4. Progress on the book: read before any write; write without precondition
   and with both; create on A (`If-None-Match: *`) and create again; read on
   B; B writes with A's revision; A writes with the old revision; A re-reads
   and writes with the current one; B reads; wrong `media_revision`;
   position past the track; unknown body field.
5. `GET /v1/me/continue`.
6. Bookmarks: A creates, B lists, blank label, wrong media revision, another
   account lists/deletes/reads progress, B deletes, A deletes again.
7. `GET /v1/books/{id}/representations`.

## Expected

- Only `books-main` books; the chaptered track is `aac` with chapters
  0–3000 and 3000–6000 ms, in order and inside the track.
- Streaming bytes match `media_revision`.
- Progress: `404` before the first write, `428` with no precondition, `400`
  with both; create `200` with `ETag` = revision; second create `412`; B
  sees A's position; A's stale write is `412 stale_revision`; after
  re-reading, A's write succeeds and B sees it; wrong revision `409
  media_revision_changed`; out-of-range position and unknown fields `400`.
- Continue listening lists the book at 3500 ms, available, in chapter 2.
- Bookmarks are shared by the account's devices and private to it (empty
  list, `404` for the other account); blank label `400`; wrong revision
  `409`; second delete `404`.
- Representations start with a ready `original` whose `sha256` is the media
  revision, offer only the spoken ladder (`64`, `32`, `24`) and one total
  per profile.
