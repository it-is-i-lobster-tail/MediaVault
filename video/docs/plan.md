# Go video server backend plan

Dec 12, 2026 · Brendon

Build a new Go video server, MediaVault, with Jellyfin's core features but its own design, backend only for now. Its one API is built for a single native SwiftUI app for iOS, iPadOS, macOS and tvOS that comes later; no Jellyfin app or Infuse will connect. Untrusted media is parsed and transcoded in a separate worker pod that has no database, secrets or network, using an NVIDIA GPU. Estimated size of version 1: about 20,000 lines of hand-written Go and about 900 lines of Helm chart, in seven phases, each with a check you can run before the app exists.

Built from Jellyfin's server at main (Dec 11, 2026), the Jellyfin review, and the AudioBookShelf plan, whose libraries, security model, chart and upgrade rules this plan reuses. Line counts are estimates.

## Decided

- **No Jellyfin compatibility (Dec 12).** MediaVault has only its own API. Infuse, Swiftfin and other Jellyfin apps won't work with it.
- **Client (Dec 12).** One native SwiftUI app for iOS, iPadOS, macOS and tvOS, built later. The API is designed for it.
- **Deployment (Dec 12).** A Helm chart.
- **Transcoding (Dec 12).** Built in, with direct play first.
- **GPU (Dec 12).** NVIDIA.
- **Sign-in (Dec 12).** Native OIDC first. Without OIDC, an account signs in with a passkey or a one-time code sent by email. There are no passwords.
- **Player (Dec 12).** AVPlayer, Apple's own player. MediaVault repackages MKV files and DTS or TrueHD audio into HLS on the fly, copying the video, so the app keeps HDR, Dolby Vision, AirPlay, picture in picture and frame-rate matching.
- **Live updates (Dec 12).** Server-sent events (SSE), with no extra Go dependency.

## Goal and non-goals

The goal is a video server you could put behind a reverse proxy without worrying, with one clean API that a SwiftUI app can use on every Apple platform, and nothing in it shaped by Jellyfin.

**In scope for version 1**

- Movie, TV show and YouTube channel libraries: scan, browse, search, filter by genre, year, studio, person, played state and favourite.
- Metadata from Kodi NFO files, yt-dlp info.json files, embedded tags and local artwork. No online lookups.
- Direct play of files AVPlayer can open, HLS repackaging of the rest, and HLS transcoding in software and on NVIDIA.
- Text subtitles as WebVTT tracks inside the HLS stream, which AVPlayer shows natively.
- Resume points, played state, favourites, continue watching, next up and latest additions, synced live between devices.
- Users with per-library access. Sign-in with OIDC, passkeys or emailed codes, and code pairing for Apple TV.
- MediaVault's API, defined in one OpenAPI spec that generates the Go server interface and the Swift client.
- A CLI for admin work and testing: users, libraries, scans, devices, and the test flows below.
- Hardened distroless images and a Helm chart.

**Out of scope for version 1**

- The SwiftUI app itself, and any web app. Admin is the CLI and the admin API until they exist.
- Jellyfin and Infuse compatibility.
- Online metadata (TMDB and others). It comes later as a separate fetcher pod, the only part besides sign-in and email allowed onto the internet.
- Live TV and DVR, plugins, shared watch parties, DLNA and casting other than AirPlay, which the app gets from AVPlayer.
- Trickplay thumbnails, intro and credit detection, HDR tone mapping, burning in image subtitles (PGS), and converting Dolby Vision profile 7 discs.
- Music, books and photos.
- Multiple replicas. SQLite means one writer.

## API for the SwiftUI app

One versioned API at /api/v1, written first as api/video.yaml. oapi-codegen turns it into the Go server interface, and Apple's swift-openapi-generator turns it into the app's typed Swift client, so neither side hand-writes request code. CI builds the generated Swift package on every change, so the spec never drifts into something the app can't use.

| Area | What it covers |
| --- | --- |
| Sign-in | OIDC start and callback, passkey registration and sign-in, email code request and check, Apple TV pairing, refresh, sign-out, the account's devices |
| Home | Continue watching, next up, latest per library, favourites, in one call so the first screen loads in one request |
| Browse | Libraries, items with filters, sort and paging, an item with its seasons, episodes, extras and versions, people, genres, studios, search |
| Artwork | Posters, backdrops, thumbnails and logos at fixed sizes, with an ETag for the app's cache |
| Playback | Start a play session with the device's capabilities; get back a signed URL; report progress, pause and stop |
| User data | Played, unplayed, favourite, resume position |
| Live updates | One event stream per device: progress and played changes from your other devices, library changes, session revoked |
| Admin | Users and their library access, libraries and folders, scans and their reports, devices, server status |

