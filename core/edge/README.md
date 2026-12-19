# core/edge

The contract between the core and its edge node: no I/O, standard library
only. The core (`core/edgecore`) and the edge (`core/edgenode`) both read
these types, so they agree on every value and every byte. The wire specs
are `core/api/edge.yaml` (the link, `/edge/v1`) and `core/api/core.yaml`
(what apps and the console call).

## Policy (`policy.go`)

One JSON document per edge (`EdgePolicy` in both specs), edited by an
admin, with a new `revision` on every change. `DecodePolicy` is strict:
member names must match exactly (no other case), no member may appear
twice at any level, every value must have the specs' type (whole
numbers within int64, no `null`), and nothing may follow the document;
the document is then refused whole. Those misses and `Validate`'s are
reported at once, each naming its field by JSON path
(`services.video.on_miss`, `placements[3].tier`, `$` for the document).
A problem never quotes the document: an unknown member is reported once
at its parent (`services: has an unknown member`), since its name is the
document's text.

Work is bounded: a document over `MaxPolicyBytes` (256 KiB; the largest
legal policy is about 175 KB compact, 233 KB indented by two spaces) is
refused before it is parsed, and a handler reads at most that many bytes
plus one; past 1000 placements the list gets one problem and its other
elements are neither checked nor kept; at most `MaxPolicyProblems` (50)
problems are returned, the last saying there are more.

Rules beyond the enumerations:
- A missing service, and the default policy (`Default`: what a newly
  enrolled edge gets), is `off`; the default also has no placements, so
  enabling an edge alone passes and places nothing.
- `off` takes only `mode`. `web` takes only `mode`, `off` or `pass`.
- `on_miss`, `artwork` and `hot_max_bytes` only under `serve`; `index`
  only with `search: edge`; `upload` not on `podcasts` (feeds).
- `hot_max_bytes` at most `hot.max_bytes`; every number at least 0.
- At most 1000 placements, ids unique, no two placing the same thing in
  the same tier. A placement of a service that is not `serve` is kept
  but holds nothing.
- Defaults (`Policy.Service` fills them in): `search: core`, `index: all`
  (with `search: edge`), `upload: pass`, and under `serve`
  `on_miss: fetch`, `artwork: placed`.

## Keys and MACs (`mac.go`, `labels.go`)

Every MAC is HMAC-SHA-384 truncated to its first 16 bytes (128 bits),
over a domain-separation label (ASCII, no length prefix; `labels.go` holds
them all and a test refuses a repeat or a label that begins another)
followed by the bytes named below. Comparison is constant-time. Keys are
32 bytes, derived by the caller (on the core `vault.Keyring`'s
`CoreTicketKey`, `CoreAudienceTicketKey` and `EdgeTicketKey`; the edge
receives its ticket key at enrolment) and passed in as `vault.Key`, the
one key holder: its bytes sit two pointers deep, so no verb and no shape
prints them (`TestKeysNeverPrinted` checks with `core/secrettest`). An
unset or zeroed key makes nothing and verifies nothing. Every
verification failure is the one error `ErrInvalid`.

## Object ticket (`ticket.go`)

82 bytes, sent as 110 characters of unpadded base64url (RFC 4648 section
5, strict: no padding, no other alphabet). Integers are big-endian.

