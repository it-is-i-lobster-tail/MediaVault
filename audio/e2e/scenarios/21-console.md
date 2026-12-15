# 21 Admin console

**Purpose.** The console works end to end as an operator's browser uses
it, acts on the API as `console`, and refuses cross-site, CSRF, Origin,
Host and allow-list violations. (The Playwright browser suite is a separate
step, `make console-e2e`.)

**Phase.** Parallel. **Test.** `e2e/s21_console_test.go`. Sign-out ends
every console session, so no other parallel scenario may rely on a console
session; failed sign-ins run from a fresh source address.

## Steps

1. Signed out: `GET /` (headers), `/auth/session`, `/api/me`.
2. Sign in with the bootstrap secret; cookie attributes; `/auth/session`;
   `/api/me`.
3. Create an account and set its grants through `/api/admin/...`.
4. Create an enrollment through the console; render its QR with
   `/console/qr`; compare with `webApp/server.EncodeQR` of the payload
   text; render a non-enrollment text; redeem the payload from the host.
5. List and revoke the device through the console.
6. Audit search through the console.
7. Unsafe requests with missing/wrong CSRF token, cross-site/same-site/none
   Fetch Metadata, missing/foreign/other-port/http Origin; safe requests
   with cross-site metadata or a foreign Origin.
8. Raw requests with a foreign Host and an absolute-form target;
   `POST /api/admin/devices`; odd paths; an unknown query parameter; a body
   on a body-less route.
9. From a fresh source: 5 wrong secrets, a 6th, then the right secret; a
   second browser session from the host.
10. Console logs searched for the secret; sign-out.

## Expected

- CSP (`default-src 'none'`, trusted types), HSTS, nosniff, DENY,
  no-referrer, no-store, COOP on every response; signed out is
  `401 signed_out`.
- Cookie `__Host-neptone-console` with `Path=/; Secure; HttpOnly;
  SameSite=Strict` and no Domain; the console's upstream identity is the
  operator account `console`.
- The QR encodes exactly the payload text (same version, size, path);
  non-enrollment text is `400`; the redeemed device works and is refused
  after the console revokes it.
- Audit actor `console` for `account-created`, `replace-grants`, `revoke`.
- Every guard violation is `403` with `csrf_refused`, `cross_site_refused`
  or `origin_refused`, and changes nothing; a foreign Host is `421`, an
  absolute target `400`, manual device binding `405`, odd paths `404`,
  bad queries and bodies `4xx`.
- Five failures give `401 signin_failed`; then `429 signin_locked`, even
  with the right secret, for that source only.
- The secret is not in the console log; sign-out (`204`) ends both
  sessions.
