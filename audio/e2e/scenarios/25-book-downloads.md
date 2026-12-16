# 25 Multi-track books and atomic downloads

**Purpose.** A multi-track audiobook is offered and downloaded track by
track, and `POST /v1/me/downloads` is all or nothing
(`docs/transcoding.md`, "Downloads"; `api/neptone.yaml`
`listBookRepresentations`, `createDownloads`).

**Phase.** Parallel. **Test.** `e2e/s25_book_downloads_test.go`. Items are
discovered from the catalog (the book with the most tracks, the first
music-main album), so it runs on either fixture set.

## Steps

1. Account granted `music-main` and `books-main`; pick an available book
   with two or more tracks and an album.
2. `GET /v1/books/{id}/representations`.
3. Request the book and the album at `24` together with an unknown album
   id; then the book together with the book's id as an album. List the
   device's downloads.
4. Request book, album, book (with an `Idempotency-Key`); wait for the book
   download and fetch every file.
5. Delete both downloads.

## Expected

- Representations list every track of the book in play order, each with
  `original` (ready, `sha256` = the track's `media_revision`) and `24`;
  `totals` has one entry per offered profile whose `total_tracks` counts the
  tracks offering it, and `original` is ready on every track.
- Both mixed requests are `404 not_found` and create nothing: the device's
  download list is unchanged and holds no `24` download of the book or album.
- The valid request answers three downloads where the repeated book is the
  same download; the book download has one `book_track` file per track, in
  play order (ordinals 0..n-1), becomes `ready`, and every file's bytes match
  its `sha256` and `bytes`; the download's `bytes` is their sum.
