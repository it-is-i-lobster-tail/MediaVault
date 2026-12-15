# Accounts, device enrollment and certificate lifecycle

Signing in means enrolling a phone once. After that, the phone's ML-DSA-65 device certificate is its session for audiobooks, podcasts and music. There are no passwords, bearer tokens or JWTs. Every in-scope connection uses the strict profile: TLS 1.3 only, X25519MLKEM768 only, ML-DSA-65 chains, no session tickets and no resumption.

## Trust roots

| Root | Signs | Trusted by |
| --- | --- | --- |
| **server** | the API's server certificate | clients (phones, operators, console) |
| **listener** | the online issuing intermediate; optionally device leaves signed offline | the main listener, for **listener** principals only |
| **operator** | operator (`urn:neptone:operator:<label>`) and console (`urn:neptone:console:<label>`) client certificates | the main listener, for **operator** principals only |

All roots must have distinct keys; the API refuses to start otherwise. The main listener accepts a client chain only if all its verified chains end at a single configured root, and then:

- under the **listener root**: the leaf URI must be `urn:neptone:device:<label>` and the database binding (URI + SPKI SHA-256) must belong to a **listener** account;
- under the **operator root**: the leaf URI must be `urn:neptone:operator:<label>` or `urn:neptone:console:<label>` and the binding must belong to an **operator** account.

The binding check is unchanged: an unbound key never authenticates, whatever root signed it. Authentication failures on the main listener (all 403):

- `device_denied`: wrong root for the identity form or role, unbound key, or revoked device.
- `device_expired`: the certificate expired while this connection, authenticated earlier, was still open.

An **expired client certificate never reaches the API**. The main listener refuses it during the TLS handshake with the `certificate_expired` alert (Go reports it as `remote error: tls: expired certificate`), and no HTTP response is sent. Clients must check their own certificate's `not_after` before connecting, renew after `renew_after`, and treat that alert as "re-enroll", because an expired certificate cannot renew. Both listeners close every accepted connection with a lingering close (`transport.LingerListener`): the server half-closes and drains the client's input for up to 500 ms, so the alert is not lost to a TCP reset when the client has already sent its request (TLS 1.3 clients do).
- `account_disabled`: the binding and root checks passed, but the account is disabled.

### Online issuing intermediate

The intermediate sits under the listener root only. It is an ML-DSA-65 CA with `pathlen:0`, the `clientAuth` EKU only, and no SANs. `neptone-pki` signs it offline; its default validity is 180 days (maximum 200). The API loads its key from the TLS directory. At startup and on every rotation the API checks that the intermediate:

- is signed directly by a listener root and does not outlive that root;
- verifies against no server, operator or legacy root;
- has a key matching `issuing-key.pem` and different from every root key;
- has more than one hour of validity left.

Device leaves have the `clientAuth` EKU only, `digitalSignature` key usage, `CA:false`, an empty subject and exactly one URI SAN. Their validity is `leaf_validity_days` (default 90), **capped at the intermediate's expiry**. When the intermediate has less life left than `leaf_validity_days`, the API logs `issuing_intermediate_short_lifetime` at startup, on every rotation and daily, and sets the gauge `enrollment_issuer_short_lifetime` to 1. `enrollment_issuer_remaining_seconds` is also exported in `GET /v1/admin/metrics`, and `GET /v1/admin/status` reports the intermediate's notAfter as `issuing_ca_expiry_unix` (0 when none is loaded). Identity and account come only from the server-side enrollment record. Nothing in the CSR can choose a URI, role, account, validity or extension: a CSR that carries a subject, SANs, extensions or any attribute other than the challenge is rejected. Name constraints are not relied on. Even a stolen intermediate key cannot produce a server or CA certificate that a conforming verifier accepts, because the intermediate's EKU and path length forbid it. Nor can it produce anything the server or operator pools trust.

### Accepted trade-offs