**Built for Apple's player**

- **Capabilities, not profiles.** The app sends a short list taken from AVFoundation: video codecs it can decode, HDR and Dolby Vision support, maximum resolution, audio channels and the current bandwidth limit. One client means a short, typed struct instead of Jellyfin's generic device profiles.
- **Three ways to play.** Direct play for MP4 and MOV files the device can decode. Repackaging into HLS with fMP4 segments for MKV files, copying the video and copying or converting the audio (DTS and TrueHD to E-AC3, keeping surround). Full transcoding only when the video codec, resolution or bitrate doesn't fit.
- **Signed playback URLs.** AVPlayer can't reliably attach a bearer token to every HLS request, so a play session returns URLs signed with an HMAC key, scoped to that session and that item, and expiring when the session ends. No account token ever appears in a URL.
- **Subtitles.** Text subtitles, external or embedded, become WebVTT renditions in the HLS master playlist, so the system subtitle menu, styling and accessibility settings just work. For direct play the app loads the WebVTT track separately.
- **Artwork sizes.** Three sizes per image made at scan time, chosen for phone, iPad and TV screens, so there is no resizing on request.
- **Times and IDs.** Times in milliseconds, IDs as UUIDs, and every list paged with an opaque cursor.

## Architecture

Split by trust. One Go server, MediaVault, holds users, libraries, metadata, progress and the API, and serves direct-play bytes itself. Everything that opens a media file runs in the media worker.

- **mediavault-video.** Core services, the API, signed-URL checks and the CLI.
- **Media worker (mediavault-media).** A second Go binary with ffprobe and ffmpeg. It probes files, extracts subtitles and artwork, makes image sizes, and runs repackaging and transcode jobs. It has read-only media, a size-limited scratch in memory (tmpfs), the NVIDIA GPU, no database, no secrets and no outbound network.
- **Playback flow.** MediaVault decides how a file should play. For HLS it sends the worker a typed job (file, tracks, target codecs, bitrate, start time), and the worker writes segments to its scratch tmpfs. Segment requests go to MediaVault, which checks the signature and fetches them from the worker over the internal network. Stopping playback, or no requests for 60 seconds, ends the job.
- **Later.** The SwiftUI app, optionally a web app, and the metadata fetcher pod.

**Database.** SQLite in WAL mode with sqlc-generated queries. Tables are users, OIDC links, passkeys, email codes, devices and sessions; libraries and folders; media files with probe data and stable file IDs; items (movies, series, seasons, episodes, videos, channels); people, genres and studios; artwork; subtitles; user data; play sessions; and one full-text search index. Migrations are numbered SQL files embedded in the binary.

**Size by part**

| Part | Go lines | Notes |
| --- | --- | --- |
| HLS and transcode jobs | 3,500 | Repackaging, audio conversion, software transcoding, seeking, cleanup, ffmpeg arguments built from typed options |
| Core | 3,000 | Users, devices, libraries, scan framework, user data, events, search, errors and paging |
| Sign-in | 2,500 | OIDC with PKCE, passkeys, email codes, Apple TV pairing, sessions and token rotation |
| API resources | 2,500 | Home, browse, items, people, search, playback, admin |
| Library classifiers | 2,000 | Movies, shows, seasons, episodes, extras, versions, YouTube channels |
| File and folder naming | 1,200 | Titles, years, season and episode numbers, parts, versions |
| Metadata and artwork | 1,200 | NFO, info.json, embedded tags, local art, three sizes per image |
| Playback decision | 1,200 | Direct play, repackage or transcode from the app's capabilities |
| Subtitles | 900 | External file discovery, SRT and ASS to WebVTT, HLS renditions |
| NVIDIA acceleration | 700 | NVDEC decode, NVENC encode, GPU scaling, a capability probe, software fallback |
| CLI | 700 | Admin commands, plus the test client used in every phase |
| Live updates | 300 | Server-sent events per device |
| Signed playback URLs | 300 | HMAC signing, scoping and expiry |
| Total | about 20,000 | Plus about 900 lines of chart and about 1,200 of test tooling |

