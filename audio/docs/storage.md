# Storage

Music, audiobooks and podcasts keep their state in the MediaVault server's
one database, the one `core/db` opens, next to the account directory and
the video tables. The schema is `core/db/migrations/0001_init.sql`; the
audio tables refer to `users(id)` and `devices(id)` and go with them when
an account or a device is deleted.

**SQLite only for now.** The audio tables and queries exist for SQLite. On
PostgreSQL the server runs sign-in and video; `mediavault` refuses to start
music, audiobooks and podcasts there until they are ported to the core
Postgres layer.

## Directories

| Setting | Holds |
| --- | --- |
| `state_dir` | The audio side's lock (one server per state directory) and module state that is not in the database. |
| `exchange_dir` | Library manifests the indexer publishes; the server imports them once a minute. |
| `scratch_dir` | Temporary files. |
| `libraries` / `library_roots` | Media, read-only. Each root carries a `.neptone-library` file with the library's id. |
| `podcasts.store` | Imported podcast audio, by digest. |
| `transcode.cache_dir` | Transcoded representations; rebuilt on demand, never backed up. |

## Not built yet

- A backup of the audio tables and the podcast store (the video side's
  `cuemarkd backup` copies the whole SQLite file, audio tables included,
  but not the podcast store).
- A command to approve a manifest that removes most of a library
  (`(*core.App).ApproveRemoval` exists; nothing calls it outside tests).
