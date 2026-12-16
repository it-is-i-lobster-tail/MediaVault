# 12 Certificate renewal lifecycle and expiry

**Purpose.** The renewal rules of `docs/enrollment.md`: pending key,
idempotent replay, one renewal at a time, activation on first use, fresh
keys only, serialised concurrency, audit; expired certificates refused at
the handshake and on open connections.

**Phase.** Parallel. **Test.** `e2e/s12_renewal_test.go`.

## Steps

1. Enroll a device; check `renew_after` in `/v1/me`.
2. Renew with a fresh key; verify the chain; the current key still works;
   the device row shows `renewal_pending`.
3. Replay with the same new key; renew with another key.
4. Renew as the operator; renew with a CSR that carries a challenge.
5. Switch to the new key (first use); try the old key.
6. Renew with the current key and with another device's key.
7. Four concurrent renewals with four new keys.
8. On a second device: renew, activate, then renew with the device's
   original key.
9. Audit entries for the device.
10. A certificate minted (systool) under the issuing intermediate that
    expired an hour ago.
11. A certificate minted with 25 s of life, bound with
    `POST /v1/admin/devices`; keep a connection busy past its expiry.

## Expected

- `renew_after` is the midpoint of the certificate's lifetime.
- Renewal is `201`: two ML-DSA certificates, leaf key = the new key, same
  device URI and id, leaf signed by the intermediate, `not_after` matches.
- Replay `200` with the identical chain; another key `409 renewal_pending`.
- `403 listener_required`; `400 invalid_csr`.
- The new key works and shows the new `not_after`; the old key is
  `403 device_denied`; `renewal_pending` clears.
- Current key and a key bound elsewhere: `409 key_not_fresh`.
- Concurrency: exactly one `201`, three `409 renewal_pending`.
- A key the device used before (replaced by an activated renewal) is
  `409 key_not_fresh` (the key history, core migration 7).
- Audit: `certificate-renewed`, `certificate-renewal-replayed`,
  `renewal-activated`, `certificate-renewal-refused` for every refusal.
- The expired certificate fails the TLS handshake with
  `tls: expired certificate`; the short-lived one gets `403 device_expired`
  on the open connection after expiry and a handshake failure on a new one.

**Gap.** Lapse of an unused pending key needs `renewal_grace_hours` (at
least 1 h) to pass and is not run.
