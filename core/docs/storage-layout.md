# Storage layout

Which directories the MediaVault server (`mediavault`, or `mediavault-video` for
video alone) and the media worker (`mediavault-media`) write, and which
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
| Video data directory | `MEDIAVAULT_DATA_DIR` | The SQLite database (`mediavault.db` and its `-wal`/`-shm` files), the keys (`auth.key`, `url-signing.key`), artwork (`artwork/`, three sizes per image) and the subtitle cache (`subtitles/`). | fast |
| PostgreSQL's data | `MEDIAVAULT_DATABASE=postgres` | The same tables, on the database server's own storage. | fast |
| Audio state | `state_dir` | The audio side's lock, module state and its artwork cache (`artwork/`, four sizes per image). | fast |
| Audio exchange | `exchange_dir` | Library manifests the indexer publishes, imported once a minute. | fast |
| Audio scratch | `scratch_dir` | Short-lived temporary files (artwork being resized). | fast |
| Audio transcode cache | `transcode.cache_dir` | Transcoded representations, capped by `transcode.cache_max_bytes`, rebuilt on demand. | fast |
| Worker scratch | `MEDIAVAULT_MEDIA_SCRATCH` (`<dir>/mediavault-media`) | HLS segments being repackaged or transcoded, and the download encode-ahead cache (`MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES`). Emptied at start-up. | fast |
| Video media roots | `MEDIAVAULT_MEDIA_ROOTS` | The films, series and videos; read-only to both processes. | cold |
| Audio libraries | `libraries`, `library_roots` | Music and audiobooks; read-only. | cold |
| Podcast store | `podcasts.store` (with `podcasts.staging`, `podcasts.reports`, `podcasts.requests`) | Imported podcast audio by digest, and the collector's hand-over directories. | cold |
| Backups | `mediavault-video backup --out DIR` | Verified SQLite copies of the database and its keys. | cold |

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
duration. Its byte budget is `MEDIAVAULT_VIDEO_ARTWORK_WARM_BYTES` for video and
`artwork_warm_bytes` in the audio configuration file for audio (2 GiB
each by default; `0` turns it off). The code is `shared/warmcache`; the
layout log is `shared/storagelayout`.

## Sizing

These are estimates, not measurements, except search's (measured below):
they follow from the library below and typical image and index sizes,
and should be checked against a real server once it holds the library.

The library today: about 2 TB of photos (no product for them yet), 20 TB
of home videos, 2 TB of CD music and 1 TB of audiobooks.

| What | Now | At 5x the library |
| --- | --- | --- |
| Search indexes (RAM) | ~20 MB | < 1 GB; measured: 170 MB held, under 300 MB at the peak of a start-up build (below) |
| Artwork and scrub thumbnails, without photos | ~7–25 GB | ~35–125 GB |
| Photo thumbnails | ~50–125 GB | — |
| Fast tier in total | ~300–600 GB for the next 12 months | ~0.5–1 TB |

The fast-tier total adds the databases, the audio transcode cache, the
worker's scratch and download encode-ahead cache, and room to grow, to
the artwork above.

### Search, measured

`TestSearchScale` (`core/cmd/mediavault`; `MEDIAVAULT_SCALE=1 go test -run
TestSearchScale -timeout 2h ./core/cmd/mediavault/`, with
`MEDIAVAULT_TEST_POSTGRES_URL` for PostgreSQL) fills a database with five
times the library above by item count (375,000 tracks in 30,000 albums by
12,000 artists, 400 genres; 10,000 books; 200,000 video items: 30,000
films, 4,000 series, 16,000 seasons, 130,000 episodes, 1,000 channels,
19,000 videos, and 80,000 people with 600,000 credits; 2,000 podcast shows
with 100,000 episodes), starts the one server on it and searches through
the HTTP handlers, signed in, one request at a time: 200 requests per
product and kind of query (a three-letter prefix of a word, three
consecutive words, one word of five letters or more with two letters
swapped), drawn from the documents' own text, whose words follow a
Zipf-like spread. Measured on a shared VM with 4 vCPUs (Intel Xeon
2.30 GHz) and 15 GB of RAM, Go 1.27.5, Dec 2026, PostgreSQL 18 in a
container on the same VM: these are measurements of this machine, not
targets.

| Index | Documents | Index bytes | Build, SQLite | Build, PostgreSQL |
| --- | --- | --- | --- | --- |
| video | 264,000 | 90.5 MB | 7.8 s | 9.1 s |
| music | 417,400 | 58.1 MB | 5.3 s | 4.2 s |
| audiobooks | 10,000 | 2.5 MB | 0.13 s | 0.21 s |
| podcasts | 102,000 | 16.6 MB | 0.85 s | 0.66 s |

The four build in parallel at start-up: all were ready 7.8 s (SQLite) and
9.1 s (PostgreSQL) after start, and searches answer `503 preparing` until
then. The Go heap the server holds once they are built is 170 MB above
what it held before start (on both databases); its peak during the builds
was 250–285 MB. A rebuild or a delta merge briefly holds a second copy of
one index (at most video's 90 MB).

Latency of whole requests (p50 / p95 / p99, milliseconds):

| Product | Query | SQLite | PostgreSQL |
| --- | --- | --- | --- |
| video | prefix | 3.2 / 6.9 / 8.7 | 5.1 / 10.3 / 11.9 |
| video | 3 words | 2.1 / 8.8 / 14.3 | 2.5 / 10.0 / 13.0 |
| video | typo | 2.2 / 4.4 / 7.9 | 3.0 / 5.2 / 10.3 |
| music | prefix | 6.0 / 11.8 / 16.4 | 8.8 / 15.0 / 20.2 |
| music | 3 words | 2.6 / 7.9 / 11.5 | 4.4 / 9.9 / 16.2 |
| music | typo | 4.5 / 7.3 / 9.1 | 7.5 / 12.0 / 14.4 |
| audiobooks | prefix | 1.4 / 2.0 / 3.7 | 2.3 / 3.9 / 5.5 |
| audiobooks | 3 words | 1.2 / 1.7 / 2.4 | 2.1 / 3.5 / 5.2 |
| audiobooks | typo | 1.4 / 2.2 / 3.3 | 2.5 / 3.7 / 5.1 |
| podcasts | prefix | 1.8 / 2.5 / 3.1 | 3.6 / 5.7 / 7.6 |
| podcasts | 3 words | 1.4 / 2.5 / 3.3 | 2.1 / 4.6 / 5.5 |
| podcasts | typo | 1.7 / 2.5 / 3.4 | 3.3 / 5.7 / 6.8 |

Most of a request is loading the hits from the database under the
caller's access, not the index: for music the index's own answer took
0.5 ms at the median and 3.9 ms at p95. The slowest are short prefixes of
the most common words, whose postings are the longest.

Repeated runs differ by up to about 20% on this shared machine.

**Memory.** Search needs about 170 MB of heap at five times the library
and about 300 MB while indexes build. The whole test process (the server
and the test's own leftovers) used 340–390 MB of memory (RSS), its Go
runtime 320–345 MB. The server's `GOMEMLIMIT` of about 2 GiB and a memory
limit of at least 2 GiB leave room for search many times over.

**Recommended:** two mirrored NVMe drives of 1 TB for the fast tier, and
24 GB of RAM for the VM, so that the page cache can hold the grid-size
artwork the warm-up reads beside the server and the worker.
