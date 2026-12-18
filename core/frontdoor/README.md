# Front door

The only listener clients reach: the CueMark and Neptone apps, browsers
and the web console. HAProxy 3.2 on OpenSSL 3.5 enforces the crypto
profile at the edge, because Go's TLS 1.3 server picks AES-128-GCM
whenever a client offers it and cannot be told otherwise.

| Rule | Setting |
| --- | --- |
| TLS 1.3 only, no tickets, no resumption | `ssl-min-ver`/`ssl-max-ver TLSv1.3`, `no-tls-tickets`, session cache off |
| AES-256-GCM only | `ssl-default-bind-ciphersuites TLS_AES_256_GCM_SHA384` |
| Hybrid key exchange only, no classical fallback | `ssl-default-bind-curves X25519MLKEM768` |
| ECDSA P-256 server certificate | `MV_FRONTDOOR_CERT` |

A client that cannot meet every rule fails the handshake; nothing is
negotiated down. `test.sh` proves each refusal with `openssl s_client`.

Apple's TLS stack offers X25519MLKEM768 (OS 26 and later) and AES-256-GCM,
so both apps connect with plain `URLSession`. It does not do ML-DSA in TLS,
so the server certificate is ECDSA P-256. The profile's second (ML-DSA-65)
signature is not provided yet: carrying it above TLS and checking it in
the apps with CryptoKit is proposed, not approved.

## Logs

JSON lines on standard output, one per request (`"msg":"http_request"`),
one per refused handshake (`"msg":"tls_refused"`) and one per connection
that finished the handshake and closed without a request
(`"msg":"tls_no_request"`, a port probe or a client giving up). There is no
request line: play and download URLs carry their tokens in the path and
the sign-in callback its code in the query, so no path, query, cookie,
`Authorization` or User-Agent is logged. A request line has `time`,
`service`, `msg`, `request_id`, `client_ip`, `method`, `prefix` (one of
`/api/v1`, `/core/v1`, `/v1`, `/o/v1`, `/admin`, else `other`), `status`,
`bytes`, the timings `duration_ms`, `request_ms`, `queue_ms`,
`connect_ms` and `response_ms`, HAProxy's `termination` state, and
`tls_version`, `cipher`, `group` and `sni`.

Every request goes on with an `X-Request-Id` of 24 lower-case hex
characters, the server's own format, and the same id is the line's
`request_id`. It is always the front door's own: every `X-Request-Id` a
client sent is replaced and never logged, since a client's id would let
a caller plant or collide ids across log lines. The front door does not
touch the response, so the client sees the server's `X-Request-Id` and
problem body `request_id`: the server's own id until it takes the front
door's from a trusted proxy (milestone 1).

A refused handshake's line has the reason (`err`, `ssl_err`) and what
the client offered, as hex TLS code points with GREASE left out:
`versions`, `ciphers` (`1302` is TLS_AES_256_GCM_SHA384), `groups`
(`11EC` is X25519MLKEM768, `001D` X25519, `0017` P-256) and `sigalgs`,
plus `client_ip` and `sni` (empty when the cipher suites or version
already failed); its `tls_version`, `cipher` and `group` are empty. A
stock client that cannot meet the profile shows up there, which is what
deciding on a hybrid fallback would rest on. A `tls_no_request` line has
the same fields, with `err` and `ssl_err` empty and the agreed
`tls_version`, `cipher` and `group` filled in (HAProxy has one format for
both, so the field set is shared).

Reading them (`docker compose logs --no-log-prefix frontdoor`, or
`kubectl logs <pod> -c frontdoor`, piped into):

```sh
# Refused handshakes, newest last, with the reason and the offer.
jq -c 'select(.msg == "tls_refused") | {time, client_ip, sni, ssl_err, versions, ciphers, groups}'
# Refusals counted by client type: one ClientHello fingerprint per line.
jq -r 'select(.msg == "tls_refused") | [.versions, .ciphers, .groups, .sigalgs] | join(" ")' | sort | uniq -c | sort -rn
# One request across both logs: the front door's line and the server's.
jq -c --arg id <request_id> 'select(.request_id == $id)'
```

A failed Apple fetch shows up as a `tls_refused` line whose `groups`
lack `11EC`, whose `ciphers` lack `1302` or whose `versions` lack `0304`.

## Behind it

The services listen on a private network only (a Compose network with no
published ports, or the pod's own loopback in Kubernetes) and speak plain
HTTP to the front door. The front door drops any `X-Forwarded-For`,
`Forwarded` or `X-Real-IP` a client sent and sets `X-Forwarded-For` from
the connection, so the server's `MEDIAVAULT_TRUSTED_PROXIES` names the
front door's address and nothing else.

Everything goes to the one mediavault server (`MV_SERVER_ADDR`): sign-in
and accounts under `/core/v1`, video under `/api/v1`, music, audiobooks
and podcasts under `/v1`, and the web app on every other path.

## Test

```sh
core/frontdoor/test.sh
```

Needs Docker. It builds the image, starts it in front of a stub backend
and checks the accepted session (TLS 1.3, TLS_AES_256_GCM_SHA384,
X25519MLKEM768), the refusals (AES-128 only, classical X25519 only,
TLS 1.2), that a forged `X-Forwarded-For` never reaches the backend,
the request ids, and that the log is JSON lines with no path, query,
token, cookie or header in them (also checked on the configuration's
log formats, against an allowlist).
