# 01 Fresh install bootstrap to a working device

**Purpose.** A freshly initialised stack is usable end to end the way an
operator sets it up: the bootstrap operator works, accounts start without
grants, an enrollment code becomes a device that can call `/v1/me`.

**Phase.** Parallel. **Test.** `e2e/s01_bootstrap_test.go`.

## Steps

1. As the bootstrap operator (`urn:neptone:operator:operator`): `GET /v1/me`,
   `GET /v1/admin/accounts`.
2. Run `neptone-api init` again against the live state volume.
3. Create a listener account without an id (server-generated) and one with a
   chosen id; create the chosen id again.
4. Read the new account, grant `books-main` and `podcasts`, read it again.
5. Create an enrollment; parse the QR payload text strictly
   (`audio/enroll.ParseQR`) and field by field; list enrollments.
6. Redeem with a fresh ML-DSA-65 key through the enrollment listener with
   pinned trust (iOS steps 1–5 of `docs/enrollment.md`); redeem again with
   the same key and code.
7. `GET /v1/me` with the new credential; try an admin route with it.
8. As the operator: list the account's devices and read the audit log.

## Expected

- The operator's `/v1/me` says role `operator`, account `operator`; the
  bootstrap account has no library grant.
- The second `init` fails and the service is unaffected.
- Generated account ids are 32 hex; accounts are role `listener`; a
  duplicate id is `409 account_exists`; no grants until granted.
- The QR payload is exactly
  `neptone://enroll?v=1&n=localhost&e=localhost:48544&a=localhost:48543&ca=<base64url SHA-256 of the server root DER>&c=<34 chars>&x=<expires_at>`,
  matches the `qr` object, lives within the configured TTL, and the code is
  never listed again (`state: pending`, then `redeemed`).
- Redeem is `201`; the replay is `200` with the identical chain.
- `/v1/me`: role `listener`, the device's URI and id, source `enrollment`,
  grants `books-main:[audiobook]` and `podcasts:[podcast]` only, limits
  600/min, 4 streams, 16 KiB bodies, no `offline_policy` (downloads stay
  playable offline), renewal available, `certificate.not_after` equal to the redeem response.
- The listener gets `403 operator_required` on admin routes.
- The device is listed (`source: enrollment`, active) and the audit log has
  `account-created`, `enrollment-created` and `enrollment-redeemed`.
