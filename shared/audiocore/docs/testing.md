# Testing

```sh
make test          # go test the audio packages
make race          # the same with -race
make fuzz-smoke    # every Fuzz* target briefly
make -C video test # video and core
```

Every suite runs on both databases. With `MEDIAVAULT_TEST_POSTGRES_URL` set
(a `postgres://` URL to a PostgreSQL 18 the tests may create schemas in)
each fixture gets a fresh schema there; unset, it is a SQLite file. Both
runs must pass before a merge; CI runs the audio packages on each.

Tests that need ffmpeg or ffprobe skip without them;
`MEDIAVAULT_TEST_REQUIRE_FFMPEG=1` turns those skips into failures.

- **Module tests** (`music/`, `audiobooks/`, `podcasts/`,
  `shared/downloads/`, `shared/audiocore/`) run against a fresh database from
  `core/db` through `shared/audiocore/audiocoretest`, which also signs callers in: a
  user, a device and a session row, and an access token the fixture's
  token check accepts.
- **Contract tests** (`shared/audioserver/contracttest`) drive every operation of
  `shared/audiocore/api/audio.yaml` through success and error paths against the real
  handler and validate each request and response against the spec; a route
  without an operation, or an operation without a route, fails.
- **The one-server test** (`core/cmd/mediavault`) signs in through the
  account directory and calls both products with the one token.

There is no system test over a deployed stack at the moment: the old one
drove the standalone audio server and went with it. A new one comes with
the Compose and Helm deployment.
