# Choosing NeptoneD storage

SQLite is the default for a single API process. Omit `storage` or set
`{"storage":{"engine":"sqlite"}}`. Keep the state volume local and
persistent. The offline iOS store is independent of this choice.

The opt-in PostgreSQL API is a candidate for testing. A release still
requires evidence for the target database, secret distribution, backup
system, ingress and storage platform. Do not expose a database port to
listeners or to browser operators.

## PostgreSQL 18

Build with `make postgres-api NEPTONE_IMAGE_TAG=review`. Use the resulting
`neptone-api-postgres:review` image for both provisioning and serving.
Pin the verified image digest in deployment manifests. The regular
SQLite binary refuses to open a PostgreSQL configuration.

Add this section to the normal API config, replacing example values.

```json
{
  "storage": {
    "engine": "postgresql",
    "host": "db.example.net",
    "port": 5432,
    "database": "neptone",
    "user": "neptone",
    "root_ca": "/run/db/ca.crt",
    "certificate": "/run/db/client.crt",
    "key": "/run/db/client.key",
    "readers": 4,
    "standby": false
  }
}
```

* Use one dedicated UTF-8 database, initialized with the C locale for
  predictable ordering, on a writable PostgreSQL **18** primary. Only
  the provisioning role needs permission to create a schema. Keep
  untrusted roles out of the database and the `neptone` schema. Use a
  separate, non-superuser serving role with CONNECT, schema USAGE, table
  SELECT/INSERT/UPDATE/DELETE and sequence USAGE/SELECT. Keep function
  execution available in that schema. Test privileges for recovery
  operations separately. The disposable cluster uses a database owner.
* For a fresh database, run `init` once with the bootstrap file, then
  remove the bootstrap setting before `serve`. To preserve existing data
  use the [offline transfer and recovery procedure](transfer.md) instead.
  A failed initialization or transfer must be investigated before retrying.
  Keep the original API stopped and fenced throughout cutover.
* Use a fresh state directory per process. Do not mount a SQLite database
  into it. Provide persistent backups and the same catalog, podcast and
  media volumes as the SQLite deployment. Continue independent native
  PostgreSQL backups and rehearse point-in-time recovery. Service backups
  export quarantined SQLite files and module data. A native database
  restore has no automatic quarantine and can restore revoked access.
  Isolate it from all clients until operator recovery, key rotation and
  entitlement review are complete.
* The reader limit defaults to four and accepts at most 32. Allow one
  additional session per process for its writer, plus capacity for startup,
  probes, administration and standby attempts. Keep all application
  connections on the current primary. Do not use transaction pooling.
  A read request can cancel its connection. A write in progress observes
  request cancellation between statements and rolls back at transaction
  boundaries. SQL statement and idle-transaction timeouts are 60 seconds.
  Rehearse large imports and backups under these limits.

## Transport profile

Use distinct, short-lived ML-DSA-65 database identities and a dedicated
CA. Mount the client key read-only as 0400 or 0600 for the process, or
0440 owned by root and readable only by the service group. The client
refuses additional libpq environment options. Treat the credentials,
OpenSSL configuration, DNS and trust roots as protected deployment inputs.
Restart the API with fresh credentials before expiry, verifying the
new session before retiring the old identity.

The client requires TLS 1.3, X25519MLKEM768 hybrid key exchange and
ML-DSA-65 mutual certificate authentication. The hybrid exchange includes
both classical and post-quantum contributions. The restricted OpenSSL
[policy](../deploy/tests/postgres18/strict.cnf) is loaded by the API
image. Load an equivalent policy in the PostgreSQL service. Set
`ssl=on`, set both TLS protocol limits to `TLSv1.3`, restrict
`ssl_groups` to `X25519MLKEM768` and install the server certificate,
key and CA. Require `hostssl` with `cert` authentication for the exact
database, role and API source networks. Prohibit competing trust,
password and plaintext rules. Verify the DNS SAN and role mapping.

