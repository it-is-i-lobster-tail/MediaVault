# 20 Collector isolation and public-feed safety

**Purpose.** The only component that talks to podcast publishers cannot be
turned against the private network or the stack, and hostile publishers
cannot get past it: unsafe registrations are refused before any request,
public mode never connects to internal addresses, strict mode refuses
anything but the qualified publisher, and hostile or slow feeds fail
contained without reaching the catalog.

**Phase.** Parallel (collector runs serialized by `PodcastMu`).
**Test.** `e2e/s20_collector_safety_test.go`. About 90 s (one 21 s slow
publisher, one API import tick).

## Steps

1. Read the compose definition of `podcast-collector`.
2. Run the collector once per unsafe registry: `http://` feed, IPv4/IPv6
   literals, `127.1`, `0x7f.0.0.1`, `localhost`, `*.internal`, a single-label
   host, an unlisted port, port 6379 or 80 in `allow_ports`, userinfo, origin
   fields on a public source, an unknown field, strict origins with loopback,
   metadata or (without `allow_private`) private pinned IPs, a future
   `qualified_at`, an IP-literal host, a feed outside the origin prefixes and
   a relative credential path.
3. One run with public sources whose names resolve (collector `/etc/hosts`,
   `e2e.compose.yaml`) to 127.0.0.1, 169.254.169.254, 10/8, 100.64/10, ::1,
   fd00::/8, several forbidden answers at once, and feedhost's own private
   address on its classical listener.
4. One run against the strict origin (feedhost) with: a billion-laughs DTD,
   an external entity, 2001 items, a feed over 4 MiB, invalid UTF-8, a 302,
   a 410, headers after 21 s, `Content-Encoding: gzip`, HTML, a 429 with
   `Retry-After: 3600`, a feed whose enclosures are off-origin or `http://`,
   and a classical (ECDSA, web-PKI style) publisher. `E2E_FULL=1` adds a
   31 s idle body and a body that outlasts the 90 s feed deadline.
5. Wait for the import and list the blocked-media show's episodes.

## Expected

- The collector runs read-only, non-root (65532), all capabilities dropped,
  `no-new-privileges`; it mounts only its registry/credentials and requests
  read-only plus staging and its private state; never the API state, PKI,
  TLS, bootstrap, backup, report or store volumes.
- Each unsafe registry stops the run with its error code
  (`public_https_required`, `public_ip_literal_forbidden`,
  `public_host_invalid`, `public_port_forbidden`, `invalid_public_port`,
  `public_userinfo_forbidden`, `invalid_public_source`,
  `invalid_collector_registry`, `invalid_origin_ip`, `origin_not_qualified`,
  `invalid_origin`, `invalid_feed_registration`, `invalid_credential_path`)
  and feedhost sees no connection.
- Every forbidden public target fails (`source_unavailable`, no status, no
  TLS) and backs off; feedhost sees no TCP connection at all.
- Strict mode: `xml_directive_forbidden` (DTD and XXE), `too_many_items`,
  `input_too_large`, `invalid_utf8`, `redirect_needs_review` (paused, target
  never requested), `source_removed` (paused), `source_unavailable` (slow
  headers; classical publisher: TCP connection but no HTTP request),
  `content_encoding_unsupported`, `rss_2_required`, `source_backoff` with the
  next attempt at least ~1 h away. No refused feed reaches a checkpoint.
- Off-origin and `http://` enclosures are never requested; the episodes are
  `blocked` with `ask_operator_to_review_source`, audio
  `409 episode_audio_unavailable`, and counted in the source status.

## Gaps

Offline, nothing can serve a valid web-PKI certificate, so public mode's
success path, a redirect from a public host to a private one and true DNS
rebinding (a public answer changing to a private one between lookups) are
not exercised here; they are covered by `podcasts/feed` unit tests with
an injected resolver and root pool. Only the feedhost-alias target proves
"no connection attempted"; the other forbidden names prove fail-closed.
