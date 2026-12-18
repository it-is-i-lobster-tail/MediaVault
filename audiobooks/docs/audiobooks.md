# Audiobooks

The audiobook module (`audiobooks`) serves books from a library scan
manifest written by `mediavault-catalog-indexer`. It never reads podcast or music data;
an audiobook is never a podcast, and the two use separate kinds everywhere.

## Scanning

`mediavault-catalog-indexer` walks each library root and groups audio files (MP3, AAC in
MP4/M4A/M4B) into books by folder; the manifest records each track's path,
size, mtime, SHA-256, codec, duration, disc/track number and chapters, and the
book's title, author, narrator and series (from tags, else the folder name).

- **Bad paths and limits.** A name the catalog cannot carry (invalid UTF-8,
  too long) is reported as a file error `invalid_path`, a symlink, FIFO,
  socket or device as `special_file`, and a sub-folder that cannot be listed
  as `unreadable_directory` (skipped; the books known under it stay as they
  were, never removed); the scan goes on. Past the manifest's
  bounds (50,000 entries, 32 MiB) the remaining files are counted in the
  manifest's `overflow` and the scan still publishes; the import then removes
  nothing the manifest omits, and `GET /v1/admin/scans` shows
  `overflow_files` and `file_error_codes`.
- **Covers.** A book's cover is the embedded picture (attached picture
  stream) of its first track that has one, else a folder image named
  `cover`, `folder` or `front` (`.jpg`, `.jpeg`, `.png`, in that order of
  preference) in the book's folder, else in its first track's folder. The manifest lists each cover once
  in `artwork` (hash = SHA-256 of the picture bytes for a folder image) and
  names it in the book's `artwork`. Probe results, including whether a track
  has a picture, are reused from the previous manifest for unchanged files.

## Import

An import replaces the library's books from the manifest (removals of more
than the configured share need operator approval). Covers are re-verified
(the track or image file must still match the manifest's digest, size and
mtime), the picture is extracted and resized by the confined ffmpeg into JPEG
renditions (1200, 600, 300 and 96 px), and the book records the hash. A cover
that fails verification or decoding (a corrupt or hostile image) only leaves
the book without one; it never fails the import.

## Books and tracks

`Book` carries `artwork_hash` (nullable), `duration_ms` (sum of the available
tracks) and `track_count` (number of available tracks). `GET /v1/books/{id}`
lists `tracks`: the available tracks first, in play order (disc, track
number, path), each with

- `index`: 0-based play position among the available tracks,
- `start_ms`: offset of the track in the book (sum of the earlier available
  tracks' durations),
- `duration_ms`, `codec`, `media_revision` (SHA-256 of the bytes) and
  `chapters` (times relative to the track; add `start_ms` for a book-wide
  timeline),

then unavailable tracks (no `index`/`start_ms`). A multi-file book plays as
the sequence of its available tracks; resume uses the saved `track_id` and
`position_ms` within that track.

## Progress and bookmarks

`PUT /v1/me/progress/{book}` takes `If-None-Match: *` (create) or
`If-Match: "<revision>"` and an optional `Idempotency-Key`; a stale
revision is `412 stale_revision`, a changed track is
`409 media_revision_changed`. Bookmarks (`POST /v1/me/bookmarks`,
`DELETE /v1/me/bookmarks/{id}`) take an `Idempotency-Key` too.

## Change feed

`GET /v1/sync` carries, per granted library:

| kind | id | object |
|---|---|---|
| `book` | book id | `{kind: "book", book: Book}` with `tracks` (available tracks in play order, with `index` and `start_ms`) |
| `book_progress` | book id | `{kind: "book_progress", book_progress: {book_id, track_id, position_ms, media_revision, completed, revision, updated_at}}` |
| `book_bookmark` | bookmark id | `{kind: "book_bookmark", book_bookmark: BookBookmark}` |

`book_progress` and `book_bookmark` are the caller's own state; another
account never sees them. An import logs every book whose metadata, cover,
availability or tracks changed (a re-import of an unchanged library logs
nothing). A book that is removed (unavailable after an approved removal) is a
`delete` with reason `deleted`; a deleted bookmark too. Losing a library's
grant pages its books and the caller's progress and bookmarks out as deletes
with `access_revoked`; a re-grant pages them in again with `access_granted`.
The cursor semantics are the music feed's (see [music.md](../../music/docs/music.md#change-feed)):
log entries are kept 180 days and an older cursor is `410 cursor_expired`.
`kinds=` filters the feed; a cursor is only valid with the same filter.

## Search and home

`GET /v1/search?scope=audiobooks` (kind `book`) searches the in-memory
index `audiobooks` ([search.md](../../shared/audiocore/docs/search.md)):
one document per available book, scoped by its library, with the fields
title (weight 1.0), author (0.8), series (0.7) and narrator (0.5). The
hits are searched under the caller's granted libraries, loaded from the
database under the same grants (a hit the database no longer shows is
dropped) and carry the index's scores. The import is the only writer of
books (they are never deleted, only made unavailable); it records a search
change for every book whose print changed, in its own transaction, and the
host's feeder applies it, so an import shows in search without a restart
and a start rebuilds the index from `books`. That is the change-feed rule
every product keeps: a write that changes searchable text records a change
in the same transaction ([search.md](../../shared/audiocore/docs/search.md)).
Search runs no SQL, so it is the same on SQLite and PostgreSQL.

`GET /v1/books?q=` uses the same index for its ids: the best 1000 matches
(`search.MaxLimit`, the most one query returns) among the granted
libraries, or the `library` asked for, are paged by id like the unfiltered
list, re-checked in the database (granted and available). The index
cannot be paged, so more matches than that are not reachable through this
filter; the contract says so. Until the index's first build a request
with `q` is `503 preparing` (read from `App.SearchStatus`).

`GET /v1/me/home` lists unfinished books in `continue_listening` (with
`track_id` and `position_ms`), finished ones in `recently_played` and the
newest books in `recently_added`.

## Schema (audiobook migrations 3 and 4)

- `books.artwork` (hash or empty), `books.added_ns` (first import time).
- `book_changes(seq, library_id, account_id, kind, item_id, at_ns)` and
  `book_changes_feed(pruned_through)`: the change log, one row per changed
  key (`account_id` empty for catalog rows), served by `core.ChangeLog`.
- `book_scans(library_id, overflow, error_codes)`: the accepted manifest's
  overflow count and file report codes for the scan status.