- **The intermediate key is online.** It sits in the TLS directory next to the server key. Its EKU and path length limit it to minting `clientAuth` device leaves under the listener root. A stolen key therefore cannot impersonate the server or an operator. It can, however, mint a certificate for any `urn:neptone:device:` URI whose key the thief holds, and such a certificate authenticates only if a database binding for that URI **and key fingerprint** exists. Bindings are created only by redemption (which needs a live code) and by operators. To contain a compromise, replace the intermediate and revoke the affected devices.
- **The code selector is public.** Anyone who holds a QR payload can lock its enrollment with `max_failures` wrong secrets. An operator cancels it and issues a new code.
- **Renewal and a stolen current key.** A thief holding the current key can use it until the legitimate device's pending key is first used, which normally happens immediately. The thief cannot renew while a pending key is live (`409 renewal_pending`). If the legitimate device never uses its pending key within `renewal_grace_hours` (default 24), the key lapses and the current key, the thief's included, carries on. Revoke the device to end that.

## TLS directory (`tls_dir`)

| File | Content | Required |
| --- | --- | --- |
| `cert.pem` | server leaf (+ intermediates), ML-DSA-65, DNS SAN = `server_name` | yes |
| `key.pem` | server key | yes |
| `server-ca.pem` | server root(s) | yes |
| `listener-ca.pem` | listener root(s) | with `operator-ca.pem` |
| `operator-ca.pem` | operator root(s) | with `listener-ca.pem` |
| `client-ca.pem` | **legacy** shared client root; migration only | no |
| `issuing-ca.pem` | online issuing intermediate (exactly one certificate) | with `issuing-key.pem` |
| `issuing-key.pem` | its PKCS#8 ML-DSA-65 key | with `issuing-ca.pem` |

The API re-reads the directory every 10 seconds, following Kubernetes' `..data` link. A changed, valid bundle replaces the TLS configs, client trust and issuer. It closes open connections unless only the issuing pair changed (`tls_bundle_rotated` logs `connections_closed`). An invalid bundle is rejected and the previous one stays in force. Each distinct rejection is logged once as `tls_bundle_rejected` with a `reason`, and counted in the metrics `tls_bundle_reload_rejected` and `tls_bundle_reload_rejected_<reason>`. Reasons: `unreadable`, `server_roots`, `client_roots`, `root_overlap`, `server_certificate`, `issuer_incomplete`, `issuer_invalid`, `other`.

### Migrating a single-client-CA deployment

- **Legacy only** (`client-ca.pem`, no split files): the old root is accepted as both pools, and roles come from the database as before. The API logs `tls_trust_migration`. Root separation is not in force, so online enrollment is disabled: an issuing intermediate in this layout is refused, and `POST /v1/admin/enrollments` returns `503 issuer_unavailable`.
- **Transitional** (`listener-ca.pem` + `operator-ca.pem` + `client-ca.pem`): certificates under the old root still authenticate, with the database role deciding, and a warning is logged. Certificates under the new roots get root separation. Enrollment works.
- **Steps:**
  1. Create the listener and operator roots.
  2. Issue each operator a new `urn:neptone:operator:<label>` certificate under the operator root and bind it with `POST /v1/admin/devices` (role `operator`).
  3. Re-enroll the listeners with codes, or reissue them under the listener root.
  4. Revoke the old bindings.
  5. Remove `client-ca.pem`.

  An operator binding with a legacy `urn:neptone:device:` URI works only under the legacy root. `init` and `recover-operator` accept all three operator URI forms.

## Configuration

```json
"enrollment": {
  "listen": ":8444",
  "enroll_address": "neptone.example.net:8444",
  "api_address": "neptone.example.net:8443",
  "code_ttl_seconds": 600,
  "leaf_validity_days": 90,
  "renewal_grace_hours": 24,
  "max_failures": 5,
  "per_ip_per_minute": 10,
  "ip_failure_limit": 20
}
```

`listen` (required, not equal to the main `listen`) is the enrollment listener's bind address. `enroll_address` and `api_address` (required) are the `host:port` values phones dial; they go into the QR payload. Hosts may contain only `[A-Za-z0-9.-:]`. The numeric fields are optional; the defaults are shown, and the bounds are 60–3600, 1–397, 1–720, 1–20, 1–600 and 1–1000. Without the section there is no enrollment listener and enrollments cannot be created. Renewal still works if an issuer is loaded.

## Operator tooling (`neptone-pki`)