## Libraries

Six direct runtime dependencies, two maintained by the Go team. Everything else is the standard library.

| Need | Choice | Why |
| --- | --- | --- |
| HTTP routing | net/http ServeMux | Method and path patterns built in |
| SQLite | modernc.org/sqlite | Pure Go, so a static binary with no C toolchain |
| SQL access | database/sql with sqlc | Plain SQL files checked at build time, no ORM |
| OIDC | github.com/coreos/go-oidc/v3 and golang.org/x/oauth2 | ID token checks and the PKCE code exchange |
| Passkeys | github.com/go-webauthn/webauthn | The maintained Go WebAuthn library, kept behind one small package |
| Rate limits | golang.org/x/time/rate | Per IP, per account and per email address |
| Email codes | net/smtp | Standard library, STARTTLS to the configured relay |
| Live updates, NFO, info.json, logs | net/http, encoding/xml, encoding/json, log/slog | Standard library |
| Media | ffprobe and ffmpeg in the worker | No Go media or image library |

sqlc, oapi-codegen, staticcheck and govulncheck are pinned as tool lines in go.mod, so they never enter the binary. Tokens are 32 random bytes stored as SHA-256 hashes, so no JWT library is needed for MediaVault's own tokens.

## Sign-in

No passwords anywhere. Every account signs in with OIDC, a passkey or an emailed code.

- **OIDC (primary).** Authorization code with PKCE, the flow Apple apps run with ASWebAuthenticationSession. Redirects must match an exact list: the app's universal link or custom scheme, and a loopback address for the CLI. Accounts link by the provider's subject claim, never by email. An optional group claim grants admin.
- **Passkeys.** WebAuthn with the server's domain as the relying party. MediaVault serves the apple-app-site-association file that lets the app use passkeys for that domain. Each account can hold several.
- **Email codes.** 8 digits, valid 10 minutes, single use, stored hashed, five tries, and rate limited per address and per IP. The answer is the same whether or not the address has an account. The only outbound connection this adds is to the SMTP relay.
- **Apple TV.** tvOS has no browser for OIDC, so the TV shows a short code that is approved from the app on a phone that is already signed in. MediaVault implements this itself, so it works with any identity provider.
- **Tokens.** Access tokens last 15 minutes. Refresh tokens last 30 days and rotate on every use; reusing an old one revokes the whole session. Signing out, or revoking a device, closes its event stream at once.
- **First admin.** MediaVault prints a one-time setup code to its log, valid 30 minutes, or `mediavault-video user create --admin` with an email address or an OIDC subject.

## Security model

Every weak default found in the Jellyfin review has a fixed answer here, each with a test that fails if it regresses.

| Area | MediaVault | Jellyfin 10.11 |
| --- | --- | --- |
| Route access | Deny by default; a short public list, checked by a test that walks every route | Opt-in attribute per route; 16 media routes open |
| Item IDs | Random UUIDs | MD5 of type and file path |
| Passwords | None: OIDC, passkeys or emailed codes | PBKDF2 passwords, no built-in OIDC or 2FA |
| Tokens | 15-minute access tokens, rotating refresh tokens, revocable per device | Never expire |
| Media URLs | HMAC-signed, scoped to one play session, no account token | api_key accepted on every route |
| Login limits | Per IP, per account and per email with backoff, never disables the account | Lockout disables the account |
| Local network | No special trust; proxy headers trusted only from the ingress address range | Some admin routes trust LAN addresses |
| ffmpeg | Fixed argument list from typed options and allowlists; no request text reaches it | Strings built from request values (three injection CVEs) |
| Files | Served only by ID, opened through os.Root so no path leaves the library | Path checks per handler |
| Plugins and Live TV | None | In-process plugins, Live TV management on for new users |
| Outbound calls | Only the OIDC issuer and SMTP relay | Metadata providers and plugin repository |
| Container | Non-root (UID 65532), distroless, read-only root, no capabilities | Root by default |
| Untrusted media | Opened only in the worker pod: no database, secrets or network | ffmpeg runs beside the database |

**The worker's ffmpeg.** Built from pinned, checksum-verified source with network protocols compiled out, NVENC and NVDEC through nv-codec-headers (no CUDA toolkit in the image), and only the codecs and formats version 1 needs. Paths are passed as file:/absolute/path with -protocol_whitelist file. Each job has a time limit, a scratch quota and a cap on concurrent transcodes.

