# 06 Grants: per-library isolation and propagation

**Purpose.** A library is the authorization boundary. On a library that
holds two media kinds (mixed: an audiobook root and a music root), an
ungranted account sees nothing of it anywhere, and grant changes reach
clients through `/v1/sync` and cut live access at once.

**Phase.** Parallel. **Test.** `e2e/s06_grants_test.go`. Any fixture set: the
book and the music track are the first of each in `mixed`.

## Steps

1. Account A granted `mixed`, account B granted `books-main`; one device each.
2. A: `/v1/me`, `/v1/libraries`, the first book and music track of `mixed`,
   ranged audio of both.
3. B: book, track, album, representations, audio, progress (GET and PUT),
   favourite, search, listings and a sync snapshot for the mixed items.
4. Operator grants B `books-main` + `mixed`; B syncs from its cursor.
5. A takes a snapshot, starts streaming the track; the operator removes all
   of A's grants mid-stream; A retries ranges, reads the book, syncs.
6. B streams again and syncs; the audit log is searched for the grant changes.

## Expected

- A's `/v1/me` lists `mixed` with media kinds `[audiobook, music]`.
- Every B request for a mixed item is `404 not_found` (indistinguishable from
  absent); search, listings and the snapshot contain none of them.
- After the grant, B's delta has the `library mixed` upsert and the track and
  book upserts, all with reason `access_granted`; B can then read them.
- After the removal, A's ranged requests and book reads are `404`, `/v1/me`
  has no grants, and A's delta has the `library mixed` delete and track and
  book tombstones (no item) with reason `access_revoked`. B is unaffected and
  gets no change for the track or the book.
- With the synthetic corpus the whole file is in socket buffers before the
  cut, so the cut itself is only asserted for large files (`E2E_FULL=1`,
  > 8 MiB); the follow-up range requests are always asserted.
- Each grant change is audited.
