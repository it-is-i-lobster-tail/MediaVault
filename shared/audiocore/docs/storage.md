# Storage

Music, audiobooks and podcasts keep their state in the MediaVault server's
one database, the one `core/db` opens, next to the account directory and
the video tables. The schema is `core/db/migrations/0001_init.sql`; the
audio tables refer to `users(id)` and `devices(id)` and go with them when
an account or a device is deleted.

**Both databases.** The audio tables are in the SQLite schema and in its
PostgreSQL twin, and one set of queries, written in SQLite's dialect, runs
on both through `core/db`'s connector. Three things differ and are chosen
by `db.DialectOf`:

- **Search.** SQLite has FTS5 tables (`book_search`, `podcast_search`,
  `music_search`); PostgreSQL has tables of the same names holding a
  `tsvector`, kept by triggers. Both search the words of the query as a
  phrase whose last word is a prefix. The words are made the same way on
  both (lower-cased, Latin diacritics removed, split at anything that is
  not a letter or a digit); ranking is each database's own, so the order
  of equally good matches can differ.
  These tables are on their way out: each product moves its search to an
  in-memory index (`shared/search`) that the host feeds from
  `search_changes` (see [search.md](search.md)); until it does, its
  search reads these tables.
- **The music search index.** On SQLite `music_search_rows` maps a row to
  its FTS5 rowid; on PostgreSQL `music_search` is keyed by `(kind, id)` and
  that table stays empty.
- **The audit list's index hint** (`INDEXED BY`), SQLite only.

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
| `libraries` / `library_roots` | Media, read-only. Each root carries a `.neptone-library` file with the library's id. |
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

- A backup of the podcast store (`cuemarkd backup` copies the database,
  audio tables included, from either database; the search tables are
  rebuilt by a restore).
- A command to approve a manifest that removes most of a library
  (`(*core.App).ApproveRemoval` exists; nothing calls it outside tests).
