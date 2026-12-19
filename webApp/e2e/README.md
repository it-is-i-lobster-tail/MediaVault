# Browser tests

Playwright tests of the web app against a real server, in Chromium.
`@playwright/test` is a pinned development dependency of `webApp/client`
(nothing of it is in the build or the server image), so the suite runs
from there:

```sh
npm --prefix webApp/client ci
npm --prefix webApp/client run e2e
```

`global-setup.ts` builds `mediavault` and the web app from this checkout,
starts the fake SMTP relay of the passkey deployment test
(`video/deploy/test/passkey`, `mail` mode: it writes each emailed code to
a file), starts the server on a free port of 127.0.0.1 with SQLite in a
temporary directory (none of the caller's `MEDIAVAULT_*` settings),
creates the first admin with `mediavault user create --admin --email
admin@example.test`, and removes it all afterwards. It needs Go, Node, `ffmpeg`, `ffprobe` and, for Postgres,
`psql` on the path.

Media (`media.ts`): a small library generated with ffmpeg's lavfi sources
at set-up (synthetic pictures and tones, fixture titles only, about 20 s):
a film with a text subtitle and an episode of a series (two video
libraries, scanned by the real media worker), and an audiobook library of
103 books (one long, one in two short parts, the rest one second each, so
the list has a second page), indexed by `mediavault-catalog-indexer` and
imported as the server starts. The worker's scratch is in the run's
directory, not a tmpfs (`MEDIAVAULT_MEDIA_SCRATCH_ON_DISK=allow`, its
test override). Set-up signs the admin in through the API, makes one
non-admin user per media spec file (`viewer-<file>@example.test`, see
`VIEWERS` in `lib.ts`; an address gets 10 sign-in codes an hour), creates
and scans the libraries and waits until both searches answer. An admin
sees no library it was not given, so the admin and every viewer are
granted each fixture library through the products' admin routes: the
audiobooks by `PUT /v1/admin/accounts/{id}/grants`, the two video
libraries by id with `PUT /api/v1/admin/users/{id}/libraries` (the video
service reads its own per-user library access until it moves to core's
shares). Each media spec signs in once and its tests share
that page; the server starts at most 10 sign-ins per 30 s from one
address, and `signInByEmail` waits out a 429 as long as Retry-After says.

Postgres: with `MV_E2E_POSTGRES_URL` set to a `postgres://` URL of a
server the suite may create databases on, the server runs on a database
of its own (`mv_e2e_<random>`), dropped when the run ends.

Browser: with `MV_E2E_CHROMIUM` naming a Chromium binary, that one is
used, headless, with `--no-sandbox`; otherwise Playwright's own, which
`npx playwright install chromium` (from `webApp/client`) downloads for the
pinned version. Tracing, screenshots and videos are off. Everything a run
makes, Playwright's results included, is in one temporary directory
(`MV_E2E_DIR`), removed at the end and on SIGINT or SIGTERM.

Tests run one at a time against the one server. Helpers live in `lib.ts`
(`test` with the server's base URL, `signInByEmail`, which waits out the
server's per-address limit on email sign-ins, as its `Retry-After` says:
a full run waits about two minutes in all).

In CI the suite is the `web-e2e` job (`.github/workflows/web-e2e.yml`),
on every pull request and every push to main, with no path filter, since
any server change can break the web app. It installs Playwright's
Chromium for the pinned version and uploads nothing: the job's log
(the list reporter's test names and errors) is the whole record.
