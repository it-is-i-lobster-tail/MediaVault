# Offline SQLite to PostgreSQL transfer

Use the PostgreSQL-enabled API binary from `make postgres-api`. This is a
one-time migration into a fresh, dedicated PostgreSQL 18 database. The
command transfers the catalog and authentication state. It does not move
library media, podcast files, TLS credentials or deployment configuration.

## Prepare a cutover

1. Rehearse with a separate copy and measure elapsed time, disk use, backup
   time and recovery. Budget room for the source database and its WAL,
   uncommitted migration changes, destination data, indexes and PostgreSQL
   WAL. Use trusted state directories on storage that enforces file locks.
2. Prepare a dedicated empty database and a role able to create its own
   schema and tables. Require the same verified PostgreSQL 18 connection
   profile as the application. Use the target configuration, including
   its libraries and media mounts, a separate writable state directory
   without `neptone.db`, `storage.engine` set to `postgresql`, standby off
   and no bootstrap file. Skip `init` on this database.
3. Verify a recent backup and its off-host copy. Stop the old API, all
   automated restarts, writers and media import jobs. Keep all standby
   processes and the destination API stopped. Mount the stopped SQLite
   state directory, including any WAL and shared-memory files, writable
   for locking and transaction recovery. Never copy just the live main
   database file.
4. Run as the service user. For example, with the target config and
   stopped source mounted in the PostgreSQL-enabled container:

   ```sh
   NEPTONE_CONFIG=/etc/neptone/config.json neptone-api transfer \
     -sqlite-state /mnt/offline-sqlite
   ```

The process holds the application state locks, reserves the SQLite writer
and acquires the PostgreSQL writer lease. It refuses a quarantined snapshot,
a missing or incompatible source, an invalid foreign key, unexpected tables,
or an existing destination catalog. Pending SQLite migrations run in an
uncommitted transaction that rolls back on both success and failure.

The new PostgreSQL schema and data commit together. The copy checks table
and column inventories, keeps foreign keys enabled, verifies per-table row
counts and preserves the logical migration ledger, permanent creation
identities, idempotency responses, sync keys, grants, enrolled devices and
audit history. Books and podcasts derive search documents from their base
records. Music search keeps the row IDs used by its mapping table. Feed
and episode sequence heads survive pruning. Invalid UTF-8 or embedded NUL
in text aborts the transfer. Binary values remain binary.

## Verify and recover

On a successful exit, keep the original installation fenced. Start one
PostgreSQL API instance in isolation. Check readiness, operator access,
listener grants, search, media reads, cursor continuation, a new write and
a verified backup before admitting traffic. A backup includes credentials
and account data. Protect the database, media snapshot and manifest together.

On failure leave both services stopped until the target state is known.
A connection loss during commit can leave the outcome uncertain. Inspect
the database for the new schema and verify the result before proceeding.
A repeated transfer refuses an installed catalog. Use a different fresh
database for a clean retry. Rolling back to the old SQLite installation
after new writes have been accepted loses those changes. Reconcile them
before changing the active source.

## PostgreSQL backups and restore

The regular backup job reads PostgreSQL in one repeatable-read transaction
through the reader pool, fetching bounded batches into a new SQLite database
with current module migrations. Sequence heads can advance concurrently,
so a restored feed may contain gaps. The existing snapshot path quarantines
the SQLite file, checks integrity, gathers podcast blobs, writes the
checksummed manifest and publishes the completed directory. Monitor backup
age and errors. Test that the configured catalog fits the worker's 15-minute
deadline. Retain native PostgreSQL backups and WAL for point-in-time
recovery separately.

To restore, verify the snapshot checksum and module files, restore them to
an isolated **SQLite** installation and follow the offline
`recover-operator -disable-existing` procedure in [the deployment
guide](kubernetes.md). Keep the snapshot unchanged and recover from a
working copy. Transfer the recovered state into a fresh PostgreSQL database
as above. The transfer command refuses to bypass recovery quarantine.

Run `go test ./audio/core -run '^TestTransfer'` for source checks.
`make test-postgres-app` also runs the tagged round-trip and rollback tests
against disposable local PostgreSQL databases with synthetic certificates.
