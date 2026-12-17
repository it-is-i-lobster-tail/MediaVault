# Storage layout

Which directories the MediaVault server (`mediavault`, or `cuemarkd` for
video alone) and the media worker (`cuemarkd-media`) write, and which
storage tier each belongs on. Volumes and claims are the deployment's
business; this page says what they should be backed by.

- **Fast**: NVMe or SSD. Small files read at random while a client waits
  (thumbnails filling a grid, database pages, subtitle cues), and scratch
  space the worker writes and reads back within seconds.
- **Cold**: spinning disks or a NAS. Large files read in long runs, and
  copies nobody waits on.

## Directories

| Directory | Setting | Holds | Tier |
| --- | --- | --- | --- |
| Video data directory | `CUEMARKD_DATA_DIR` | The SQLite database (`cuemarkd.db` and its `-wal`/`-shm` files), the keys (`auth.key`, `url-signing.key`), artwork (`artwork/`, three sizes per image) and the subtitle cache (`subtitles/`). | fast |
| PostgreSQL's data | `CUEMARKD_DATABASE=postgres` | The same tables, on the database server's own storage. | fast |
| Audio state | `state_dir` | The audio side's lock, module state and its artwork cache (`artwork/`, four sizes per image). | fast |
| Audio exchange | `exchange_dir` | Library manifests the indexer publishes, imported once a minute. | fast |
| Audio scratch | `scratch_dir` | Short-lived temporary files (artwork being resized). | fast |
| Audio transcode cache | `transcode.cache_dir` | Transcoded representations, capped by `transcode.cache_max_bytes`, rebuilt on demand. | fast |
| Worker scratch | `CUEMARKD_MEDIA_SCRATCH` (`<dir>/cuemarkd-media`) | HLS segments being repackaged or transcoded, and the download encode-ahead cache (`CUEMARKD_MEDIA_DOWNLOAD_CACHE_BYTES`). Emptied at start-up. | fast |
| Video media roots | `CUEMARKD_MEDIA_ROOTS` | The films, series and videos; read-only to both processes. | cold |
| Audio libraries | `libraries`, `library_roots` | Music and audiobooks; read-only. | cold |
| Podcast store | `podcasts.store` (with `podcasts.staging`, `podcasts.reports`, `podcasts.requests`) | Imported podcast audio by digest, and the collector's hand-over directories. | cold |
| Backups | `cuemarkd backup --out DIR` | Verified SQLite copies of the database and its keys. | cold |

Neither the artwork nor the caches are backed up: a scan or a request
rebuilds them. A fast directory lost to a failed drive costs a rebuild,
not data, except the database and the keys, which is why the fast tier
is mirrored and backups go to the cold tier.

## Start-up

Both processes log every configured directory with its tier and, on
Linux, the device it is on (`major:minor`, as `lsblk` shows it). When a
fast directory is on the same device as a media root, one warning names
each such pair: thumbnails and database reads then queue behind media
reads. It never stops start-up; a server on one disk works, only slower.

About ten seconds after start-up each product reads the grid sizes of its
artwork once so that the OS page cache holds them, which a restart would
otherwise leave cold: video's `small` and `medium` under
`<data dir>/artwork`, audio's `96` and `300` under `<state_dir>/artwork`.
It reads one file at a time across the whole process, through `os.Root`
on the data directory, pauses between files so requests are not kept
waiting, stops at shutdown, and logs one line with the files, bytes and
duration. Its byte budget is `CUEMARKD_ARTWORK_WARM_BYTES` for video and
`artwork_warm_bytes` in the audio configuration file for audio (2 GiB
each by default; `0` turns it off). The code is `shared/warmcache`; the
layout log is `shared/storagelayout`.

## Sizing

These are estimates, not measurements: they follow from the library
below and typical image and index sizes, and should be checked against
a real server once it holds the library.

The library today: about 2 TB of photos (no product for them yet), 20 TB
of home videos, 2 TB of CD music and 1 TB of audiobooks.

| What | Now | At 5x the library |
| --- | --- | --- |
| Search indexes (RAM) | ~20 MB | < 1 GB |
| Artwork and scrub thumbnails, without photos | ~7–25 GB | ~35–125 GB |
| Photo thumbnails | ~50–125 GB | — |
| Fast tier in total | ~300–600 GB for the next 12 months | ~0.5–1 TB |

The fast-tier total adds the databases, the audio transcode cache, the
worker's scratch and download encode-ahead cache, and room to grow, to
the artwork above.

**Recommended:** two mirrored NVMe drives of 1 TB for the fast tier, and
24 GB of RAM for the VM, so that the page cache can hold the grid-size
artwork the warm-up reads beside the server and the worker.
