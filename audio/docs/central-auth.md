# Central sign-in behind the front door

The Neptone app is moving from enrolled device certificates to the sign-in
CueMark uses: Keycloak (OIDC), email codes, passkeys or TV pairing at the
video server's `/api/v1/auth/…` routes, with a 15-minute access token and
a rotating 30-day refresh token kept in the Keychain. Both apps reach
MediaVault through the one front door (`core/frontdoor`): TLS 1.3,
X25519MLKEM768 and AES-256-GCM only.

The certificate listener keeps working unchanged until the app has moved.

## How a request is authenticated

```
app ──TLS (strict)──▶ front door ──HTTP──▶ neptone-api front.listen
                                               │ Authorization: Bearer <access token>
                                               ▼
                         video server CUEMARKD_INTERNAL_LISTEN  /internal/v1/introspect
```

1. The front listener takes only `Authorization: Bearer`; a certificate
   means nothing there and no admin route is served (`operator_required`).
2. The token is checked with the account directory over
   `core/introspect`, with a shared secret. Answers are cached for at most
   10 seconds, so signing out or disabling an account at the directory
   takes effect within that time.
3. On a device's first request this service records a `listener` account
   under the directory's user id and a device under its device id (URI
   `urn:mediavault:device:<id>`). Everything keyed by account or device
   (grants, plays, favourites, downloads, idempotency) works as for an
   enrolled device. A new account has no library grants, as a new account
   in the directory has no library access.
4. Revoking the device or disabling the account in this service's admin
   API refuses it here whatever the directory says.

| Status | `code` | Meaning |
| --- | --- | --- |
| 401 | `token_required` | No bearer token. |
| 401 | `token_expired` | A known access token past its expiry: refresh and retry. |
| 401 | `invalid_token` | Unknown, revoked or the account disabled at the directory: sign in again. |
| 403 | `device_denied`, `account_disabled` | Refused by this service (revoked device, disabled account, or an operator account). |
| 403 | `certificate_required` | Certificate renewal asked by a token-authenticated device. |
| 503 | `auth_unavailable` | The directory could not be asked; retry. |

`GET /v1/me` leaves out `certificate` for such a device.

## Configuration

```json
"front": {
  "listen": "10.0.0.5:8080",
  "introspect_url": "http://video:8081",
  "secret_file": "/run/secrets/introspect",
  "trusted_proxies": ["10.0.0.0/24"]
}
```

`listen` must be a private address of its own; `trusted_proxies` names the
front door, the only peer whose `X-Forwarded-For` is read (its last
address is the client). The secret (32 bytes or more) is the same file as
the video server's `CUEMARKD_INTERNAL_SECRET_FILE`, and the video server
needs `CUEMARKD_INTERNAL_LISTEN` on a private address the front door never
routes to.