## Deployment

The chart passes the Kubernetes restricted Pod Security Standard as shipped and uses the suite's shared library chart for the hardened pod template.

- **Pods.** Non-root UID 65532, RuntimeDefault seccomp, no privilege escalation, read-only root filesystem, all capabilities dropped, no service account token.
- **GPU.** The worker requests nvidia.com/gpu through the NVIDIA device plugin and uses the nvidia runtime class, so it never runs privileged. The driver libraries come from the node; the image stays small.
- **Storage.** A ReadWriteOnce volume for MediaVault's database and artwork, media mounted read-only into both pods, and a size-limited emptyDir for transcode scratch.
- **Network.** Default deny. MediaVault accepts traffic from the ingress controller and may reach the worker, DNS, the OIDC issuer and the SMTP relay. The worker accepts traffic only from MediaVault and reaches nothing.
- **Secrets.** The OIDC client secret, the URL-signing key and the SMTP credentials come from existing Kubernetes Secrets, mounted as files.
- **Shape.** MediaVault runs one replica with the Recreate strategy. The worker can scale when transcoding load needs it, within the GPU's limit on concurrent NVENC sessions.
- **Supply chain and upgrades.** Digest-pinned images, cosign signatures, SBOMs, reproducible builds, Renovate for Go toolchain bumps (patch releases within 2 days, feature releases within 4 weeks), govulncheck on every change and nightly, and a weekly build against the next Go release candidate.
- **Resource targets.** Under 40 MB of memory idle for MediaVault, direct play through sendfile so bytes skip Go's memory, GOMEMLIMIT at 90% of the limit. The worker image is about 60 MB without drivers.

## How each phase is checked without the app

- **mediavaultctl, the test client.** The CLI doubles as an end-to-end client. It signs in, browses, starts play sessions, reports progress and listens to the event stream, scripted the way the app will use the API. Each phase adds its flows to a suite that runs in CI against the fixture library.
- **Safari and QuickTime as the player.** Safari and QuickTime Player on a Mac or iPhone play HLS through AVFoundation, the same engine as AVPlayer. Opening a signed playback URL there is a faithful stand-in for the app's player.
- **Apple's HLS tools.** mediastreamvalidator and hlsreport check every playlist and segment MediaVault produces against Apple's rules.
- **The generated Swift client.** CI builds it from the spec on every change.
- **Real sign-in.** mediavaultctl login uses OIDC with a loopback redirect, the way gh does.
- **What waits for the app.** Apple TV playback, Apple TV pairing on a real TV, and passkeys registered from an Apple device are checked once the app exists. Until then they are tested with simulated clients.

## Testing

1. **Fixture library.** A generator makes about 60 short test clips with ffmpeg's test sources: H.264, HEVC and AV1 video, including HDR10 and Dolby Vision profile 8; AAC, AC3, E-AC3, DTS and TrueHD audio; SRT, ASS and PGS subtitles; MP4 and MKV files; movies, shows, extras, multi-version and multi-part files; and a YouTube channel with info.json files.
2. **API tests.** Every route against the OpenAPI spec, with recorded example responses that the Swift client's tests also use.
3. **Playback matrix.** Each fixture clip against a set of Apple device capabilities (iPhone, iPad, Mac, Apple TV HD, Apple TV 4K), checking the decision and running mediastreamvalidator on every HLS result.
4. **Security tests.** An access matrix for every route as anonymous, as a user without access to the library, as a user and as an admin; token rotation and reuse; signed URLs tampered with, expired and replayed on another item; golden tests for every ffmpeg argument list; fuzzing of the naming parser, NFO and info.json readers and the capabilities decoder; a path-escape corpus; email-code guessing limits; a cluster test that the worker can't reach the network, the database or the Kubernetes API.
5. **Sign-in tests.** OIDC against a test identity provider in CI; passkeys with a software authenticator; email codes through a fake SMTP server in the test process.

## Milestones

Seven phases. Sizes are new hand-written Go; tests and generated code are excluded.

**Phase 0: Groundwork (about 1,200 lines of test tooling).** Repository, CLAUDE.md with the dependency and testing rules, CI with the reproducible-build check, the fixture generator, the first draft of api/video.yaml, and the Swift client build.
- Check: two CI builds of an empty server produce identical binaries, and the Swift client package builds from the spec.

