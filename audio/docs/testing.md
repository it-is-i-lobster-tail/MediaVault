# Testing

| Layer | Command | What it covers |
|---|---|---|
| PostgreSQL 18 | `make test-postgres18`, `make test-postgres-app` | [Transport, contracts, transfer, backup and process takeover](storage.md#qualification-and-changes) |
| Unit and package tests | `make test`, `make race` | Go packages; `audio/contracttest` checks handlers against `api/neptone.yaml` |
| Pilots | `make pilots` | Scripted single-process runs per module in Linux |
| Dev-stack smoke | `make e2e-smoke` | Pilots plus `make dev` with its full smoke |
| Console | `make console-test`, `make console-e2e` | Vitest, Go console tests, Playwright against its own stack |
| **System tests** | `make e2e` | Black-box scenarios against the whole running compose stack (this page) |

## System tests

The synthetic CI matrix runs the same scenarios independently against
SQLite and PostgreSQL. Use `make e2e-postgres FIXTURE_SET=synthetic` for
the latter. It starts an ephemeral PostgreSQL 18 primary on a private
Compose network. The API and bootstrap containers receive only the client
identity and CA certificate. The database has no published port.
The tests exercise the production PostgreSQL API container with the same
media, device flows and authorization checks as SQLite. S18 exports a
quarantined SQLite snapshot from the selected engine, recovers offline
on SQLite and switches back to the original backend to verify later
writes and revocations. It does not exercise a native PostgreSQL point-in-time
restore or a database promotion.

Run one suite per project, port set and work directory. If retaining a
PostgreSQL stack for inspection, set `E2E_POSTGRES=1` on subsequent
`make e2e-run` and `make e2e-down` calls. This stack uses disposable
credentials and is only for local testing. Publish the summary and JUnit
results. Keep raw transcripts and ephemeral credentials private.

`e2e/` is a Go test package behind the build tag `neptone_system`, so
`go test ./...` ignores it. The tests run on the host and talk to one
compose stack only through its published loopback ports, real strict mTLS
(ML-DSA-65, X25519MLKEM768, TLS 1.3) and the documented operator commands.

```sh
make e2e                          # images, fresh stack, every scenario, artifacts, tear down (~15 min)
make e2e SCENARIO=02,08           # only some scenarios (still a fresh stack)
make e2e E2E_KEEP=1               # leave the stack up afterwards

make e2e-up                       # fresh stack, left running
make e2e-run SCENARIO=17          # run scenarios against it, as often as you like
make e2e-down                     # remove it

make e2e E2E_FULL=1               # long variants (10-minute soak, large-file stream cuts,
                                  # collector time caps) on the real corpus
make e2e E2E_FULL=1 FIXTURE_SET=synthetic   # long variants on synthetic media
E2E_FIXTURE_CACHE=/path/to/fixtures/cache make e2e FIXTURE_SET=real   # a corpus laid out elsewhere
```

The stack is project `neptone-systest` on `127.0.0.1:48543` (API), `48544`
(enrollment) and `48545` (console), images tagged `systest`. Override with
`E2E_PROJECT`, `E2E_API_PORT`, `E2E_ENROLL_PORT`, `E2E_CONSOLE_PORT`,
`E2E_IMAGE_TAG`. Only `neptone-systest*` containers and volumes are created or
removed. Other knobs: `E2E_SOAK` (soak length, e.g. `5m`), `E2E_SOAK_MEM_MB`
(memory bound, 512), `E2E_PARALLEL` (concurrent scenarios, 8), `E2E_TIMEOUT`
(go test timeout, 60m), `E2E_LONG_SECONDS` (length of the generated long
tones, 480), `E2E_CONTRACT_LAX=1` (do not forbid undocumented response
fields).

### The stack

`e2e/stack.sh up` copies the fixture libraries into `e2e/.work` (copy on
write where possible), builds the two test tools for Linux, and runs
`scripts/dev-stack.sh up` with:

- `deploy/compose/e2e.compose.yaml`: the podcast collector, the podcast
  request and collector-state volumes, `feedhost` (a controllable strict
  ML-DSA publisher plus classical and plain listeners, see
  `e2e/cmd/feedhost`), two idle probe containers, and the lab libraries;
- `e2e/config/overlay.json`, deep-merged into the API and init configs:
  lab libraries, online podcast sources (`systest-base`, `systest-show`,
  `systest-h1..h8`), enrollment code TTL 60 s and 60 redemptions per minute
  per source;
- `e2e/config/indexer.json`: the indexer with the lab libraries.

Lab libraries, so that only the scenarios that own them change media:
`lab-music` (S15), `lab-hostile` (S16; S28 adds and removes a book cover),
`lab-dl` (S09) and `lab-long` (three 8-minute FLAC tones and an 85 MB WAV
generated at start: S17, S22, S24; S29 adds generated tracks and removes
them again through offline approvals).
Podcasts run online-only (the API refuses to mix modes): `stack.sh` seeds
the "System Test Base Show" through feedhost, the strict collector and the
podcast indexer.

### Harness

`e2e/harness`:

- **Clients.** Device clients enroll through the real enrollment listener
  (pinned trust from the QR payload, ML-DSA-65 CSR), operator clients load
  the prep-issued operator bundle, console clients do HTTPS + session cookie
  + CSRF + Origin like a browser.
- **Contract.** Every request and response is validated against
  `api/neptone.yaml` (kin-openapi; schemas made strict: no undocumented
  members), plus the common headers, problem codes listed in
  `x-neptone-error-codes`, and `request_id` = `X-Request-ID`. A violation
  fails the scenario. `e2e/artifacts/contract-coverage.txt` lists which
  operations and statuses the run exercised.
- **Stack control.** Compose restart/stop/kill/start, indexer runs, files
  in the lab libraries, `ffmpeg` in the toolbox image, shell snippets on
  named volumes, `systool` (mint certificates with any validity, rotate
  server or issuing material, scripted enrollment/console steps from a
  fresh source address), the collector and feedhost routes (delays,
  chunking, padding, redirects, status codes).
- **Output.** Each scenario writes `e2e/artifacts/SNN/transcript.log` (every
  call with status, time and request id) and its own artifacts.

### Scenarios

Each scenario is a card in `e2e/scenarios/NN-name.md` (purpose, steps,
expected results) and a test `e2e/sNN_name_test.go`. `TestSystem` runs the
independent scenarios in parallel, then the disruptive ones (15, 17, 18,
19, 22, 24, 27, 28, 29) one at a time, then 23 (it reads the whole run's
logs). Scenarios find their books, albums, tracks, shows and episodes in
the catalog, so they run on either fixture set; only checks of exact
synthetic contents (and the lab libraries, which are always seeded from the
synthetic set) depend on names.

| # | Scenario | Phase |
|---|---|---|
| 01 | Fresh install bootstrap to a working device | parallel |
| 02 | Music end to end | parallel |
| 03 | Audiobooks end to end | parallel |
| 04 | Podcasts end to end from a local feed | parallel |
| 05 | Media kinds stay distinct | parallel |
| 06 | Grants: per-library isolation and propagation | parallel |
| 07 | Offline sync replay | parallel |
| 08 | Transcoding and representations | parallel |
| 09 | Downloads lifecycle | parallel |
| 10 | Device revocation | parallel |
| 11 | Account disable and enable | parallel |
| 12 | Certificate renewal lifecycle and expiry | parallel |
| 13 | Handshake refusal matrix | parallel |
| 14 | Enrollment abuse | parallel |
| 15 | Library changes keep identities | serial |
| 16 | Scanner hostile inputs | parallel |
| 17 | Restart durability (kill -9) | serial |
| 18 | Backup and restore round trip | serial |
| 19 | TLS material rotation | serial |
| 20 | Collector isolation and public-feed safety | parallel |
| 21 | Admin console | parallel |
| 22 | Limits and back-pressure | serial |
| 23 | Observability | last |
| 24 | Soak | serial |
| 25 | Multi-track books and atomic downloads | parallel |
| 26 | Playlist moves and per-route body limits | parallel |
| 27 | Self-lockout guard and console audit sessions | serial |
| 28 | Book, show and episode artwork behind grants | serial |
| 29 | Channel caps, corrupt sources and cumulative removal approval | serial |

The console's Playwright suite is not duplicated: it runs as its own step
(`make console-e2e`, the `console` CI job, and after the nightly full run).

### Known failures

When a scenario finds a backend defect, the check stays in the test wrapped
in `h.KnownFailure(id, note, check)`: the note names the file and line and
what is wrong. The scenario passes while the defect reproduces and is
reported as `known-failure`; once the backend is fixed the check passes,
and `KnownFailure` then fails the scenario so the marker gets removed.
`e2e/artifacts/known-failures.tsv` lists them per run.

The contract checker tolerates no deviation: every exchange is validated
against `api/neptone.yaml` as it is.
`h.NotImplemented(reason)` marks a scenario part that cannot run in this
environment (reported as `not-implemented`).

### Results

`e2e/artifacts/`: `go-test.json` (raw `go test -json`), `junit.xml` (one
test case per scenario; known failures as skipped with the defect notes),
`summary.md` (the table CI puts in the job summary), per-scenario
transcripts and artifacts, `stack/` (API, console and feedhost logs and
container state), `known-failures.tsv`, `contract-coverage.txt`.

### CI

- `system` (every push and pull request): `make e2e FIXTURE_SET=synthetic`,
  uploads `e2e/artifacts`.
- `system-full` (nightly and manual): `make e2e E2E_FULL=1` on the real
  corpus, then the console Playwright suite.

### Writing a scenario

1. Write the card first: `e2e/scenarios/NN-name.md`.
2. `e2e/sNN_name_test.go`: `func init() { register(NN, "name", parallel, fn) }`.
   Use `h.Listener`/`h.CreateAccount` + `h.Enroll` for fresh identities
   (`harness.Unique` names), never shared accounts; hold `h.ScanMu` for
   indexer runs and `h.PodcastMu` for collector runs; only touch media in a
   lab library you own. Anything that restarts or saturates the API is
   `serial`.
3. `make e2e-up`, then iterate with `make e2e-run SCENARIO=NN`.
