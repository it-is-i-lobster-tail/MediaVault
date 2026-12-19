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
temporary directory (no media worker, no audio configuration, none of the
caller's `MEDIAVAULT_*` settings), creates the first admin with
`mediavault user create --admin --email admin@example.test`, and removes
it all afterwards. It needs Go and Node on the path.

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
