# 19 TLS material rotation without dropping service

**Purpose.** The issuing intermediate and the server certificate can be
replaced on the running API (docs/enrollment.md "TLS directory" and the
rotation procedure) without a restart and without failed requests; a bad
bundle is rejected and the old one stays in force.

**Phase.** Serial (changes the API's TLS directory). **Test.**
`e2e/s19_tls_rotation_test.go`.

## Steps

1. A fresh account (lab-long) with two devices; record `/v1/admin/status`,
   the device chain's intermediate and the server leaf serial.
2. The second device calls `/v1/me` every 200 ms for the whole scenario (one
   retry allowed after a transport error, as a client would).
3. Open a keep-alive connection from the first device.
4. Write only a new `issuing-key.pem` (`systool rotate-issuing -part key`):
   a mismatched pair. Wait for `tls_bundle_reload_rejected` to move; check
   status, the log, and that an enrollment still uses the old intermediate.
5. Write the matching `issuing-ca.pem` (`-part cert`). Wait for
   `issuing_ca_expiry_unix` to change; reuse the keep-alive connection;
   enroll a new device; renew the first device; call with old, mid and new
   leaves.
6. Replace the server key and certificate (`systool rotate-server`). Wait
   until handshakes present the new serial; read the log and status; call
   with every device; enroll once more.

## Expected

- The poller sees no failed call (0 failures over ~120 calls).
- The mismatched pair is rejected (`tls_bundle_rejected`, reason
  `issuer_invalid`), status keeps the old issuer expiry, enrollment keeps
  using the old intermediate.
- The matching pair takes effect within the 10-second poll
  (`tls_bundle_rotated connections_closed=false`); the keep-alive
  connection is reused; new enrollments and renewals chain to the new
  intermediate, their notAfter is capped by it; leaves from the old
  intermediate keep working.
- The server rotation takes effect within one poll
  (`tls_bundle_rotated connections_closed=true`),
  `certificate_expiry_unix` changes, every device works on new connections
  and enrollment still works (the QR pins the root, not the leaf).
