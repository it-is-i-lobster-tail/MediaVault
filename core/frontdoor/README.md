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

Standard output is the log, one JSON object per line: one per request
(`"msg":"http_request"`), one per refused handshake (`"msg":"tls_refused"`)
and one per connection that finished the handshake but had nothing
forwarded to the server (`"msg":"http_not_forwarded"`), except an HTTP/2
connection that opened no stream and ended without a protocol error, which
HAProxy does not log at all. Standard error is plain text, HAProxy's own
start-up and fatal messages: a log shipper parses standard output as JSON
and keeps standard error as text. There is no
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
deciding on a hybrid fallback would rest on. Its `status` is 0 and its
`termination` `PR`.

An `http_not_forwarded` line has the same fields (HAProxy has one format
for both), with `err` and `ssl_err` empty and the agreed `tls_version`,
`cipher` and `group` filled in, and no `request_id`: no request was
made, so no id was. It covers a client that sent nothing and a request
HAProxy turned away before it became one, and HAProxy gives the two the
same values, so `status` and `termination` (HAProxy's termination state)
are what tells them apart: `400` `CR` is a client that closed before a
whole request (nothing or part of one; nothing was sent back), `408`
`cR` one that sent no whole request within 15 s, `PR` a request HAProxy
refused with the `status` it sent (400 bad request line or header, 414
request line too long, 431 headers too long; 0 for an HTTP/2 stream or
connection it reset). The format language cannot choose a fourth
message from these, as they are not visible to it at that point.

The log is best effort under bursts: HAProxy writes to standard output
without blocking, so when the pipe to Docker or the kubelet is full it
drops the line rather than delay traffic, and counts it in `DroppedLogs`
(`show info` on a stats socket; none is configured). In a test with 8
to 32 connections at a time on a loaded machine, 2 to 2.5% of request
lines were dropped, every one of them counted there. The server logs
every request it served under the same `request_id`.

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

The edge bind (below) logs through the same formats; its `client_ip` is
the address the edge's PROXY header named.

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

## The edge bind

With an edge node, the edge's front door forwards the TCP stream for the
core's name unopened (by SNI) to a second bind here, with the client's
address in PROXY v2; the edge never holds a certificate for the core's
name. That bind terminates TLS under the same profile, sets
`X-Forwarded-For` from the PROXY v2 client address and sets
`X-MediaVault-Via: edge`, replacing whatever the client sent. The main
bind strips any `X-MediaVault-Via`. The server honours the mark only from
`MEDIAVAULT_TRUSTED_PROXIES`, like `X-Forwarded-For`, and applies the
edge policy to those requests.

| Setting | Meaning |
| --- | --- |
| `MV_FRONTDOOR_EDGE_ADDR` | `address:port` of the edge bind. Unset: no edge bind. |

The edge bind trusts whoever connects to it. `accept-proxy` also takes
PROXY v1, so a peer can name any client address in either version, and
a PROXY v2 `LOCAL` header (a health check's) makes the request look like
it came from the edge's own address. Every request through it also gets
the edge mark. That is acceptable only because the edge bind must be
reachable by the edge node alone: bind it on a private link or a
firewalled interface that nothing else can reach, never on the public
address, and nowhere a client could connect to directly.

## Test

```sh
core/frontdoor/test.sh
```

Needs Docker. It builds the image, starts it in front of a stub backend
and checks the accepted session (TLS 1.3, TLS_AES_256_GCM_SHA384,
X25519MLKEM768), the refusals (AES-128 only, classical X25519 only,
TLS 1.2), that a forged `X-Forwarded-For` never reaches the backend,
the request ids, the edge bind through a stand-in edge (TCP,
`send-proxy-v2`: the same profile, the client's own address in
`X-Forwarded-For`, exactly one `X-MediaVault-Via: edge`, no connection
without PROXY) and that the main bind strips the mark, and that the log is JSON lines with no path, query,
token, cookie or header in them (also checked on the configuration's
log formats, against an allowlist). It then runs `independent_test.sh`
against a front door of its own: canaries in every place a client can
put text (HTTP/1.1 and HTTP/2, rejected requests included), 3,000
request ids, each kind of connection that ends without a request and the
line it gives, odd SNIs, and hundreds of failed handshakes. That part's
client is Python on OpenSSL 3.5 in `test-client.Dockerfile`'s image, so
the host needs only Docker. About three minutes in all; CI runs it in
`.github/workflows/frontdoor.yml`.
