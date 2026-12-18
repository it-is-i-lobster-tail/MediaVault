# Podcast ingestion and source qualification

MediaVault expects a mounted directory per staging batch. Neither the indexer nor
the player reads enclosures from a feed over the network. Only the distinct
online collector makes publisher requests. Offline-only deployments omit it.

## Supply an offline bundle

Create a complete staging batch in a temporary sibling directory on the
staging filesystem, flush it, then atomically rename it to a unique batch ID
such as `offline-1`. Do not change or remove it while importing. Example:

```
/staging/offline-1/
  offline.json
  feed.xml
  audio/episode.mp3
```

```json
{"version":1,"source":"private-show","generation":1,"feed":"feed.xml","audio":{"ep-001":"audio/episode.mp3"}}
```

The registered source ID identifies the show independently of any feed URL. Use
strictly monotonic generations per source. The audio object maps each feed
episode's case-sensitive GUID to a relative, regular file. Shared batch reports use a
version 1 manifest and represent GUIDs as case-sensitive SHA-256 references,
so GUIDs that happen to be private publisher URLs are not copied into it.
For a feed episode
without a GUID, the fallback is `enclosure:` followed by the lowercase
SHA-256 of the complete enclosure URL, but only if it identifies an HTTPS
resource without a query string or fragment. Add an unambiguous GUID to an
operator-authored snapshot if missing; do not use a disk path as a GUID.
The indexer only opens files named in this mapping. A feed cannot authorize a
network request. Unmapped entries retain metadata. The inspector verifies
MP3, native FLAC, or AAC in an MP4/M4A container. For FLAC conversions see
[admin console policies](../../media/audiotranscode/docs/transcoding.md#admin-policies). The inspector
rejects MP4 video, playlists and raw AAC. Embedded cover art is not extracted or used.

Invoke:

```sh
mediavault-podcasts-indexer -staging /staging -reports /reports -ffprobe /usr/bin/ffprobe
```

Use the pinned file-only ffprobe built by the image recipe. Workloads need
Linux with `openat2` available under their seccomp profile and mounted claims
with atomic rename and directory fsync. The indexer writes immutable
`/reports/<batch-id>.json` files. The API alone validates digests again,
copies audio to its private store, and commits catalog visibility. A failed
inspection cannot make audio playable.

When online mode is enabled give the indexer the additional read-only
`-requests /requests` mount. A committed online report can be pruned after
the API acknowledges it and the collector removes its input batch. Preserve
unacknowledged reports for review. For offline batches an operator can remove
staging and reports only after confirming the API receipt and backup is
recoverable. Prefix `online-` is reserved to the collector.

## Source modes

Each collector registry source declares `mode`:

| Mode | Fetches | Transport | Use |
| --- | --- | --- | --- |
| `strict` (default when `mode` is omitted) | feed and audio from registry origins | TLS 1.3, X25519MLKEM768 only, ML-DSA-65 chains, collector client certificate, pinned IPs | an independently qualified publisher |
| `public` | feed, show cover and audio from any public HTTPS host | web PKI, TLS 1.2+, hybrid PQ offered first, no credentials | ordinary public podcasts |
| `bundle` | nothing | none | shows supplied as offline bundles |

Existing registries without `mode` behave exactly as before. The owner placed
upstream podcast hosts outside the post-quantum requirement. That decision
covers only the collector's outbound fetches from public hosts. Every
connection to MediaVault itself keeps the strict profile.

## Public sources

```json
{
  "version": 1,
  "origins": [],
  "sources": [
    {"id": "huck-finn", "mode": "public", "feed": "https://librivox.org/rss/59"},
    {"id": "odd-port-show", "mode": "public", "feed": "https://feeds.example.org:8443/show.xml", "allow_ports": [8443]},
    {"id": "private-show", "mode": "bundle"}
  ]
}
```

`origins` may be empty unless there is a strict source. A public source
accepts only `id`, `mode`, `feed` and the optional `allow_ports`.
`feed_origin` and `media_origins` are refused. A bundle source holds only
`id` and `mode`. The registry rejects unknown fields, so no file can switch
on a test override. Validation refuses `http://` feeds, userinfo, fragments,
IP-literal hosts, all-numeric or hex-looking hosts (`127.1`, `0x7f.0.0.1`,
`0177.0.0.1`), single-label and internal names (`localhost`, `.local`,
`.internal`, `.arpa` and similar), and any port other than 443 unless that
port is listed in `allow_ports`. `allow_ports` itself refuses every port
below 1024 (443 is implicit) and well-known non-HTTP service ports such as
2375/2376, 3306, 5432, 6379, 9200, 11211 and 27017. Host names are
lowercased before validation, so `https://CDN.Example.com/` in a feed or a
redirect is treated as `cdn.example.com`.

What public mode does:

- **TLS.** TLS 1.2 minimum (1.3 preferred) against the system web PKI roots.
  It offers `X25519MLKEM768` first, then X25519, P-256 and P-384, so hosts
  that support PQ get hybrid key exchange. Session tickets are off, and only
  HTTP/1.1 is used.
- **No credentials.** No client certificate, no cookie jar, no
  `Authorization` header and no Referer. The query is never changed and the
  fragment is never sent. Each request carries only `User-Agent:
  MediaVault-Podcasts-Collector/<version>` (no contact details), `Accept`,
  `Accept-Encoding: identity` and, for feeds, `If-None-Match` and
  `If-Modified-Since`. Ambient proxy variables are ignored.
- **Redirects.** At most 5 hops for a feed or cover and 8 for an enclosure,
  since tracking prefixes such as podtrac or chartable chain several. Each hop
  is re-validated by the rules above, so an https→http downgrade, an IP
  literal or an unlisted port stops the fetch. A permanent feed redirect is
  followed, but the registry URL is not rewritten.
- **Address policy.** Hosts resolve through DNS. A dial-time control function
  checks the exact address handed to `connect(2)`. Forbidden DNS answers are
  skipped without using one of the four connection attempts, and the dial
  fails closed if no allowed answer remains. It refuses loopback,
  private (RFC 1918 and ULA), link-local (including 169.254.169.254),
  shared-carrier, cloud metadata, documentation (including `3fff::/20`),
  benchmarking, reserved, NAT64, 6to4 (including the `192.88.99.0/24` relay
  anycast), Teredo and IPv4-mapped addresses, so a rebinding DNS answer
  cannot reach an internal service.
- **Limits.** Feeds are capped at 4 MiB and 2000 items, covers at 2 MiB and
  audio at the reservation (at most 512 MiB). Total time is 90 s for a feed,
  2 min for a cover and 30 min for an enclosure. A response's headers must
  arrive within 20 s, and the connection is dropped after 30 s without data.
  `Content-Encoding` other than identity is refused.
- **Type checks.** A feed must be declared as XML, text or octet-stream and
  must sniff as markup, not HTML. An enclosure must be declared as audio,
  `video/mp4` or octet-stream and must not sniff as text, HTML or an image;
  ffprobe still decides. A cover must sniff as JPEG or PNG, matching the
  declared type, so SVG is refused. The RSS `length` attribute is ignored.
- **Politeness.** Requests to one host are at least 2 s apart. A 429 or 503
  `Retry-After` (seconds or HTTP date, capped at 7 days) stops all requests to
  that host for the rest of the run. It is also stored as the source's next
  attempt (feed) or the episode's retry time (audio). A 410 on the feed pauses
  the source for review, as in strict mode. Conditional GET uses the stored
  ETag and Last-Modified.
- **Downstream.** Feed parsing, staging, the inspector (digest plus
  ffprobe), the API's reservation and digest checks, and the
  acknowledgement and cleanup flow are the same as in strict mode. The API
  configures public sources as `online: true`. An enclosure that is not HTTPS
  is marked `blocked`, and its audio is never fetched. Show notes beyond
  8 KiB are truncated before the usual 2048-character limit.
- **Show cover.** A cover declared as `image/jpg` or `image/pjpeg` is
  treated as `image/jpeg`. A cover URL that is not HTTPS (some feeds still
  use `http://`) is skipped, and the skip is written to the run report as an
  `artwork` record with error `public_https_required`. When a changed feed
  names a new channel image
  (`itunes:image`, else `image/url`), the collector stages it as
  `<batch>/artwork` and records it in the batch's optional `artwork` object.
  The inspector re-checks its digest and type, rejects the batch if the
  digest does not match and drops a cover that is not a real image. A failed
  cover never fails the batch.
- **Episode images.** A changed feed's item `itunes:image` that differs from
  the show cover and from the image last staged for that episode is fetched
  under the same policy as the cover (HTTPS, 5 redirects, 2 MiB, JPEG/PNG
  sniff, 2 min) and staged as `<batch>/image-<hash>` in the episode's optional
  `artwork` object. At most 4 images are fetched per run (newest episodes
  first; one URL shared by several episodes is fetched once); the rest follow
  on later changed feeds. A failed image backs off (1 h, doubling, up to 256 h)
  and never fails the batch; the episode keeps its previous image. The ledger
  records the declared, staged and failed image per episode; staged files are
  never part of the checkpoint. The inspector re-checks each image like the
  cover. An image removed from the feed is not cleared from the API.
- **Covers in the API.** The API re-verifies a staged show or episode image
  (size, SHA-256, sniffed type), renders JPEG renditions with the confined
  ffmpeg and records the hash on the show or episode; an image that fails is
  skipped and never fails the import, and a batch without one keeps the
  previous image. `Show.artwork_hash` and `Episode.artwork_hash` (the
  episode's own image, else the show cover) name images for
  `GET /v1/artwork/{hash}`, served only to accounts granted the library.
  The API process itself never fetches anything.
- **Run report.** Each run writes `.run-report.json` to the private
  collector state directory. It has one record per HTTP request, including
  each redirect hop, with source ID, kind, host, hop, status, negotiated TLS
  version and group, declared length and error code. It has no paths,
  queries or bodies. Treat it as private like the checkpoints.

Limits to know. A public host is not authenticated beyond web PKI, and the
content it serves is whatever the host or a compromised CDN chooses. That is
why the inspector and the API reservation, not the transport, decide what
becomes playable. Feeds over 4 MiB or with more than 2000 items are refused
whole. There is no per-host backoff across runs beyond the per-source and
per-episode retry times. The network policy for a public install must allow
DNS and TCP 443 (plus any `allow_ports`) to the internet. It must still deny
cluster, node, metadata and private ranges. The exact `/32` destinations
documented for strict origins do not work for public sources.

## Qualify each strict publisher

Before turning on a source, record the intended show, exact feed and enclosure
hosts/paths, approved IPs, port, test date, TLS 1.3 negotiated group
`X25519MLKEM768`, both verified ML-DSA-65 certificate paths, actual server
refusal without the intended collector certificate, and passage through the
deployed network path. Save this evidence outside the runtime registry. A
`qualified_at` timestamp is an operator assertion, not evidence collected
by MediaVault. A redirect requires review and an explicit approved source update;
an unapproved audio origin is blocked without a request.

The client independently verifies hostname, private trust, key/signature
algorithms, EKUs, expiry, and negotiated group at each handshake. It aborts
before HTTP unless the publisher requests a compatible certificate. That
callback alone cannot prove the remote policy enforces the client identity:
test the publisher's authorization separately. Do not enroll an ordinary
public feed as a strict origin (use `mode: "public"` instead), a relay with a
classical last hop, or an origin for which this evidence is unknown. No
actual publishers were qualified as strict origins for the pilot.

The collector identity is intentionally a different certificate namespace,
`urn:mediavault:podcasts:collector:<id>`. In the private PKI workflow create a
collector CA (`ca -role collector`), then `csr -role collector -name
urn:mediavault:podcasts:collector:<id>` and the corresponding offline `sign -role
collector -name ...`. Use a distinct collector key for each publisher trust
relationship. If the publisher issues the certificate, verify it matches
the same profile. Do not mount signing keys. The publisher's approved server
root and the collector's issuer root must be distinct.

The registry is a secret, not a chart value or public ConfigMap. Example
(non-routable example only, not qualification evidence):

```json
{
  "version": 1,
  "origins": [{
    "id": "edge",
    "host": "pod.example",
    "port": 443,
    "ips": ["203.0.113.2"],
    "prefixes": ["/feeds/", "/audio/"],
    "cert": "/credentials/edge/cert.pem",
    "key": "/credentials/edge/key.pem",
    "own_ca": "/credentials/edge/collector-ca.pem",
    "peer_ca": "/credentials/edge/publisher-ca.pem",
    "qualified_at": "2026-12-12T00:00:00Z",
    "allow_private": false
  }],
  "sources": [{
    "id": "private-show",
    "feed": "https://pod.example/feeds/show.xml",
    "feed_origin": "edge",
    "media_origins": ["edge"]
  }]
}
```

Set the CNI destinations to the exact IPs and ports from the registry.
`allow_private` is for an independently qualified dedicated private
destination, never for loopback, link-local, or metadata endpoints. The
collector does not use DNS or ambient proxies. It rejects ambiguous encoded
paths. It never puts URL fields in shared report manifests.

Run the collector on its schedule with `-registry /config/podcast-origins.json
-staging /staging -state /collector-state -requests /requests`. Publishers
provide metadata under a 4 MiB cap. Audio requires a bounded active reservation;
the worker acquires at most two objects per source per sweep, serially, with
up to 512 MiB per object and 30 minutes per transfer. The volume's own enforced
quota is required. A collector restart can recover a durably published batch
before advancing validators. Publishing a batch and accepting it are separate;
never skip the inspection and API checks.

Disabling or relocating a publisher does not delete its previously accepted
media. When an origin is paused for needs-review (feed relocation or 410),
review the source then update its registered URL, or explicitly reset the
pause in the private checkpoint while the collector is stopped. Preserve
its ledger, prior batch IDs, and generation; do not erase the checkpoint on
a live install. Keep raw feed URLs/checkpoints out of diagnostics and backups
shared outside the operator trust domain.

## Change feed

`GET /v1/sync` carries, per granted library (cursor semantics as the music
feed: 180-day log, `410 cursor_expired`, grant changes as
`access_granted`/`access_revoked`):

| kind | id | object |
|---|---|---|
| `show` | show id | `{kind: "show", show: Show}` (the caller's view: `followed`) |
| `episode` | episode id | `{kind: "episode", episode: Episode}` (the caller's view: read, pin, completed, queued, previously_published) |
| `episode_progress` | episode id | `{kind: "episode_progress", episode_progress: {episode_id, edition_id, position_ms, completed, revision, updated_at}}` |
| `episode_bookmark` | bookmark id | `{kind: "episode_bookmark", episode_bookmark: EpisodeBookmark}` |
| `episode_queue` | `queue` | `{kind: "episode_queue", episode_queue: {episode_ids, next_playable_id?, revision, updated_at}}` |

An import, retention eviction, start-up reconciliation or an edition approval
logs every show and episode whose title, notes, date, current edition,
availability or image changed. A follow re-sends the show and all its
episodes for that account (previously_published); a state, progress or queue
write re-sends the affected episodes for that account only. Shows and
episodes are never deleted, so their only removal is `access_revoked`; a
deleted bookmark is `deleted`. The queue (account state outside any library)
is re-sent after every library is paged in or out, filtered to granted
episodes.

`GET /v1/search?scope=podcasts` (kinds `show`, `episode`) searches the
in-memory index `podcasts` ([search.md](../../shared/audiocore/docs/search.md)),
built from the database at start-up and kept current by the change feed.
Its fields are title (1.0), show title (0.4) and publisher (0.5): a show
fills title and publisher, an episode title and its show's title. Episode
notes are not indexed (size); they are a possible later field. A document's
scope is its show's library, so the caller's grants filter the hits, and
each hit is then loaded under the grants as the lists load it. Every
episode is indexed whatever its status or edition, since the lists show
every granted episode with its availability. Among equal scores shows come
first, then episodes newest published first. The write that changes a
show's title or publisher or an episode's title, status or date records
the change in the same transaction (from the same diff that feeds the sync
log); a show rename records all its episodes with one `INSERT ... SELECT`.
That is the change-feed rule every product keeps (a write that changes
searchable text records a change in the same transaction,
[search.md](../../shared/audiocore/docs/search.md)); search runs no SQL, so
it is the same on SQLite and PostgreSQL.
`GET /v1/me/home` lists unfinished episodes in `continue_listening` with the
`edition_id` to resume, finished ones in `recently_played` and the newest
available episodes of followed shows that arrived after the follow in
`recently_added`. Every podcast write (progress, episode state, follow,
queue, bookmarks, edition approval) takes an `Idempotency-Key`.
Representations (`GET /v1/episodes/{id}/representations`) and download
files carry the real `edition_id`; `media_revision` / `media_version` is the
edition audio's SHA-256.

## Local evidence

Worker tests use a disposable in-process strict-mTLS publisher (including
an unauthenticated request blocked at TLS), refusing classical-only and
no-certificate-request peers before an HTTP request; feed limits and DTD
rejection; exact origin checks; 200 metadata and a 304 retry; crash recovery of
a staged checkpoint; blocked CDN handling; acknowledged cleanup; and actual
MP3, FLAC and AAC/M4A inspection with locally generated fixtures. This is not a live publisher,
Kubernetes or platform qualification.

Public-mode tests run classical httptest TLS servers with an injected root
pool. Every server asserts that no cookie, credential, Referer or client
certificate arrives. The tests cover: a tracking redirect chain; recorded TLS
versions and groups; conditional GET 304; redirect caps; refused http,
IP-literal, private, metadata and rebinding targets; size caps;
slow-header, idle and total timeouts; content-type sniffing; Retry-After and
host spacing; hostile RSS (billion laughs, external and parameter entities,
2001 items, bad dates and enclosure length lies); and that strict mode still
refuses an ECDSA web-PKI server. `FuzzParse` fuzzes the feed parser. An
opt-in live test fetches public-domain and CC BY-SA feeds:

```sh
MEDIAVAULT_TEST_LIVE_FEEDS=1 go test -run TestLivePublicFeeds -v ./podcasts/feed/
```