The text form of a ticket and of a search pass is exactly the base64url
alphabet (`A-Z a-z 0-9 - _`): no padding and no whitespace, CR and LF
included (Go's decoder skips those, so `decodeB64` refuses them first),
and unused trailing bits zero, so each value has one spelling.

| Offset | Size | Field |
| --- | --- | --- |
| 0 | 1 | format version, `0x01` |
| 1 | 1 | bit 7: audience (`0` core, `1` edge); bits 0-6: service (`1` video, `2` music, `3` audiobooks, `4` podcasts) |
| 2 | 16 | blob id (the UUID's 16 bytes) |
| 18 | 16 | sign-in session id |
| 34 | 8 | expiry, unix milliseconds (u64) |
| 42 | 8 | access revision it was minted under (u64) |
| 50 | 16 | edge MAC |
| 66 | 16 | core MAC |

- Edge MAC = MAC(edge key, `"MediaVault edge v1 ticket edge-mac"` ||
  bytes 0-49 || audience id). Core MAC = MAC(core ticket key,
  `"MediaVault edge v1 ticket core-mac"` || bytes 0-49 || audience id).
  The audience id is the audience edge's id (16 bytes), or 16 zero bytes
  for the core; it is not sent: each verifier supplies the id it expects,
  so a ticket for another edge fails its MAC.
- The edge key is the audience edge's ticket key. A core-audience ticket
  uses the core's second ticket key there (derived under another label
  than the core ticket key), so both MACs of it are core-only.
- `VerifyEdge` (on the edge) checks the shape, the edge MAC, that the
  audience is an edge, the expiry and the access revision; it cannot check
  the core MAC, which only the core can make, so a ticket with a valid
  edge MAC and a forged core MAC passes at the edge and fails at the
  core's miss-fetch (`VerifyCore` with the edge's id and key).
- Refused: an expiry at or before now, an expiry more than 24 hours plus
  60 seconds (`MaxClockSkew`) after now, and an access revision older than the verifier's current one (a
  revoked share stops working at once: the client asks the core again). A
  newer access revision than the verifier knows is accepted (an edge that
  has not synced yet).
- Minting (the core, `core/edgecore`'s `Service.Ticket`): only for a
  committed, sound blob the caller may view, after the session is
  checked live; the expiry is the earliest of 24 hours and the access
  set's `ValidUntil` (the earliest share expiry in it); the access
  revision is that set's own (read with its rows in one statement). The
  audience is the edge only for a request through it, for a service in
  `serve` mode whose placements (artwork: its `artwork` setting) cover
  the blob's vault library. `EncodeTicket` refuses an
  expiry outside (now, now + 24 h].
- An object URL is `<base>/o/v1/<ticket>`: under 140 characters for a base
  of up to 23 characters (`https://objects.example`).

Vectors: `testdata/tickets.json` (keys, then each ticket with how it is
checked and whether it is valid; negative cases change each field, the
length, the audience, the key, the time and the access revision).
`go test ./core/edge -run Vectors -update` regenerates both vector files;
the tests fail when a file differs from what the code makes.

## Clocks

A verifier (`VerifyEdge`, `VerifyCore`, `VerifyPass`) accepts an expiry
up to the allowed life plus `MaxClockSkew` (60 seconds) ahead of its own
clock, so a core whose clock is a little ahead of its edge's does not
make fresh tickets and passes invalid there. The encoders keep the plain
life: `EncodeTicket` refuses more than 24 hours, `EncodePass` more than 5
minutes. The policy answer on the link carries the core's time
(`core_time`); the edge reports its clock minus the core's
(`clock_offset_ms`), and the console warns above 30 seconds. The vector
files hold both boundaries: life plus skew is valid, 1 ms more is not.

## Route classes (`routes.go`)

`ServiceOf(method, path, query)` tells the core which class a request
that came through the edge belongs to: a service (`video`, `music`,
`audiobooks`, `podcasts`, `web`), `account`, `audio_shared`, `admin` or
`link`. Admin is decided first, on the cleaned path and regardless of
case: `/admin*` pages, `/api/v1/admin`, `/v1/admin`, `/core/v1/admin`
and `/core/v1/setup/claim`. Admin and link (`/edge/v1`) never pass
through the edge. `/core/v1` and `/.well-known` are account, `/api/v1`
video; `/o/v1/{ticket}` is the service the ticket names (unchecked
here; a malformed one names none and gets the uniform 404);
`/s/v1/{service}/search` is that service; `/v1/search` is its `scope`;
the rest of `/v1` comes from audio.yaml's tags (`routes_audio.go`,
generated by `go test ./core/edge -run TestAudioRoutesFile -update`):
`account` and `downloads` are audio-shared. For an audio-shared request
that came through the edge, the core filters the answer to the audio
services whose mode is not off before it counts, pages or makes cursors,
so nothing of a service that is off shows, not even in a total
(architecture 18.10; MV-189 builds it). Everything else is web. A
test walks every operation of the three specs.

