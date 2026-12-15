# 04 Podcast end to end from a local publisher

**Purpose.** The online podcast path works as one system: feedhost (a strict
ML-DSA/mTLS publisher on the stack network) serves a feed, the collector
fetches it with its collector certificate under an API-issued audio
reservation, the podcast indexer inspects the batch, the API imports it, and
a listener follows, queues, tracks state and plays episodes. Feed changes on
the next run (new episode, replaced enclosure, removed item) behave as
documented in `docs/podcast-ingest.md`.

**Phase.** Parallel (collector runs serialized by `PodcastMu`).
**Test.** `e2e/s04_podcast_test.go`. Source `systest-show` (online, library
`podcasts`, `e2e/config/overlay.json`). Runtime about 2 minutes: each run
waits for the API's 1-minute import tick.

## Steps

1. Create a listener with the `podcasts` grant and one with `books-main` only.
2. Wait for the API's audio reservation for `systest-show` (requests volume).
3. Publish a feed with episodes 1–3 (run-unique GUIDs, distinct MP3s) and run
   collector + indexer with a strict origin pinned to feedhost's address.
4. Wait for the import; list shows and episodes; fetch episode 3 with a
   range; try episode 1 (not fetched) and everything as the outsider.
5. Follow (twice), read the show, the inbox and `previously_published`.
6. PATCH read / pin / completed; check the played inbox.
7. Queue: create with `If-None-Match: *`, conflicting create, update, stale
   update, read back; `next_playable_id`.
8. Save progress on episode 2 against its edition.
9. Wait for a fresh reservation; publish feed v2: episode 4 new, episode 2's
   enclosure replaced, episode 3 removed; collect again.
10. Inbox; episode 2's editions; approve the new edition (listener refused,
    unknown edition refused); audio and progress with the old edition.
11. Episode 3 after removal; `/admin/podcast-runs`, `/admin/podcast-sources`.
12. Unfollow.

## Expected

- Every publisher request is on the strict listener with client identity
  `urn:neptone:collector:systest`, no cookie/authorization/referer; the run
  report records TLS 1.3 / X25519MLKEM768, no URLs or paths.
- At most two audio objects per source per sweep, newest first: run 1 fetches
  the feed, ep3, ep2; run 2 the feed, ep4, ep2b.
- Episodes 2 and 3 become `available` (3 s, edition id, RFC 3339 date, notes
  without URLs); episode 1 is `pending` with `retry_after_collection` and its
  audio is `409 episode_audio_unavailable`. A range request returns 206 with
  `X-Neptone-Edition`. The outsider gets 404 everywhere and no show.
- Following is idempotent; `catch_up` holds the available earlier episodes;
  the `new` inbox is empty until episode 4 arrives, which is not
  `previously_published`.
- State flags read back; completed episodes appear in `played`.
- Queue preconditions give 412 `stale_revision`; `next_playable_id` skips the
  pending episode; `queued` is set.
- The replaced enclosure becomes a second, available, non-current edition;
  nothing switches until the operator approves (listener: 403
  `operator_required`; unknown edition: 404). After approval the old edition
  is `409 edition_confirmation_required` on audio, saved progress is
  unchanged, moving progress needs `accept_edition_change`.
- The removed feed item keeps its accepted audio.
- A committed run is listed; source status is redacted (no feed URL), online,
  generation ≥ 2. Unfollow keeps pins and progress.