```sh
neptone-pki ca -role server   -dir server-ca
neptone-pki ca -role listener -dir listener-ca     # pathlen 1
neptone-pki ca -role operator -dir operator-ca     # pathlen 0
neptone-pki intermediate -ca listener-ca -dir issuing -days 180
# Copy issuing/issuing-ca.pem and issuing/issuing-key.pem into the TLS directory.
neptone-pki csr  -role operator -name urn:neptone:operator:alice -dir alice
neptone-pki sign -role operator -name urn:neptone:operator:alice -ca operator-ca -csr alice/request.pem -out alice/cert.pem
neptone-pki csr  -role operator -name urn:neptone:console:web -dir console        # console→API client
neptone-pki sign -role operator -name urn:neptone:console:web -ca operator-ca -csr webApp/client/request.pem -out webApp/client/cert.pem
neptone-pki console-ca   -dir console-ca                                          # ECDSA P-384, 825 days
neptone-pki console-cert -ca console-ca -name console.example.net -dir console-web -days 90
# Test and system tooling:
neptone-pki redeem -qr 'neptone://enroll?...' -dir phone [-connect host:port] [-client-ca listener-ca.pem]
neptone-pki renew  -tls phone -dir phone2 -name neptone.example.net -connect host:port
```

`ca`, `csr` and `sign` keep their previous roles (`server`, `client` for the legacy shared root, `collector`). `redeem` writes `key.pem`, `cert.pem` (leaf + intermediate), `server-ca.pem`, an optional `client-ca.pem` and `enrollment.json`, a directory `neptone-player -tls` can use.

Rotate the intermediate well before its remaining life drops below `leaf_validity_days`. Create a new one under the same listener root and replace both files, writing `issuing-key.pem` first and `issuing-ca.pem` last. The running API picks up the change within 10 seconds without a restart; a poll that sees a mismatched pair keeps the previous bundle. An issuer-only rotation keeps open connections. Leaves issued under the old intermediate keep working until their own notAfter, which is never later than the old intermediate's, because phones present their own chain and the main listener trusts the listener root. New and renewed leaves come from the new intermediate.

## Admin API (main listener, operator principals only, all mutations audited)

| Route | Request | Response |
| --- | --- | --- |
| `GET /v1/admin/accounts` | | `{"accounts":[account…]}` |
| `POST /v1/admin/accounts` | `{"display_name":"Alice","id":"optional-label"}` | 201 `{"account":account,"audit_id"}`. Always role `listener`; the id defaults to 32 random hex characters. 409 `account_exists` |
| `GET /v1/admin/accounts/{id}` | | `{"account":account,"devices":[device…]}` |
| `PATCH /v1/admin/accounts/{id}` | `{"disabled":true}` and/or `{"display_name":"…"}` | `{"account":account,"audit_id"}`. Disabling cancels the account's pending enrollments and ends its streams. 409 `self_lockout` when the caller would disable its own account; 409 `last_operator` when no other enabled operator account with an active, non-console operator device would remain |
| `GET /v1/admin/enrollments[?account_id=]` | | `{"enrollments":[{id,account_id,device_uri,state,created,expires_at,failures,device_id,redeemed_at,certificate_not_after,created_by}]}`. `state` is `pending`, `expired`, `redeemed`, `locked` or `cancelled`; the code is never listed |
| `POST /v1/admin/enrollments` | `{"account_id":"…","device_label":"alice-phone"}` | 201 `{enrollment_id,account_id,device_uri,code,expires_at,qr_payload,qr:{server_name,enroll_address,api_address,server_ca_sha256,code,expires_at},audit_id}`. **The code is shown only here.** 409 `account_role_mismatch`, `account_disabled`, `device_label_in_use`, `enrollment_not_configured`; 503 `issuer_unavailable` |
| `DELETE /v1/admin/enrollments/{id}` | | `{"audit_id"}`; 409 `enrollment_not_pending` |
| `GET /v1/admin/devices[?account_id=]` | | `{"devices":[device…]}` |
| `POST /v1/admin/devices` | unchanged; manual fingerprint binding | role `listener` needs a device URI, role `operator` an operator, console or legacy device URI |
| `DELETE /v1/admin/devices/{id}` | unchanged | a pending renewal key stays recorded on the revoked device, so neither of its keys can ever be bound again. 409 `self_lockout` for the caller's own device; 409 `last_operator` for the last active, non-console operator device of an enabled account |
| `GET /v1/admin/security` | read-only | public details of the server's certificates by role (subject, SANs, issuer, algorithms, validity, SHA-256), device credential counts, the 10 soonest expiries, pending renewals, enrollment listener limits and counters, and the 50 newest security audit events of the last 90 days. Never keys, codes or pending-key fingerprints |
| `GET /v1/admin/system` | read-only | version and revision, Go and ffmpeg versions, uptime, database size and migration ledger, transcode cache, per-library media counts, backup state, configuration summary without secrets |

