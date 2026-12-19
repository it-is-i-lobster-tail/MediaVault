# Storage layout

Which directories the MediaVault server (`mediavault`, or `mediavault-video` for
video alone) and the media worker (`mediavault-media`) write, and which
storage tier each belongs on. Volumes and claims are the deployment's
business; this page says what they should be backed by.

- **Fast**: NVMe or SSD. Small files read at random while a client waits
  (thumbnails filling a grid, database pages, subtitle cues). The
  worker's scratch is not on a disk at all: it is a tmpfs (memory).
- **Cold**: spinning disks or a NAS. Large files read in long runs, and
  copies nobody waits on.

## Directories

| Directory | Setting | Holds | Tier |
| --- | --- | --- | --- |
| Video data directory | `MEDIAVAULT_DATA_DIR` | The SQLite database (`mediavault.db` and its `-wal`/`-shm` files), artwork (`artwork/`, three sizes per image) and the subtitle cache (`subtitles/`). | fast |
| Object store | `MEDIAVAULT_STORE=fs`: `MEDIAVAULT_STORE_DIR`; `s3`: the bucket `MEDIAVAULT_S3_BUCKET` | Encrypted objects (`b/`), each library key wrapped under the root key (`k/<library>/<generation>`), and `health/ready`, written by the start-up check. Not inside the data directory; not writable by group or others. | cold |
| PostgreSQL's data | `MEDIAVAULT_DATABASE=postgres` | The same tables, on the database server's own storage. | fast |
| Audio state | `state_dir` | The audio side's lock, module state and its artwork cache (`artwork/`, four sizes per image). | fast |
| Audio exchange | `exchange_dir` | Library manifests the indexer publishes, imported once a minute. | fast |
| Audio scratch | `scratch_dir` | Short-lived temporary files (artwork being resized). | fast |
| Audio transcode cache | `transcode.cache_dir` | Transcoded representations, capped by `transcode.cache_max_bytes`, rebuilt on demand. | fast |
| Worker scratch | `MEDIAVAULT_MEDIA_SCRATCH` (`<dir>/mediavault-media`) | HLS segments being repackaged or transcoded, and the download encode-ahead cache (`MEDIAVAULT_MEDIA_DOWNLOAD_CACHE_BYTES`). Plaintext media, so always a tmpfs (the worker refuses anything else), sized in memory: the HLS total plus the cache plus 512 MiB. Emptied at start-up. | memory |
| Video media roots | `MEDIAVAULT_MEDIA_ROOTS` | The films, series and videos; read-only to both processes. | cold |
| Audio libraries | `libraries`, `library_roots` | Music and audiobooks; read-only. | cold |
| Podcast store | `podcasts.store` (with `podcasts.staging`, `podcasts.reports`, `podcasts.requests`) | Imported podcast audio by digest, and the collector's hand-over directories. | cold |

The artwork and the caches need no backup: a scan or a request rebuilds
them. A fast directory lost to a failed drive costs a rebuild, not data,
except the database and the keys, which is why the fast tier is
mirrored. Back up Postgres your usual way; MediaVault has no backup
command.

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

The server also checks the object store before it serves: it puts,
reads back and deletes a canary object under `health/`, and writes
`health/ready`. It logs one line with the store's kind and the result;
a failure stops start-up with one line naming the setting at fault (the
access or secret key file, the bucket, the region, or the endpoint, with
the clock skew when the store refused the time). Then it writes any
library key object (`k/`) the store lacks. MediaVault never sets bucket
lifecycle rules: the blob sweep's daily pass, which also runs at
start-up, aborts on S3 its own multipart uploads (objects over 16 MiB go
up in parts) left unfinished for more than a day, and a failure there
only shows in the pass's log line. Its
readiness check heads `health/ready`, remembering the answer for two
seconds, so a store that went away or lost its objects reads as not
ready within a few seconds.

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

The fast-tier total adds the databases, the audio transcode cache and
room to grow to the artwork above. The worker's scratch and download
encode-ahead cache are memory, not disk, and are not in it.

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

### Search, real data

`TestRealLibrary` (`music/realdata_test.go`) imports a real music library
through the real path (`mediavault-catalog-indexer` probing every file
with ffprobe, then the music import) and measures it; its doc comment
says how to run it. Measured in Dec 2026 at commit 4f4e1d7 (the rename
since changes no behaviour) on a shared VM with 4 vCPUs (Intel Xeon
2.10 GHz) and 15 GB of RAM, PostgreSQL 18.7 in a container on the same
VM, one run each.

