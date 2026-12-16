# 05 Media kinds stay distinct

**Purpose.** Audiobooks, podcasts and music share libraries (the
authorization boundary) but never share routes, ids or kinds: listings,
search, the home screen and sync keep them apart, and an id of one kind is
unknown to every other kind's routes.

**Phase.** Parallel. **Test.** `e2e/s05_kinds_test.go`. Any fixture set: the
book, album, track, show and episode are discovered from the catalog (the
first book, album and track of the `mixed` library, the first show with
episodes). On the synthetic set it also checks the exact contents of
`mixed` ("Mixed Book" in the audiobook root, "Mixed Single" in the music
root).

## Steps

1. Account granted `mixed`, `music-main`, `books-main`, `podcasts`.
2. `GET /v1/me`: the grant of `mixed`.
3. `/v1/books?library=mixed`, `/v1/albums?library=mixed`,
   `/v1/music/tracks?library=mixed`, all books, all albums, shows and their
   episodes.
4. `/v1/search` for the album title (`kinds=album,music_track`), the book
   title (no filter, `kinds=book`, `kinds=show,episode`), the show title
   (`kinds=show`) and the episode title (`kinds=episode`).
5. Save progress on the book and on the episode; `GET /v1/me/home`.
6. Full `/v1/sync` snapshot; snapshots with `kinds=music_track,album`,
   `kinds=book`, `kinds=show` and `kinds=episode`; reuse a cursor with other
   kinds and with the same kinds.
7. Use each id with every other kind's routes: book id on album, artist,
   music track, show and episode routes; book track id on music and episode
   audio and representations; album and music track ids on book, book track
   audio, show, episode and progress routes; episode id on book and music
   routes; progress and bookmark writes with music ids; downloads with a
   mismatched kind; a `music_track` favourite with a book id.

## Expected

- `mixed` is granted with media kinds `[audiobook, music]`.
- Each listing returns only its own kind; no book among albums and no music
  among books.
- Every search result's `kind` matches its member object; a `kinds` filter
  returns only those kinds; the album, book, show and episode are each found
  under their own kind.
- `continue_listening` holds the book (with its track) and the episode
  (with its edition) at 500 ms; every home item carries its member object.
- Every sync change's item has the change's kind; the `mixed` library
  change lists `[audiobook, music]`; the snapshot holds the album, track,
  artist, book, show, episode, `book_progress` and `episode_progress`;
  filtered snapshots contain only (and some of) the requested kinds; a
  cursor from another `kinds` set is `410 cursor_expired`, the same set
  `200`.
- Every cross-kind use of an id is `404 not_found`.

