# 27 Self-lockout guard and console audit sessions

**Purpose.** No operator, and not the admin console, can lock itself out
or remove the last operator who can recover the server; audit rows written
through the console carry its browser-session tag (`docs/console.md`,
"Self-lockout"; `api/neptone.yaml` `updateAccount`, `revokeDevice`,
`AuditEntry.console_session`).

**Phase.** Serial (it signs in console sessions; scenario 21 signs every
session out). **Test.** `e2e/s27_admin_guards_test.go`.

## Steps

1. The operator revokes its own device and disables its own account.
2. Sign in to the console; through it, disable the console's account and
   revoke the console's device.
3. If no other active, non-console operator device of an enabled account
   exists: through the console, revoke the operator's device and disable the
   operator's account.
4. Bind a second operator device manually (`POST /v1/admin/devices`), revoke
   it and disable its account through the console; revoke the operator's
   device through the console again.
5. Create an account through the console, grant it through the API, rename
   it through the console; read its audit rows. Search the audit log by the
   console session tag. Sign in a second console session and create another
   account; sign out (ends every session); disable both accounts.

## Expected

- Step 1 and 2: `409 self_lockout`; the relay answers step 2 itself (a
  console problem body, never relayed); the operator and console keep
  working.
- Step 3: `409 last_operator` for both (the console identity does not count
  as an operator who can recover the server).
- Step 4: the second operator's device and account are removed (`200`); then
  the operator is the last again (`409 last_operator`).
- The console-written rows have `actor` = the console's account and a
  16-hex `console_session`, the same for both console writes of one session;
  the API-written row has the operator as actor and an empty
  `console_session`; no refused revocation is audited as `revoke`.
- `q=<tag>` returns only rows of that session, including the
  `account-created` row; the second session's tag differs.
