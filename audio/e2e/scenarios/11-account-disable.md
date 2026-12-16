# 11 Account disable and enable

**Purpose.** Disabling an account stops all its devices at once and blocks
enrollment for it; enabling restores the same devices and grants.

**Phase.** Parallel. **Test.** `e2e/s11_account_disable_test.go`. Any
fixture set: the streamed track is the `music-main` track with the most
audio.

## Steps

1. Account with two devices and a pending enrollment; an unrelated listener.
2. `PATCH /v1/admin/accounts/{id} {"disabled":true}` while a device streams.
3. Both devices: me, audio, a write, renewal. The unrelated listener streams.
4. Enrollment list, a new enrollment for the account, redeeming the pending
   code (from a fresh source address), audit, account view.
5. `PATCH {"disabled":false}`; both devices again; a new enrollment.

## Expected

- The PATCH returns the account with `disabled: true` and an `audit_id`.
- Every request of both devices is `403 account_disabled` (renewal included);
  the unrelated listener is unaffected.
- The pending enrollment is `cancelled` (audit
  `enrollment-cancelled-account-disabled`), a new one is
  `409 account_disabled`, the old code is `403 enrollment_refused`, the
  audit log has `account-disabled`.
- After enabling, both devices work with their original certificates and
  grants, and enrollment works again.

**Not exercised.** `409 last_operator`: the shared stack has two operator
accounts (bootstrap and console), and disabling either would break the
other scenarios.
