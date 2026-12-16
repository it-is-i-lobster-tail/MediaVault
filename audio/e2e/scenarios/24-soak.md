# 24 Soak

**Purpose.** Under sustained mixed load from all three media kinds, with a
library rescan and a podcast collector run in the middle, the API returns
no 5xx, does not panic, and does not leak descriptors, threads, encoder
processes or memory.

**Phase.** Serial. **Test.** `e2e/s24_soak_test.go`. Length `E2E_SOAK`
(default 60 s; 10 min with `E2E_FULL=1`).

## Steps

1. One account (music-main, books-main, podcasts, lab-long, mixed) with
   seven devices, one per client role: music browse/search/ranged reads;
   playlist create/add (If-Match + Idempotency-Key)/delete; audiobook
   progress (If-Match/If-None-Match) and ranged reads; podcast shows,
   episode audio, episode state, queue; live transcodes at random `?t=`;
   home/continue/sync/me; genres/artists/mixed books/libraries. Each client
   sleeps 0.7–1 s between iterations (under the 600/min device limit).
2. Every ~10 s sample the API container's memory (`docker stats`), open
   descriptors and OS threads (`/proc/1` from a sidecar in its PID
   namespace) and ffmpeg processes (`docker top`).
3. At one third: run the indexer and a strict collector + indexer run for
   the baseline show.
4. Stop the clients; read `/v1/admin/metrics` and status; wait for ffmpeg
   to finish; take a final sample.

## Expected

- No transport error, 5xx or 429 seen by any client (`412` races between
  soak devices and `429 transcode_limit` are documented back-pressure and
  not counted); the server's per-route `5xx` counts do not move;
  `handler_panics` does not move.
- The collector run exits 0.
- No ffmpeg process remains; descriptors grow by at most 16 and threads
  by at most 8 between the first and final sample; memory stays under the
  bound (512 MiB, `E2E_SOAK_MEM_MB`); `active_streams` is 0.
- Goroutines are not exported by the API, so OS threads and descriptors
  stand in for them (gap).
