# 23 Observability

**Purpose.** Operators can see refusals and denials in the metrics, no
handler panicked during the whole run, and the service logs leak nothing a
log reader must not see.

**Phase.** Last (after every other scenario, so it reads the whole run's
logs and counters). **Test.** `e2e/s23_observability_test.go`.

## Steps

1. Read `/v1/admin/metrics`. Provoke a handshake without a client
   certificate, a listener calling an operator route, and a progress write
   conflict (`If-None-Match: *` twice).
2. Read metrics and status again.
3. Read the full logs of the `api` and `console` containers. Check for every
   enrollment code the harness saw issued during the run (recorded from
   `201` responses of `POST /v1/admin/enrollments`, direct and through the
   console), the console bootstrap secret, PEM blocks (keys, CSRs,
   certificates), certificate identity URIs (`urn:neptone:device|operator|
   console|collector:…`), library and podcast store paths, media file names
   and feed URLs.

## Expected

- `handshake_refusals`, `denied_requests` and `progress_conflicts` grow;
  per-route metrics count `GET /v1/books/{id}`.
- `handler_panics` is 0 for the whole run.
- None of the secrets or patterns occurs in either log (both are attached
  to the run's artifacts).
