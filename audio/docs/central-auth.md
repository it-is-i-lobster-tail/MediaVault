# Central sign-in

The Neptone app is moving from enrolled device certificates to the sign-in
CueMark uses: Keycloak (OIDC), email codes, passkeys or TV pairing at
`/core/v1/auth/…` (the core API, `core/api/core.yaml`), with a 15-minute access token and a rotating 30-day
refresh token kept in the Keychain. Both apps reach MediaVault through the
one front door (`core/frontdoor`): TLS 1.3, X25519MLKEM768 and AES-256-GCM
only.

The certificate listener keeps working unchanged until the app has moved.

## How a request is authenticated

```
app ──TLS (strict)──▶ front door ──HTTP──▶ mediavault  /v1/…
                                              │ Authorization: Bearer <access token>
                                              ▼
                                   core/auth (same process)
```

1. `/v1/…` on the mediavault listener takes only `Authorization: Bearer`;
   a certificate means nothing there and no admin route is served
   (`operator_required`).
2. The token is checked by the account directory (`core/auth`) in the
   same process, on every request: signing out or disabling an account
   takes effect at once.
3. On a device's first request the audio side records a `listener`
   account under the directory's user id and a device under its device
   id (URI `urn:mediavault:device:<id>`). Everything keyed by account or
   device (grants, plays, favourites, downloads, idempotency) works as
   for an enrolled device. A new account has no library grants, as a new
   account in the directory has no library access.
4. Revoking the device or disabling the account in the audio admin API
   refuses it whatever the directory says.

The client's address is the one the video API works out: the peer, or
`X-Forwarded-For` from `CUEMARKD_TRUSTED_PROXIES` only.

| Status | `code` | Meaning |
| --- | --- | --- |
| 401 | `token_required` | No bearer token. |
| 401 | `token_expired` | A known access token past its expiry: refresh and retry. |
| 401 | `invalid_token` | Unknown, revoked or the account disabled at the directory: sign in again. |
| 403 | `device_denied`, `account_disabled` | Refused by the audio side (revoked device, disabled account, or an operator account). |
| 403 | `certificate_required` | Certificate renewal asked by a token-authenticated device. |
| 503 | `auth_unavailable` | The directory could not answer (database error); retry. |
| 503 | `service_unavailable` | The audio side is not running here (not configured, still opening, or stopping); retry. |

`GET /v1/me` leaves out `certificate` for such a device.
