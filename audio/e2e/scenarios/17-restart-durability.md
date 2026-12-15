# 17 Restart durability

**Purpose.** A hard crash (`kill -9`) of the API during writes, transcodes
and downloads leaves consistent state: acknowledged writes survive,
in-flight writes apply at most once, no partial transcode output is served,
interrupted jobs resume, and start-up migrations are idempotent.

**Phase.** Serial (kills and restarts the API). **Test.**
`e2e/s17_restart_durability_test.go`.

## Steps

1. Read the schema version. Stop the API, empty the transcode cache volume
   (documented as safe to lose), start it.
2. A fresh account (music-main, books-main, lab-long) with a phone and a
   tablet: create audiobook progress and an empty playlist; create downloads
   for every album and book at profile 24 and the lab-long album (three
   8-minute FLAC tones generated at stack start) at 96 and 160.
3. Writers: the phone chains progress PUTs with `If-Match` (80 ms apart),
   the tablet adds playlist items with `If-Match` and a fresh
   `Idempotency-Key` each (120 ms apart). Wait until the operator's
   `/v1/admin/transcodes?state=running` shows a long encode, then
   `docker compose kill -s KILL api`. Note the transcode `tmp/` entries.
4. Start the API. Read progress and the playlist; replay the in-flight
   playlist add with its original key and revision.
5. Check `tmp/`; wait for every download to be ready; fetch every file
   (full and resumed range) and compare digests.
6. Stop the API, run `neptone-api init` against the existing database,
   start, restart; read the schema.
7. Kill -9 while idle; start; compare progress; read `handler_panics` and
   the API log.

## Expected

- Progress equals the last acknowledged write or the one in flight.
- The playlist holds the acknowledged adds, plus at most the in-flight one;
  the replay returns `200` (stored and marked `Idempotent-Replayed: true` if
  it had been applied), after which the add exists exactly once.
- Partial outputs left in `tmp/` by the kill are deleted at start;
  interrupted jobs are requeued; every download becomes `ready` with no
  failed or stale file; every file's bytes match its `sha256`.
- `init` refuses an existing database (not just the lock); restarts keep the
  schema version; an idle kill changes nothing; `handler_panics` is 0 and
  the log has no corruption or panic messages.
- After an idle kill and a graceful stop, a new connection from the other
  device reads the same nonzero position and revision and resumes a range.
  A previously revoked device still receives 403 for both identity and audio.