**Phase 1: Core, OIDC, scan and browse (about 9,500).** Schema and migrations, OIDC sign-in with refresh tokens, the setup code, the scan framework with movie, show and YouTube classifiers, naming rules, NFO and info.json, the worker for probes and artwork, home, browse, search and admin routes, and the CLI.
- Check: mediavaultctl login signs in through the identity provider; mediavaultctl browses every library, filter and search on the fixture library and on a real library mounted read-only; the scan report finds no misgrouped shows; the access matrix passes; the worker can't reach the network or the database.

**Phase 2: Direct play, repackaging and progress (about 4,000).** Play sessions, signed URLs, direct play with Range and sendfile, HLS repackaging of MKV with audio conversion, WebVTT subtitle renditions, progress, continue watching, next up, and the event stream.
- Check: every MP4 and MKV fixture clip plays with seeking in Safari on a Mac and an iPhone from a signed URL, with its subtitles and audio tracks; mediastreamvalidator passes; progress reported by mediavaultctl on one device shows up live in mediavaultctl's event stream on another.

**Phase 3: Transcoding in software (about 2,500).** The capability-based decision, video transcoding, a bitrate ladder, seeking inside a transcode, and cleanup.
- Check: an AV1 or high-bitrate HEVC clip, played with capabilities that can't take it, transcodes to H.264 that Safari plays and seeks; a bandwidth limit triggers a lower bitrate; no ffmpeg process remains a minute after playback stops; the playback matrix passes.

**Phase 4: NVIDIA (about 700, plus chart options).** NVDEC decoding, NVENC encoding, GPU scaling, a capability probe at start, software fallback, and the GPU settings in the chart.
- Check: a 4K HEVC to 1080p H.264 transcode runs on the GPU faster than real time, two run at once, and the same job falls back to software when the GPU is removed.

**Phase 5: Deployment (about 600 Go, 900 chart).** The two hardened images, the chart with NetworkPolicies and GPU settings, backups with VACUUM INTO, and the upgrade test.
- Check: the chart installs on a kind cluster under the restricted Pod Security Standard, upgrades cleanly from the previous release with the test suite rerun, and the worker is confirmed isolated in the cluster.

**Phase 6: Passkeys, email codes, pairing and watching (about 2,700).** Passkey registration and sign-in with the association file, email codes, Apple TV pairing, a debounced file watcher, and scheduled scans.
- Check: mediavaultctl registers and uses a passkey through a software authenticator; an email code reaches a real mailbox and signs in once and only once; mediavaultctl acting as a TV gets a pairing code that mediavaultctl on a second device approves; a new file appears in the event stream without a manual scan.

**After version 1.** The metadata fetcher pod for TMDB, trickplay thumbnails, HDR tone mapping for SDR screens, PGS subtitle burn-in, Dolby Vision profile 7 conversion, and a web app if wanted.

## Risks

| Risk | What it would look like | Mitigation |
| --- | --- | --- |
| No app to test with | The API looks right in tests but feels wrong once the app is built | Safari and QuickTime as the player, the generated Swift client in CI, and a short API review when app work starts |
| AVPlayer's limits | A file won't play or a track is missing in the app | Repackaging and audio conversion by default, the playback matrix, and mediastreamvalidator on every HLS result |
| Apple TV is untested until the app | Pairing or playback problems found late | Pairing and capabilities tested with simulated clients; the Apple TV 4K capability set in the playback matrix |
| NVIDIA in Kubernetes | Transcodes fall back to software or the pod won't schedule | Device plugin and runtime class, a start-up probe, software fallback, a chart test with and without a GPU |
| NVENC session limits | A third or later transcode fails on a consumer card | A concurrency cap matched to the card, with extra jobs queued or sent to software |
| Email delivery | Codes land in spam or arrive late | Own SMTP relay with SPF and DKIM, and OIDC as the main path |
| Passkey library weight | A vulnerability in one of its indirect modules | govulncheck nightly, and the library kept behind one package so it can be swapped |
| Naming differences | Shows or episodes grouped wrongly | Generated layout tests and the scan report on a real library in phase 1 |
| Starting fresh | Watched history doesn't carry over from Jellyfin | Expected with a clean build |
| Licence and naming | Confusion with Jellyfin | A distinct name; copy behaviour, not code. Jellyfin is GPL-2.0, so any ported code would make the project GPL-2.0 too |
