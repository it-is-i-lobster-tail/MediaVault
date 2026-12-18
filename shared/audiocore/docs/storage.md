# Storage

Music, audiobooks and podcasts keep their state in the MediaVault server's
one database, the one `core/db` opens, next to the account directory and
the video tables. The schema is `core/db/migrations/0001_init.sql`; the
audio tables refer to `users(id)` and `devices(id)` and go with them when
an account or a device is deleted.

**Both databases.** The audio tables are in the SQLite schema and in its
PostgreSQL twin, and one set of queries, written in SQLite's dialect, runs
on both through `core/db`'s connector. Two things differ and are chosen
by `db.DialectOf`: the audit list's index hint (`INDEXED BY`), SQLite
only, and `App.ReadTx`'s isolation (PostgreSQL needs `REPEATABLE READ`
for what SQLite's read transactions give anyway).

**Search** has no tables and no SQL of its own, so it reads the same on
both databases: each product's in-memory index (`shared/search`) is built
from the product's own tables at start-up and kept current by the
`search_changes` feed (see [search.md](search.md)). The rule for every
write: a write that changes searchable text, or whether a searchable
thing exists, records a change (`db.RecordSearchChange`) in the same
transaction. `core/db`'s `TestSearchWritesRecordChanges` reads the source
and fails when a function writes a table the indexes are built from
without recording one (or a listed reason why it need not).
`search_changes` is no state: a backup leaves it out and the indexes are
rebuilt from the data.

Write queries both databases read the same way (`video/CLAUDE.md` has the
list): no integer used as a condition (`x=1`, not `x`), `count(CASE WHEN
... THEN 1 END)` rather than `sum(a=b)`, `lower(x)` rather than `COLLATE
NOCASE`, `CASE` rather than two-argument `max`, and `CAST(? AS INTEGER)`
where a parameter's type is not clear from its use. Case-insensitive
sorting folds ASCII only, on both.

## Directories

| Setting | Holds |
| --- | --- |
| `state_dir` | The audio side's lock (one server per state directory) and module state that is not in the database. |
| `exchange_dir` | Library manifests the indexer publishes; the server imports them once a minute. |
| `scratch_dir` | Temporary files. |
| `libraries` / `library_roots` | Media, read-only. Each root carries a `.mediavault-library` file with the library's id. |
| `podcasts.store` | Imported podcast audio, by digest. |
| `transcode.cache_dir` | Transcoded representations; rebuilt on demand, never backed up. |

`state_dir` also holds the artwork cache (`artwork/<hash[0:2]>/<hash>-<size>.jpg`,
sizes 1200, 600, 300 and 96). Some 10 s after start-up the server reads
the grid sizes, 96 and 300, once so that the page cache holds them, one
file at a time through a root on `state_dir`, and logs one line (files,
bytes, duration) when done. `artwork_warm_bytes` is its byte budget
(absent: 2 GiB; `0` turns it off; at most 1 TiB). Which of these
directories belong on fast storage is in `core/docs/storage-layout.md`.

## Not built yet

- A backup of the podcast store (`mediavault-video backup` copies the database,
  audio tables included, from either database; the search indexes are
  rebuilt at start-up).
- A command to approve a manifest that removes most of a library
  (`(*core.App).ApproveRemoval` exists; nothing calls it outside tests).