The library: the Free Music Archive's `fma_medium` set (25,000 MP3s,
23.8 GB, with their uploaders' ID3 tags; Creative Commons licences,
about 4% public domain) laid out as `Artist/Album/NN Title.mp3` from
the set's own metadata, with a COCO 2017 photo as each album's
`cover.jpg` (5,000 photos, so the last 2,495 albums reuse one). The 1, 5
and 10 GB libraries are whole albums taken in a fixed shuffled order, each
inside the next. 15 files were refused as malformed media.

| Library | Tracks | Albums | Artists | Index documents | Indexer scan | First import | Catalog part, SQLite / PostgreSQL | Database, SQLite / PostgreSQL |
| --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 GB | 967 | 267 | 326 | 1,646 | 43 s | 69 s | 1.4 s / 4.1 s | 3.6 MB / 8.3 MB |
| 5 GB | 4,813 | 1,219 | 1,473 | 7,704 | 3.6 min | 5.9 min | 8.3 s / 20 s | 13 MB / 27 MB |
| 10 GB | 9,617 | 2,208 | 2,680 | 14,802 | 7.1 min | 11.2 min | 17 s / 39 s | 24 MB / 50 MB |
| 25 GB | 24,985 | 5,326 | 5,960 | 36,779 | 18.3 min | 19.4 min | 43 s / 116 s | 60 MB / 123 MB |

The first import is the same on both databases: it is almost all
artwork. Every new cover is resized to four sizes by ffmpeg, one cover
at a time, about 0.23 s each, and this happens before the catalog is
written, so a new library shows nothing until its last cover is done
(19 minutes for 5,000 covers here). The catalog part is the same import
with every cover already cached.

| Library | Index bytes | Heap the index adds | Index build at a restart, SQLite / PostgreSQL | Artwork cached (grid sizes) | Warm-up from a cold page cache |
| --- | --- | --- | --- | --- | --- |
| 1 GB | 0.4 MB | 0.5 MB | 0.02 s / 0.04 s | 54 MB (8 MB) | 556 files, 0.9 s |
| 5 GB | 1.6 MB | 1.8 MB | 0.07 s / 0.5 s | 291 MB (42 MB) | 2,914 files, 4.5 s |
| 10 GB | 3.0 MB | 3.2 MB | 0.12 s / 1.8 s | 573 MB (83 MB) | 5,744 files, 8.6 s |
| 25 GB | 7.1 MB | 7.3 MB | 0.30 s / 1.0 s | 994 MB (143 MB) | 10,000 files, 14 s |

The warm-up reads the 96 and 300 sizes only; its pace is mostly its
1 ms pause between files. The whole test process peaked at 176 MB of
memory (RSS) at 25 GB.

Search latency at 25 GB, whole requests through `GET /v1/search` signed
in, 400 requests per kind of query drawn from the library's own titles,
albums and artists (p50 / p95 / p99, milliseconds). 99–100% of them
found something.

| Query | SQLite | PostgreSQL, right after the import | PostgreSQL after `ANALYZE` | The index alone, p99 |
| --- | --- | --- | --- | --- |
| prefix (3 letters) | 1.6 / 2.0 / 2.9 | 18.5 / 23.2 / 25.4 | 3.5 / 6.8 / 8.9 | 0.52 |
| one word | 1.4 / 1.9 / 2.7 | 18.9 / 22.9 / 24.2 | 2.9 / 4.3 / 5.5 | 0.42 |
| two words | 0.9 / 1.7 / 2.0 | 14.4 / 23.1 / 24.7 | 2.2 / 3.9 / 4.8 | 0.47 |
| three words | 0.8 / 1.8 / 2.1 | 9.2 / 21.4 / 23.4 | 2.1 / 4.0 / 5.2 | 0.43 |
| typo | 1.2 / 1.8 / 2.2 | 13.8 / 21.1 / 22.8 | 2.6 / 4.1 / 5.0 | 0.26 |

On SQLite every size answered within 3.3 ms at p99. On PostgreSQL right
after an import, latency grows with the library (p99 up to 10, 11, 13
and 25 ms from 1 to 25 GB): a fresh import leaves the planner without
statistics, so it loads the track hits through the library index
(`music_tracks_by_library`) and filters every track of the library by
id, 24,970 rows thrown away per search at 25 GB, instead of fetching
them by primary key. `ANALYZE`, or autovacuum's next pass over the
tables, gives the plan back; the start-up index build after an import
varied between 1 and 22 s on PostgreSQL for the same reason.
