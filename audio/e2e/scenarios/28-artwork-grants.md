# 28 Book, show and episode artwork behind grants

**Purpose.** Audiobooks carry artwork (embedded picture or a folder image),
and `GET /v1/artwork/{hash}` serves it only to accounts that can see an item
using it (`docs/audiobooks.md`, "Covers"; `api/neptone.yaml` `getArtwork`).

**Phase.** Serial (rescans `lab-hostile`, scenario 16's library, and puts it
back). **Test.** `e2e/s28_artwork_grants_test.go`. The lab libraries are
seeded from the synthetic set whatever `FIXTURE_SET` is.

## Steps

1. Account A granted `lab-hostile` and `podcasts`; account B granted only
   `books-main`. Find the seeded lab book (no cover).
2. Write `Lab Author/Lab Book/cover.jpg` (a generated JPEG), scan, restart the
   API so it imports at once.
3. A fetches the cover at sizes 96, 300 and 1200 and revalidates each; B
   fetches it and an unknown hash.
4. For every show and episode with an `artwork_hash`, the same checks (B has
   no `podcasts` grant).
5. Remove the cover, scan, import; A fetches the old hash.

## Expected

- After step 2 the book's `artwork_hash` is the SHA-256 of `cover.jpg`, in
  the detail and in the list.
- A gets `200 image/jpeg` renditions with `ETag` `"<hash>-<size>"` and an
  immutable `Cache-Control`, and `304` on `If-None-Match`; B gets `404
  not_found`, exactly as for an unknown hash.
- After step 5 `artwork_hash` is null and the old hash is `404` for A too.

Shows and episodes only have covers from a public-mode collector, which the
e2e stack (strict collector, private feed host) cannot run; when none has a
cover, step 4 is logged as not exercised.
