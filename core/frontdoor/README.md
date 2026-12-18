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

Every request is logged with the client's User-Agent, the TLS version and
cipher and the agreed group (`group=X25519MLKEM768`). Every refused
handshake is one `tls_refused` line with the reason and what the client
offered, as hex TLS code points with GREASE left out: `versions`,
`ciphers` (`1302` is TLS_AES_256_GCM_SHA384), `groups` (`11EC` is
X25519MLKEM768, `001D` X25519, `0017` P-256) and `sigalgs`, plus the SNI.
A stock client that cannot meet the profile shows up there, which is what
deciding on a hybrid fallback would rest on.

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
TLS 1.2) and that a forged `X-Forwarded-For` never reaches the backend.