`account` = `{id, display_name, role, disabled, created, active_devices, libraries}`. `device` = `{id, uri, account_id, role, active, source ("manual"|"enrollment"), not_after, last_seen, created, renewal_pending}`. Times are Unix seconds; `not_after` is the last certificate seen or issued, or null if unknown. A device label is in use while an active device with that URI may still have a valid certificate, or while a pending or locked enrollment for it has not expired. After revocation or certificate expiry, the label can be enrolled again; redeeming over an expired device deactivates the old one (audit `expired-device-replaced`). A refused self-lockout or last-operator change (revocation or account disable) is audited as `refused-self-lockout` or `refused-last-operator` with the target id; the change itself is not applied.

## QR payload (version 1)

```
neptone://enroll?v=1&n=<server_name>&e=<enroll host:port>&a=<api host:port>&ca=<server_ca_sha256>&c=<code>&x=<expires_at>
```

| Key | Field | Format |
| --- | --- | --- |
| `v` | version | `1` |
| `n` | `server_name` | DNS name; the TLS server name for both listeners |
| `e` | `enroll_address` | `host:port` of the enrollment listener |
| `a` | `api_address` | `host:port` of the main listener |
| `ca` | `server_ca_sha256` | base64url without padding (43 characters) of SHA-256 over the server root certificate's **DER** |
| `c` | `code` | 34 characters `[a-z2-7]` |
| `x` | `expires_at` | Unix seconds, decimal |

The keys appear in exactly this order, each exactly once, with no other keys. Values use only `[A-Za-z0-9.-_:~]`; anything else (IPv6 brackets) is percent-encoded. A typical payload is 180–220 bytes, which fits a version 9–10 QR code at level M. Values are in canonical form: exactly the encoding above, with upper-case hex. A client must reject:

- a different scheme or host, or anything other than the exact prefix `neptone://enroll?`;
- a version other than 1;
- keys out of order, or missing, duplicate or unknown keys;
- a value with a non-canonical encoding (for example `%6E` for `n`, `%3A` for `:`, or lower-case hex);
- a `ca` that is not 43 unpadded base64url characters decoding to 32 bytes;
- a code that does not match the pattern.

The code is an 8-character public selector (40 bits; it identifies the enrollment for failure counting) followed by a 26-character secret (130 bits from `crypto/rand`). Only SHA-256 of the code is stored, and it is compared in constant time. Codes expire after `code_ttl_seconds`.

## Redeem (enrollment listener)

The enrollment listener uses the same strict TLS profile and ML-DSA server certificate. It requests **no client certificate**, has tickets off, and sends **leaf, intermediates and the server root** in its Certificate message. It serves exactly one route; every other method, path or query string, and `OPTIONS *`, gets the same `404 {"code":"not_found"}`.

Limits:

- 16 KiB body.
- Request headers of about 8 KiB in total: 4 KiB configured plus the Go HTTP server's fixed 4 KiB slack.
- 3 s to send headers, which also bounds the TLS handshake. 10 s read and write. No keep-alive.
- **Connections:** 32 concurrent and 8 new per second in total, and **per source** 4 concurrent and 4 new per second. A connection over budget is closed before the handshake.
- **Requests:** `per_ip_per_minute` per source, and a 15-minute block after `ip_failure_limit` refusals from one source.

A **source** is an IPv4 address or an IPv6 /64. Both limiters track a bounded number of sources (1024 connection sources, 4096 request sources). When a table is full of live entries, new sources share one overflow budget; tracked sources are never evicted or refused because of it, and failures do not block the overflow budget. The source is the TCP peer, so the enrollment listener **must be reached without an L7 proxy**, and without NAT that collapses sources: behind one, every client shares one budget and one lockout.