The adapter checks the server major version, negotiated group, TLS
version, certificate dates and algorithms, verified server chain and
client certificate on each connection. It rejects session resumption
and checks that PostgreSQL observed a client identity. Recheck certificate
expiry during use. A client identity in `pg_stat_ssl` alone cannot prove
the server applied the intended access rule. Audit server configuration
and test denied credentials as well. The client only governs its own
connection. Verify the same policy separately on **each** replication,
backup, monitoring, recovery and administration connection.

See PostgreSQL's [libpq connection settings](https://www.postgresql.org/docs/18/libpq-connect.html),
[certificate authentication](https://www.postgresql.org/docs/18/auth-cert.html)
and [TLS settings](https://www.postgresql.org/docs/18/runtime-config-connection.html).

## Active/active on an external PostgreSQL 18 primary

Choose this mode when several API processes must all accept traffic.
Keep SQLite for a single process. Provision PostgreSQL separately, using
the [transport requirements](#transport-profile) above. Point all replicas
at the same stable, writable endpoint and database. The external service
owns replication, primary election, fencing, backups and failover. This
profile neither deploys PostgreSQL nor promotes database servers.

1. Stop old API processes before switching modes. Initialize once or
   complete the offline transfer. Omit `active_active` and `standby` for
   initialization, transfer, recovery and offline administration.
2. Use the PostgreSQL API image and add `"active_active": true` inside
   `storage` on **every serving replica**. Leave `standby` false. Keep
   the same issuer, TLS server name, trusted roots, library IDs, media
   paths, encoding settings, FFmpeg version and advertised addresses.
3. Give each process a private state, scratch and transcode cache directory.
   Share the same durable backup directory, catalog exchange, media and
   podcast volumes. The backup volume must support working cross-host
   file locks with `flock` semantics. Give the API processes the same
   filesystem identity. Never remove lock files while any replica runs.
4. Start two or more API processes on separate hosts behind a TCP load balancer
   with TLS passthrough. Route the enrollment and phone ports to all
   healthy instances. Keep the operator endpoint on its own management
   network when using private administration. Use per-instance readiness
   and drain connections on removal. Run the browser console separately
   as one replica. See the [Helm profile](kubernetes.md#activeactive-api-pods).
5. Restart a failed process under supervision. A lost writer session
   fences only that process. When the database endpoint changes, the
   supervisor must restart affected processes against the new primary.
   Never route traffic to two independent writable database primaries.

### Concurrency and operating limits

Each process pins a database session with a shared membership lock.
An exclusive single-instance or standby writer cannot enter the group.
Each API accepts reads and writes directly. Listener transactions for
the same account serialize across replicas, including durable create
reservations. Different accounts can write concurrently. Administrative
and background transactions that can affect many accounts take an
exclusive transaction barrier. Long imports may delay mutations. Sync
cursors use committed catalog and account rows, excluding sequence
numbers reserved by uncommitted transactions.

A retry concurrent with its original create may return HTTP 409 with
`idempotency_in_progress`. Honor `Retry-After` and reuse the original
key, route and body. Clients must reconnect and resume ranged audio
after losing the serving process. A load balancer cannot move a live
TLS connection between replicas.

New requests check the primary. For active streams, each replica also
rechecks the device, key binding, disabled state and grants every 500 ms.
A failed check cancels the stream. Budget roughly two extra queries per
active stream per second and allow for database latency and bytes already
buffered. Admission, connection, queue and rate limits are per replica.
Set aggregate budgets at the edge and test them during node loss.

Backups, podcast reconciliation and ingestion coordinate through locks
on shared storage. Library imports use a separate lock per library.
Scheduled snapshots coalesce within the configured backup interval.
Podcast retention defers while a peer serves podcast audio. Pending
download records are durable and resume on access. Each process can
regenerate a missing representation independently. A cold cache can
return `409 download_not_ready` with `Retry-After`. The replica checks
the result against the published digest and size before serving bytes.
Budget for duplicate encodes and local cache space. No external cache
service is required.

### Acceptance tests

Run `make test-postgres-app`. The isolated fixture scales from two production
API processes to four and back to two against one database. It checks
writes through all four processes, cross-replica reads, durable replay,
authorization, graceful shutdown, rolling rejoin and abrupt process loss.
It also checks simultaneous account commits, cursor visibility, stream
cancellation and a cold peer rebuilding real download bytes. The separate
standby and physical replication tests exercise compatibility with the
older configuration. They are independent of provisioning external HA.

Before rollout, test storage locking between the actual hosts, connection
draining, ingress routing, loss of any API host under load and failover of
the managed endpoint. Verify a surviving host can resume fresh audio, read
acknowledged progress and reject revoked identities. Repeat after a
rolling upgrade. Restrict rolling updates to schema-compatible versions.

## Standby and failure handling

The [Helm profile](kubernetes.md#active-and-standby-api-pods) runs two
processes with `standby` enabled. Exactly one writer session can hold
the [advisory lock](https://www.postgresql.org/docs/18/functions-admin.html#FUNCTIONS-ADVISORY-LOCKS)
on a single primary. A process waiting on that lock advertises liveness
only. It opens no API ports and runs no application workers. On promotion
it reloads state, modules and TLS material before opening listeners.
A lost writer cannot reconnect inside the same process. Upon detecting
loss the server withdraws readiness and closes connections. The health
poll, application timeout and service routing can delay detection. A
successful takeover test does not prove zero overlap in observed readiness.

This mechanism provides single-active application ownership. The
deployment still needs synchronous database failover, reliable primary
and node fencing, durable shared media, traffic limits at the edge and
a way to drain old routes. Never run two writable database primaries.
Rehearse partitions, restarts during media work, rollback and failover
under load. Measure service interruption and committed data loss against
agreed recovery targets. Verify revoked clients stay denied throughout.

### Local physical replication drill

The application suite also builds a second PostgreSQL 18 instance from
a [verified physical base backup](https://www.postgresql.org/docs/18/app-pgbasebackup.html).
A distinct replication certificate and the same restricted OpenSSL policy
protect the base backup and streaming connection. The test requires a
standby reporting synchronous streaming over TLS 1.3 with the expected
client identity. The test role uses
[remote apply](https://www.postgresql.org/docs/18/warm-standby.html#SYNCHRONOUS-REPLICATION)
for acknowledgements. An unpromoted standby must reject API startup.
After a grant, revocation and acknowledged playlist creation, the harness
stops the old primary immediately, confirms it is down, explicitly
promotes the replica and starts a replacement API pointed at its port.
The test checks the same object ID on replay, retained permission changes,
denied access for the revoked device and rejoining the former application
owner as a standby.

This is a destructive drill confined to two ephemeral clusters on one
machine. It does not automate production promotion, switch a real primary
DNS endpoint, establish a new synchronous replica after promotion, or
validate a network partition. Re-establish synchronous redundancy before
relying on it for subsequent failures. Operator-run drills must establish
the platform-specific fencing, routing and recovery guarantees.

## Qualification and changes

Run `make test-postgres18` for the standalone transport controls and
`make test-postgres-app` for the isolated application database. The latter
uses real SQL, the same OpenAPI suite as SQLite, real codecs, transfer
and backup checks, cancellation and writer ownership tests. The input
media and credentials are disposable. The cluster accepts no external
connections. Run [the system suite](testing.md#system-tests) with
`make e2e-postgres FIXTURE_SET=synthetic` to exercise the complete API
container and network path.

`audio/pgstore/schema.sql` is a PostgreSQL baseline. The server
checks module, version and migration name on startup and rejects a stale
or unknown ledger. Whenever a module schema changes, update the baseline,
the transfer table list, the upgrade path for existing PostgreSQL databases
and both test suites together. There is no automatic upgrade of an existing
PostgreSQL schema in this version. Test a restored copy before upgrading.
The SQL adapter maps application-owned SQLite placeholders and dialect
features to bound libpq queries. It is specific to these queries. Review new
SQL on both engines. PostgreSQL text search and SQLite FTS5 have different
ranking and tokenization. Compare real multilingual catalog results and
large-library performance before qualifying a deployment.
