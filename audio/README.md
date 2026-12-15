# Neptone audiobook and podcast backend

NeptoneD serves music, audiobooks and podcasts to Neptone clients. It includes a Go API, networkless catalog indexer, offline ML-DSA enrollment tooling, a desktop reference CLI and a Helm chart. It does not read or migrate Audiobookshelf accounts, progress, or media metadata. Keep the old service until the replacement is validated with listeners.

## Run the pilot

Use Go **1.27.5**, Python 3, FFmpeg (with AAC and libmp3lame encoders), and ffprobe. On a Linux development machine:

```sh
go test ./...
go vet ./...
go test -race ./...
./scripts/local-pilot.sh
```

The pilot uses two synthetic audio tracks, temporary private CAs, a real API process and an opaque local TCP forwarder. It enrolls two listener keys on one account, verifies catalog authorization, decodes/seeks both supported formats through the Go range transport, resumes on the other device, rejects a stale update after a deliberate rewind, revokes one device, restarts, and verifies a standalone database snapshot. It deletes the fixture, disposable keys and data at exit. It never opens a production listener, reads a personal library, or sends traffic externally while running. Building may download pinned Go modules first.

The reference CLI uses a private, temporary seekable decoder file populated by validated HTTP ranges. It verifies the strong ETag against the completed file, then runs local FFmpeg/ffplay with file-only protocol access; the decoder never receives a server URL. This initial CLI buffers the track before playback, caps it at 1 GiB, and uses explicit progress writes. It is not a streaming GUI, does not automate pause-position capture, and is not an iOS client. `resume BOOK_ID` fetches the current revision and decodes or plays from that position. `-decode-only` proves decode without claiming physical audio output. The network API supports true ranged streaming; an interactive player with local decoding and pause/seek reporting is still needed before a listener-facing release.

## Podcast pilot

```sh
./scripts/podcast-pilot.sh
```

The disposable podcast-only pilot imports real MP3 fixtures from local RSS bundles, uses the same enrolled mTLS clients, and tests catch-up, new episodes, account isolation, queue, bookmarks, stale-write refusal and restore of audio no longer listed upstream. Use `play-episode EPISODE_ID` or `resume-episode EPISODE_ID` with the same CLI connection options as audiobooks. `-decode-only` tests the decoder, not a speaker. The CLI still buffers a seekable file and saves progress explicitly through API writes.

See [podcast ingestion](docs/podcast-ingest.md), [deployment](deploy/README.md#podcast-only-and-combined-pilots), and [local evidence and limits](docs/podcast-local-evidence.md). Collector egress is off in offline mode. The online collector is the only workload with egress, and each registry source picks a mode. `strict` (the default when `mode` is omitted) keeps the full profile for a qualified publisher: TLS 1.3, X25519MLKEM768 only, ML-DSA-65 chains and a collector client certificate. `public` fetches ordinary podcast hosts over web-PKI HTTPS. It requires TLS 1.2 or later, offers X25519MLKEM768 first and falls back to classical groups, and sends no client certificate, cookies, auth headers or Referer. The owner placed upstream podcast hosts outside the post-quantum requirement. Public mode does not extend that exception to Neptone's own connections, which keep the strict profile. `bundle` sources are offline only and the collector never fetches them. Public mode treats every host as hostile and bounds the work: redirects are capped and re-checked, private, loopback and metadata addresses are refused at dial time, and size and time limits apply. Its results go through the same inspection and API checks. See [podcast ingestion](docs/podcast-ingest.md#public-sources) for the limits. Do not configure a compatibility relay.

## Database support

SQLite is the default for one API process. The optional [PostgreSQL 18 API](docs/storage.md) supports offline transfer, quarantined backups, active/standby and [active/active API replicas](docs/storage.md#activeactive-on-an-external-postgresql-18-primary) on an externally managed database. [Scale the API with Helm](docs/kubernetes.md#activeactive-api-pods) using `api.mode: active-active` and `api.replicas` (two or more in active/active mode). Use the [storage qualification guide](docs/storage.md#qualification-and-changes) before deploying. Multi-node database failover and public ingress still require separate staging qualification.

## Operator notes

- [Deployment, bootstrap and operator runbook](deploy/README.md). [Pilot evidence worksheet](deploy/tests/platform-evidence.md), [API contract](api/neptone.yaml).
- Deploy Linux API and indexer images by digest. The Linux kernel and container seccomp profile must allow confined openat2; validate this on the target before deployment. Use distinct server/client CA roots and four mounted API files: `cert.pem`, `key.pem`, `server-ca.pem`, `client-ca.pem`. PV path/signing decisions are platform gates, not defaults.
- Bind each device's URI plus SHA-256 public-key fingerprint using the authenticated operator API. The bootstrap account has **no library grant** until granted explicitly. For a new key, register it before revoking the old key. Use privately authenticated transfer for CSRs/leaves/trust roots; the `neptone-pki` commands never transfer credentials.
- Publish media atomically; media is read-only in both workloads. Add a `.neptone-library` sentinel containing the configured ID to each library root. The import rejects incomplete, stale, invalid or suspicious removal manifests and never assigns grants. Run `neptone-api approve-removal -library ID -digest SHA256` offline only for an inspected intended manifest, with the API fenced and stopped.
- Backups consist of a SQLite snapshot, manifest and, for podcasts, verified copies of referenced audio. Copy them to an independent immutable store via a separately approved, cryptographically compliant platform path. The ZIP/source equivalent does not include media. Local published snapshots are not automatically pruned; provision a monitored destination, set a retention policy outside the service, and never remove the last verified independent recovery point.
- [Private operator access](docs/console.md#restricting-administration-to-an-internal-network) uses an optional `admin_listen` IP and port. Restrict both the console and the operator API.
- Restore with the API stopped and fenced. Verify the snapshot hash and media before copying them. New snapshots carry a database quarantine marker and `requires_operator_recovery: true` in their manifest. Serving a marked database fails until offline recovery succeeds. Earlier snapshots, external volume copies and older binaries lack this protection. Use the same recovery procedure for them. Run `neptone-api recover-operator -enrollment /trusted/operator.json -disable-existing` against the restored state. It revokes **all** restored device bindings and removes **all** restored grants in the same transaction that enrolls a new operator fingerprint. Reapply verified grants, re-enroll devices, and test authorization before reopening. Preserve the original failed state. The file uses the same schema as initial operator enrollment.
- If a progress write responds 412, fetch the new position/revision and let the listener choose before retrying. Do not auto-retry backwards or forwards. If a track's media digest changed, the old position stays tied to the old edition and no automatic reconciliation runs.

## Evidence versus release status

Local testing and Helm validation do not establish the production release requirement. The candidate application transport uses TLS 1.3 only, X25519MLKEM768 only, and ML-DSA-65-only validated chains on both sides; tickets are off. The deployment still needs the chosen playback OS/device, private enrollment path, real TCP frontend, Kubernetes distribution, CNI/CSI, storage fencing, external backup path, signing, capacity and timing evidence. In particular, conventional Kubernetes/control-plane/TLS paths are **not** assumed to satisfy the all-connections policy. Do not deploy on an incompatible or unverified target.

Remaining hardening includes on-device interactive playback, active-stream cancellation behavior through the actual frontend, certificate rotation and restore timing on target infrastructure, and instrumentation/alert thresholds from measured pilot budgets. Some source-level checks (e.g. live CNI flow refusal, container provenance) cannot substitute for platform evidence.