The Go HTTP server answers some malformed requests itself in **plain text**, not as a `Problem`: `400 Bad Request`, `431 Request Header Fields Too Large` and `501 Not Implemented`.

`POST /v1/enrollments/redeem`

```json
{"code":"abcdefgh234567abcdefgh234567abcdef","csr_pem":"-----BEGIN CERTIFICATE REQUEST-----\n…"}
```

The CSR is PKCS#10 DER in one `CERTIFICATE REQUEST` PEM block with no headers:

```
CertificationRequest ::= SEQUENCE {
  certificationRequestInfo SEQUENCE {
    version       INTEGER 0,
    subject       SEQUENCE {}                      -- MUST be empty
    subjectPKInfo SubjectPublicKeyInfo             -- id-ml-dsa-65 (2.16.840.1.101.3.4.3.18), no parameters
    attributes    [0] IMPLICIT SET OF Attribute {  -- exactly one:
      SEQUENCE { 1.2.840.113549.1.9.7 (challengePassword), SET { UTF8String <code> } } } }
  signatureAlgorithm SEQUENCE { id-ml-dsa-65 }      -- no parameters
  signature          BIT STRING                     -- ML-DSA-65 over the DER of certificationRequestInfo, empty context
}
```

PrintableString is also accepted for the challenge. Anything else is rejected with `400 invalid_csr`: another algorithm (ECDSA, RSA, ML-DSA-44/87), a bad self-signature, a non-empty context, a subject, SANs, an extensionRequest or other attributes, a missing challenge, or several values. The signature by the new key over the code proves possession bound to the code.

Success: **201** on first redemption. The same key with the same code before `expires_at` gets **200** with the identical response, from the stored chain.

```json
{
  "device_id": "32 hex",
  "account_id": "…",
  "device_uri": "urn:neptone:device:alice-phone",
  "certificate_chain_pem": "-----BEGIN CERTIFICATE-----\n<leaf>…-----BEGIN CERTIFICATE-----\n<issuing intermediate>…",
  "server_ca_pem": "-----BEGIN CERTIFICATE-----\n<server root>…",
  "api_address": "neptone.example.net:8443",
  "server_name": "neptone.example.net",
  "not_after": 1767225600
}
```

Errors are `{"code","request_id"}`:

| Status | Code | Meaning |
| --- | --- | --- |
| 400 | `invalid_request` | bad JSON, unknown members, trailing data, oversized body |
| 400 | `invalid_csr` | see above |
| 400 | `invalid_csr` | also: the CSR key is the server leaf or chain key, a root key or the issuing intermediate key (the code is not consumed) |
| 403 | `enrollment_refused` | **uniform** for a wrong, unknown, expired, consumed, cancelled or locked code; a challenge that differs from the code; a different key on a consumed code; a replay after the device was revoked or the account disabled; a disabled or non-listener account; a key already bound, now or before (including a revoked device's keys) |
| 429 | `rate_limited` | per-IP rate or block |
| 503 | `issuer_unavailable` | no valid intermediate loaded |

One transaction consumes the code, creates the device, binds the key's SPKI SHA-256 to the account and stores the issued chain. A wrong secret for a known selector increments that enrollment's failures; at `max_failures` the enrollment is `locked` (audit `enrollment-locked`), and an operator must cancel it and create a new one. Every refusal inside the transaction costs one single-row write: a failure count, or a counter of unknown-selector misses. Response time therefore does not reveal whether a selector exists.

## Client trust establishment (iOS, in this order)

1. **Scan and parse** the payload strictly (above). Refuse if `expires_at` is in the past.
2. **Generate** a fresh ML-DSA-65 key in the device's secure storage. Build the CSR with `challengePassword = code` (above).
3. **Connect** to `enroll_address` with TLS 1.3 only, offering only X25519MLKEM768 and only the `mldsa65` (0x0905) signature scheme, with SNI = `server_name`, no session resumption and no client certificate. Platform trust evaluation cannot run because the root is not yet trusted, so perform this verification yourself before sending any application data:
   1. the connection negotiated TLS 1.3 and X25519MLKEM768 and did not resume;
   2. every certificate the server sent is ML-DSA-65 (key and signature);
   3. the server sent 2–4 certificates, and the **last** one is the candidate root: `SHA-256(DER) == server_ca_sha256` from the QR, it is a CA with keyCertSign, issuer == subject, and its self-signature verifies;
   4. the leaf chains to that root through any certificates in between, has the `serverAuth` EKU (only), `digitalSignature`, a DNS SAN matching `server_name` and no URI or IP SANs, and every certificate is within its validity period.

   If any check fails, abort without sending anything. An ML-DSA chain is about 11 KB and cannot ride in the QR, which is why the server sends its root and the QR carries only its hash.
4. **POST** the redeem request on that connection.
5. **Verify the response:**
   - `server_ca_pem` is exactly one certificate, byte-identical to the root validated in step 3, so its SHA-256 equals the QR hash;
   - `server_name` and `api_address` equal the QR values;
   - `certificate_chain_pem` is two ML-DSA-65 certificates, a leaf and an issuing intermediate;
   - the leaf's public key is the key from step 2, its single URI SAN equals `device_uri`, its only EKU is `clientAuth`, it is not a CA, it is signed by the intermediate, and its `notAfter` equals `not_after`.
6. **Persist** the key, the chain and the pinned root. From now on, connect to `api_address` with the strict profile. Validate the server against the **pinned root only** for `server_name`, and present the chain (leaf + intermediate) as the client certificate.
7. If the response is lost, retry step 4 with the **same key and the same code** before `expires_at`: the server returns 200 with the same certificate. A new key on a consumed code is refused.

## Listener routes (main listener)

`GET /v1/me`

```json
{
  "account": {"id": "…", "display_name": "Alice", "role": "listener"},
  "device": {"id": "…", "uri": "urn:neptone:device:alice-phone", "source": "enrollment", "created": 1765584000, "last_seen": 1765584000},
  "role": "listener",
  "grants": [{"library_id": "books", "media_kinds": ["audiobook"]}, {"library_id": "pods", "media_kinds": ["podcast"]}],
  "certificate": {"not_after": 1767225600, "renew_after": 1766500000, "renewal_available": true},
  "limits": {"requests_per_minute": 600, "streams_per_device": 4, "max_request_body_bytes": 16384},
  "features": ["audiobook", "podcast", "music", "enrollment", "certificate_renewal"]
}
```

`media_kinds` holds `audiobook`, `music` and/or `podcast`: every kind the library serves (its primary root, each additional root in `library_roots`, and `podcast` when a podcast source targets it), the same list as the library's `media` in catalog responses. `renew_after` is half-way through the presented certificate's lifetime. `features` lists the enabled modules, plus `certificate_renewal` when an issuer is loaded and the principal is a listener. `last_seen` is written at most every 5 minutes per device.

`POST /v1/me/certificate` (listener principals only; operators get `403 listener_required`)

```json
{"csr_pem": "-----BEGIN CERTIFICATE REQUEST-----\n…"}
```

The CSR has the same format as for redeem, but with an **empty** attribute set and a **fresh** key. Errors:

- `409 key_not_fresh`: the current key, any key bound or pending now or before, the server leaf or chain key, a root key or the issuing intermediate key.
- `409 renewal_pending`: see below.
- `400 invalid_csr`: a challenge, or anything else, in the CSR.
- `503 issuer_unavailable`: no issuer is loaded.

Response 201 (200 for a replay):

```json
{"device_id": "…", "device_uri": "urn:neptone:device:alice-phone", "certificate_chain_pem": "…", "server_ca_pem": "…", "not_after": 1769817600, "audit_id": "…"}
```

The new key becomes the device's **pending** binding, with the same device identity, account and grants.

- **Activation.** The current key keeps working until the pending key's **first use** on the main listener. That use activates the pending key (audit `renewal-activated`), and from then on the old key is refused.
- **Lapse.** The pending key authenticates only for `renewal_grace_hours` (default 24) after issue. Unused by then, it lapses: the current key carries on, and the next renewal replaces it (audit `renewal-pending-replaced`).
- **One renewal at a time.** While a pending key is live, a renewal by the current key is accepted **only for that same key**. That is an idempotent replay returning the same chain with `200` (audit `certificate-renewal-replayed`), safe to retry after a lost response. Any other key gets `409 renewal_pending` (audit `certificate-renewal-refused`), so a thief holding only the current key cannot replace the legitimate pending key.
- **The pending key cannot renew before activation,** because its first authenticated request activates it.
- **Concurrent renewals** are serialised: exactly one is issued, and the others get `409 renewal_pending`, or `200` with the same chain if they used the same key.
- **Audit.** Every issue (`certificate-renewed`) and refusal is audited, with the refusal code in the target.
- **Revocation.** A revoked or disabled device cannot renew. Revocation keeps a pending key recorded on the inactive device, so neither key can ever be bound again.
- **Expiry.** An expired certificate fails the TLS handshake (`certificate_expired` alert), so the device is unenrolled and needs a new code.

Client renewal guidance:

1. Renew after `renew_after`, and keep the new key and chain durably before switching.
2. Use the new chain on the very next request. That activates it.
3. If the response was lost, repeat the request with the **same** new key, which returns `200` with the same chain.
4. Keep the old key only until the first successful request with the new one.
5. On `409 renewal_pending` without a stored pending key, the device's current key has probably been copied: tell the user and have an operator revoke and re-enroll the device.

## Schema (core migrations 3, 4 and 7)

- `account_profiles(account_id PK → accounts, display_name, disabled, created)`
- `device_state(device_id PK → devices, created, last_seen, not_after, source, next_fingerprint UNIQUE, next_created, next_not_after)`
- `enrollments(id PK, account_id → accounts, device_uri, selector UNIQUE, code_hash, created, expires, created_by, state, failures, device_id → devices, fingerprint, chain_pem, not_after, redeemed)`
- migration 4: `device_state.next_chain_pem` (the pending renewal's chain, for replay), and `enrollment_misses(id=1, n)`, the unknown-selector refusal counter.
- migration 7: `retired_keys(fingerprint PK, device_id, retired)`, the key history. A device's key joins it when an activated renewal replaces it, and a pending renewal key joins it when it lapses unused and a later renewal replaces it. `KeyInUse` checks it with the current and pending keys, so an old key is refused for renewal (`409 key_not_fresh`) and for enrollment. Revoked devices keep their row in `devices`, so their keys stay refused too.

The baseline `accounts` and `devices` tables are unchanged, so existing positional INSERTs stay valid. A missing profile row means enabled, and a missing state row means unknown. `recover-operator` deactivates every device, which leaves their pending renewal keys recorded and unusable. It also cancels pending or locked enrollments (audit `restore-cancel-enrollments`).

Audit operations: `account-created` and `account-<changes>`; `enrollment-created`, `enrollment-cancelled`, `enrollment-cancelled-account-disabled` (one per enrollment), `enrollment-locked`, `enrollment-redeemed` and `expired-device-replaced`; `certificate-renewed`, `certificate-renewal-replayed`, `certificate-renewal-refused` (target `<device> <code>`), `renewal-pending-replaced` and `renewal-activated`; `revoke` for every device revocation; and the existing core operations.

## Console transport (for the admin console)

- **Console → API:** `transport.LoadConsoleClient(cert, key, operator-ca.pem, server-ca.pem, server_name)` gives the strict profile, with a client certificate under the operator root whose single URI SAN is `urn:neptone:console:<label>`. Bind it with `POST /v1/admin/devices` (role `operator`).
- **Browser → console:** `transport.LoadBrowserServer(cert, key, name, consoleRoots)` (or `BrowserServerConfig`). It offers TLS 1.3 only with **X25519MLKEM768 as the only group**, so a browser that does not offer it fails the handshake. It presents an ECDSA P-384 certificate signed with `ecdsa_secp384r1_sha384`, from the private console CA or supplied by the operator. There is no client certificate, tickets are off, and ALPN is `h2` and `http/1.1`.
- **Refusal suite:** `tlstest.RunRefusalSuite` covers TLS 1.2, classical-only groups (X25519, P-256, P-384), other hybrids, classical chain expectations, raw ClientHellos with unsatisfiable signature schemes, non-ML-DSA, wrong-root and wrong-identity client certificates, and resumption. Other packages can call it against any listener.
