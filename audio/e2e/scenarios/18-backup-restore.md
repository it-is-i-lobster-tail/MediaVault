# 18 Backup and restore round trip

**Purpose.** The documented backup and restore path works on the running
stack: snapshots are consistent and self-describing, a restored server
serves the snapshot's data, and old devices behave as documented
(README.md "Backups", deploy/README.md "First start, upgrades, and restore").

**Phase.** Serial (stops the API). **Test.** `e2e/s18_backup_restore_test.go`.

## Steps

1. Enroll two devices (phone, tablet) on a fresh account with books, music
   and podcast grants; save audiobook progress (1500 ms), a bookmark and a
   two-track playlist.
2. Restart the API (it snapshots at start); wait for the new
   `snapshot-*` directory; read `manifest.json`, hash `neptone.db`; read
   `/v1/admin/status`.
3. After the snapshot: revoke the tablet, enroll a laptop, move progress to
   2500 ms, add a second bookmark.
4. Stop the API. Preserve the current state and podcast store (copied to
   `backup/s18-preserved`). Restore: empty the state volume, copy the
   snapshot's `neptone.db` (owner 65532, 0600) and `podcast-media/` into
   place. Verify that serving the snapshot fails before the API binds.
5. Mint a new operator key. With the API stopped, run
   `neptone-api recover-operator -enrollment F -disable-existing` (and once
   without the reset flag). Start the service and check identities, grants
   and the offline audit entry.
6. Regrant access and issue a fresh invitation. Check the saved progress,
   bookmarks, playlist and audio on the new device. Verify that the retired
   device stays denied.
7. Stop, put the preserved state back, start and check the later writes,
   the laptop and the revocation.

## Expected

- The snapshot directory name is `snapshot-<UTC timestamp>`; the manifest
  `sha256` equals the database's SHA-256 and it lists `podcast_blobs`;
  `backup_age_seconds` is small.
- After offline recovery the fresh device sees exactly the snapshot's data: progress
  1500 at the same revision, only the first bookmark, the playlist at its
  revision; media streams byte-identically. Writes after the snapshot are
  lost (documented).
- The snapshot cannot serve traffic until offline recovery succeeds. Both
  the laptop enrolled later and the tablet revoked later are denied.
- `recover-operator` refuses without `-disable-existing`; with it, the new
  operator works, the old operator and every restored device get
  `403 device_denied`, all grants are gone, and an `offline` audit entry
  (`restore-disable-devices-and-grants`) records it.
- Putting the preserved state back returns the 2500 ms progress, the laptop
  works and the tablet stays revoked.