## Search pass (`pass.go`)

Unpadded base64url, at most 16055 bytes (21407 characters). Integers are
big-endian. The app treats it as opaque and sends it only in the body of
`POST /s/v1/{service}/search`; nothing logs it.

| Offset | Size | Field |
| --- | --- | --- |
| 0 | 1 | format version, `0x01` |
| 1 | 1 | service (`1` video, `2` music, `3` audiobooks, `4` podcasts) |
| 2 | 1 | flags: bit 0 = every library of the service; other bits 0 |
| 3 | 16 | sign-in session id |
| 19 | 8 | expiry, unix milliseconds (u64) |
| 27 | 8 | access revision it was minted under (u64) |
| 35 | 2 | L, the number of library ids (u16) |
| 37 | 2 | T, the number of title ids (u16) |
| 39 | 16 L | library ids, strictly ascending |
| 39 + 16 L | 16 T | title ids, strictly ascending |
| end - 16 | 16 | MAC |

- MAC = MAC(the edge's ticket key, `"MediaVault edge v1 search-pass mac"`
  || every byte before the MAC || the edge's id (16 bytes, not sent)).
  Its own label: a ticket never verifies as a pass, nor a pass as a
  ticket.
- Scope: with the flag set, every library of the service the edge
  indexes, and L = T = 0. Otherwise the listed libraries, plus the listed
  titles (title-level shares) from other libraries. Ids ascending without
  repeats give one encoding per scope; `EncodePass` sorts and drops
  repeats, `VerifyPass` refuses anything else. `Scope` maps to
  `shared/search`'s scopes (`All`, library `IDs`, title ids).
- Size: 55 bytes plus 16 per id, at most `MaxPassIDs` (1000) ids in
  all. A larger scope is not minted (`ErrPassTooLarge`): the core answers
  409 `search_scope_too_large` and searches nowhere for that user; there
  is no fallback to the core.
- `VerifyPass(pass, key, edge id, service, access revision, now)` refuses,
  with the one `ErrInvalid`: a bad shape or MAC, another edge, another
  service, an expiry at or before now or more than 5 minutes plus 60
  seconds (`MaxClockSkew`) after now,
  and an access revision older than the edge's current one (the app asks
  the core for a new pass). A newer access revision is accepted.
- Minting (the core): the expiry is the earlier of 5 minutes from now and
  the earliest expiry of a share in the scope; the access revision is
  `core/access`'s global revision at the time.

Vectors: `testdata/passes.json`, beside the ticket vectors: valid passes,
then each field changed, truncated, extended, expired, older revision,
other edge, other service, wrong key, a ticket as a pass, non-canonical
scopes with a valid MAC, the largest scope that fits, and inputs
`EncodePass` must refuse (one id over the limit among them).

## Via (`via.go`)

`WithVia` and `Via` carry one bit on a request's context: it came in
through the edge. The core's HTTP host (`core/httpapi`) sets it once per
request, from `X-MediaVault-Via: edge` sent by a trusted proxy
(`auth.ViaEdge`, the `X-Forwarded-For` trust rule); the core's edge
policy reads it.

`Allows` is the decision for such a request: nil (no active edge) allows
nothing; a path that is not `Clean` (another spelling: `//`, `.`, `..`,
a trailing slash) never passes; admin, link and paths no operation names
(`ClassNone`, an unknown `/v1` path included) never pass; account routes pass while any
service is on, audio-shared ones while any audio service is; a service's
own routes while it is not off, and its search on the core only while
its `search` is `core`. `ServiceOf` classifies on the raw path by
`HandlerOf`, the function the one server dispatches with, so a class
always names the handler that answers. `core/edgecore.Enforce` applies
it in front of the whole server, once, and puts the active edge's `Entry` (policy and
objects URL) on the context of what it lets through. `ServiceAvailable`
is what a route spanning audio services filters its rows with, and
`MayCoreStream` is false for every request through the edge.
