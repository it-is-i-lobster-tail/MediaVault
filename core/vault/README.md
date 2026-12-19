# core/vault

The encrypted object format of MediaVault ("MVOB v1") and the key wraps
that keep its keys ("MVWK v1"). Standard library only; it imports nothing
else from MediaVault.

**This README is the byte-level specification.** Other platforms
implement it, and the vectors in `testdata/vectors` are its test. It
replaces Appendix A.1 of the crypto gap report (`gap/crypto-keys.md`)
wherever the two differ:

| | Appendix A.1 | This specification |
| --- | --- | --- |
| Context | `lp(scope) || lp(object_id) || u64be(version) || lp(kind)` | `lp(blob_id) || lp(kind)` |
| Preamble | 48-byte header, chunks at 48 | 48-byte header and 80-byte key block, chunks at 128 |
| DEK wrap AD | label, `ctx`, `u64be(kek_generation)` | label, `lp(blob_id)`, raw 16-byte library id, `u32be(kek_generation)`; kind is not bound |
| KEK wrap AD | label, `lp(library_id)`, `u64be(generation)`, `lp(kind)`, root key id | label, raw 16-byte library id, `u32be(generation)`, root key id |
| Generations | u64 | u32 everywhere |
| Other keys | library metadata key, device secrets, session keys | none: every object has its own DEK |

Notation: `||` is concatenation; `u32be`/`u64be` are big-endian unsigned
integers of 4 and 8 bytes; `lp(s)` is one byte holding `len(s)` followed by
the bytes of `s`; `HKDF` is HKDF-SHA384 (RFC 5869) with the given secret,
salt, info and output length; `GCM-Seal(k, nonce, p, ad)` is AES-256-GCM
returning ciphertext then the 16-byte tag.

## Keys

Every object has its own random 32-byte DEK, and **one DEK seals exactly
one object**. `NewWriter` takes the library KEK, library id, KEK
generation and context; it draws the DEK and the salt itself, wraps the
DEK and returns the key block, whose wrapped DEK and generation the
catalog stores. No exported function takes a DEK or a salt for writing,
so neither can be reused or paired with a key block that wraps another
key. A reader that needs the DEK unwraps it from the catalog
(`UnwrapDEK`). A KEK is stored wrapped under the root wrapping key the
keyring derives.

Keys are `vault.Key`. Its bytes sit two pointers deep, so fmt (any verb,
`%p` included), slog and encoding/json show at most an address for a Key
or for any struct holding one. The rule holds for every type here that
holds a secret or plaintext (`Key`, `Keyring`, `Writer`, `Reader`): the
bytes sit at least two pointers from the value, because fmt's bad-verb
path (a verb wrong for a pointer, such as `%s`) prints a pointer's target
again with methods off, following one pointer, and a value in an
unexported field has no methods called at all; a `[redacted]` method
alone is not enough. `core/secrettest` checks every shape and verb. The
zero Key and a zeroed one are refused
by every function that takes a key, with an error that is not `ErrAuth`.

## Object layout

| Offset | Size | Field | v1 value |
| --- | --- | --- | --- |
| 0 | 4 | magic | `4D 56 4F 42` ("MVOB") |
| 4 | 1 | format version | `01` |
| 5 | 2 | suite (u16be) | `00 01`: AES-256-GCM, HKDF-SHA384 |
| 7 | 1 | chunk_log2 | `10` (16: 65 536 plaintext bytes per chunk) |
| 8 | 1 | window_log2 | `0A` (10: 1024 chunks, 64 MiB, per window key) |
| 9 | 7 | reserved | zero |
| 16 | 32 | salt | 32 random bytes, fresh for every encryption |
| 48 | 16 | library id | the library's UUID, 16 raw bytes |
| 64 | 4 | KEK generation | u32be |
| 68 | 60 | wrapped DEK | MVWK v1 of the DEK (below): nonce 12, ciphertext 32, tag 16 |
| 128 | | chunks | `sealed_0 || ... || sealed_{n-1}` |

Bytes 0..47 are the header, 48..127 the key block, 0..127 the preamble.
A v1 reader refuses any header whose first 16 bytes differ from
`4D564F42 01 0001 10 0A 00000000000000`. Those 16 bytes are also part of
every window key's info, so a reader that skipped the check would still
fail to open a chunk.

**The key block (bytes 48..127) is not covered by any chunk tag.** It is
authenticated only through the DEK wrap: the wrapped DEK's GCM tag, with
the blob id, library id and KEK generation in its associated data (see
Key wraps), so a changed byte anywhere in the block makes the unwrap
fail. Normal reads take the DEK from the catalog and skip the key block
entirely: a changed key block does not stop a normal read. The block is
for a recovery tool that has the object but not the catalog.

The salt is drawn by the writer on every encryption; no API takes a
caller's salt or continues sealing under an existing header. The vectors
fix the salt (and the DEK) through an unexported constructor that only
the tests call; an implementation elsewhere needs a test-only way to do
the same, and nothing more.

The object does not record its kind, and the window keys depend on it. A
recovery tool without the catalog row tries the short list of kinds the
catalog uses; a wrong kind fails to open the first chunk.

## Context

`ctx = lp(blob_id) || lp(kind)`. Both are 1..255 bytes of printable ASCII
without spaces (0x21..0x7E). Blobs are immutable, so there is no version.
A blob id or kind outside that rule is a caller error, reported by the
writer, the reader and the DEK wraps before any I/O, never `ErrAuth`.

## Window keys

`WK_w = HKDF(secret = DEK, salt = header[16:48], info = "MVOB v1 window" ||
00 || header[0:16] || ctx || u64be(w), 32)`.

## Chunks

Plaintext length `L` (0 ≤ L ≤ 2^40), `C = 65536`,
`n = max(1, ceil(L / C))`. Chunk `i` holds plaintext bytes
`[i*C, min((i+1)*C, L))`. When `L > 0` the last chunk is not empty (a
length that is a multiple of `C` ends in a full final chunk); `L = 0` is
one empty final chunk.

- window `w(i) = i >> 10`
- `nonce_i = 00 00 00 || u64be(i) || flag`, `flag = 01` for `i = n-1`,
  else `00` (12 bytes)
- `sealed_i = GCM-Seal(WK_w(i), nonce_i, P_i, ad = empty)`, `len(P_i) + 16`
  bytes

## Sizes and ranges

`F = C + 16 = 65552`. Object size `Z = 128 + L + 16n`.

Inverse (`PlaintextSize`): `body = Z - 128`, `n = ceil(body / F)`,
`last = body - (n-1)F`; a size is valid iff `body ≥ 16` and, when
`n > 1`, `last ≥ 17`; then `L = body - 16n`, which must be at most
2^40.

Plaintext bytes `[off, off+len)` need chunks `i0 = off >> 16` through
`i1 = (off+len-1) >> 16`, which are ciphertext bytes from `128 + i0*F`
up to but not including `128 + i1*F + len(sealed_i1)` (`SpanOf`).

## Reading

A reader takes `L` from the catalog, never from the object, and refuses
the object unless its size is exactly `Z(L)`. It opens chunk `i` with
`flag = 01` exactly when `i = n-1` for that `n`; so an object cut at a
chunk boundary, extended, or ended by an empty chunk after a full one
fails. It verifies a chunk's tag before releasing any of its bytes. For
`L = 0` it opens the one empty final chunk when the object is opened, so
a wrong key, context or tag is refused for empty objects too.

`vault.ErrAuth`, one error value, is returned for: a size other than
`Z(L)`; a header a v1 reader refuses; a source that ends before the size
it was opened with (a short read); a chunk or a wrapped key that does
not open; a wrapped key that is not 60 bytes. Caller errors are errors
of their own, never `ErrAuth`, reported before any I/O: a blob id or kind
that is not 1..255 bytes of printable ASCII without spaces, `L` outside
0..2^40, a zero or zeroed key, a negative offset. An I/O error from the
source's `ReadAt` other than a short read is returned as it is (wrapped
with context; `errors.Is` finds it), never as `ErrAuth`, so an outage is
not mistaken for tampering. A read that fails returns the bytes of the
chunks before the failing one, all authenticated.

## Key wraps (MVWK v1)

`wrapped = nonce || GCM-Seal(wrapping key, nonce, key, ad)`, 60 bytes.
Whoever wraps draws `nonce` as 12 random bytes; a reader takes it from
the first 12 bytes and never produces one. The vectors fix it only so
they are reproducible.

| Use | Wrapping key | AD |
| --- | --- | --- |
| DEK | library KEK | `"MVWK v1 dek" || 00 || lp(blob_id) || library_id (16) || u32be(kek_generation)` |
| KEK | root wrapping key | `"MVWK v1 library" || 00 || library_id (16) || u32be(generation) || root_key_id (16)` |

`blob_id` follows the context rule; `library_id` is the UUID's 16 raw
bytes; `root_key_id` is the 16-byte id the keyring gives the root key.

## Key file and keyring

`MEDIAVAULT_KEY_FILE` names the key file, which `mediavault keys init
--out PATH` creates (mode 0600, never over an existing file; the Compose
setup service and the kind test write the same format with openssl and
urandom). `serve` requires it and reads it once at start; no other
package reads it, and nothing keeps a key in the data directory or the
database. It is text,
LF line ends (the last line too), at most 64 KiB:

```
mediavault-keyfile v1
root <base64url without padding, 32 bytes>
root <an older root, kept so its wraps still open>
server <base64url without padding, 32 bytes>
```

At least one `root` line, the first current; exactly one `server` line; no
other line type, no empty line, one space after the type. The server
refuses the file unless it is a regular file owned by the server's user
or root, with no permission bit outside 0640 (so 0600, 0400, 0640 or
0440: a Kubernetes Secret is mounted 0440 root:fsGroup), outside the
data directory and every media root once symbolic links are resolved.
The place check is by path, so it cannot see a hard link from outside the
data directory to a file inside it. A FIFO or device is refused without
blocking. A key of 32 zero bytes is refused. No error repeats a line.

### Rotating the root key

The root key wraps every library's key (KEK); rotating it rewraps the
KEKs and re-encrypts nothing else. The server line stays as it is (a new
one would void codes, URLs and cursors).

1. Write a new key file: the header, a new `root` line (32 bytes from a
   CSPRNG, base64url without padding; `mediavault keys init --out NEW`
   makes one, of which take the `root` line), then the old file's `root`
   line(s), then its `server` line. The first root line is the current one.
2. Stop the server (an `fs` store belongs to one process), point
   `MEDIAVAULT_KEY_FILE` at the new file and run `mediavault keys
   rotate-root` with the server's database and store settings. It
   rewraps every KEK under the new root in short transactions
   (`--batch N` a transaction, 100 by default), rewrites each `k/` object
   after its commit, and prints, per older root, how many keys were under
   it and how many are left (counts only: a root key's id is derived from
   the key, so it is not printed). It succeeds only when none are left;
   run it again after a stop part-way, which is always safe.
3. Start the server on the new file. Once rotate-root has reported none
   left, delete the old `root` line, keep the old file's backup as long
   as backups of the database it opens, and restart. A key file lacking
   a root that some KEK is still wrapped under stops start-up.

Every derivation is `HKDF(secret, salt = empty, info, length)`:

| From | Info | Length | Use |
| --- | --- | --- | --- |
| root `R` | `"MV root v1 id"` | 16 | root key id, bound into KEK wraps |
| root `R` | `"MV root v1 library-wrap"` | 32 | wraps library KEKs |
| server `V` | `"MV server v1 auth-codes"` | 32 | email and pairing code HMAC |
| server `V` | `"MV server v1 url-signing"` | 32 | play and download URLs |
| server `V` | `"MV server v1 sync-cursor"` | 32 | sync cursors |
| server `V` | `"MV server v1 ticket-core"` | 32 | the core-only MAC every ticket has |
| server `V` | `"MV server v1 ticket-core-audience"` | 32 | a core-audience ticket's other MAC (core only) |
| server `V` | `"MV server v1 ticket-edge" || 00 || lp(edge_id)` | 32 | an edge-audience ticket's other MAC, shared with that edge |

The labels live in `keyring.go` alone, with a test that no two are equal.
A new `server` line changes every server-derived key at once: outstanding
email and pairing codes, play and download URLs, sync cursors and
tickets stop verifying (by design; clients start again).
Derived keys are `Key` values; `Key.MAC(hash, msg)` returns an HMAC tag
under one, and no keyed object (an `hmac` hash, whose pads give the key
away when printed) leaves the package.

## Test vectors

`testdata/vectors/*.json`, bytes as lowercase hex. `go test
./core/vault -run TestVectors -update` rewrites them; without `-update`
the test fails if any byte would change. Plaintexts are either `{"hex":
...}` or `{"pattern": "mv1", "length": N}`, where byte `i` is
`(i*31 + 7) mod 256`.

- `object.json`: inputs `dek`, `salt`, `blob_id`, `kind`, `library_id`,
  `kek_generation`, `wrapped_dek`, `plaintext`; expected `context`,
  `header`, `window_keys` (every window used), `ciphertext_size`,
  `ciphertext_sha384`, `ciphertext` (objects up to 4096 bytes), and
  `ranges` (`off`, `n`, `first_chunk`, `last_chunk`, `cipher_off`,
  `cipher_len`). The salt is fixed, so an implementation needs a
  test-only way to pass one in. Every `wrapped_dek` is the DEK wrapped
  under the KEK of `wrap.json`'s first case with nonce `c0c1...cb`.
- `object-negative.json`: the object named by `base`, then `edits` in
  order (`flip` byte `offset` with `mask`; `truncate` to `size`;
  `append` `hex`; `swap` `len` bytes at `a` and `b`; `splice` `len`
  bytes from offset `src` of object `from` to `offset`, growing the
  object if needed), then a reader opened with the overrides
  (`plaintext_length`, `blob_id`, `kind`, `dek`) reading `read_n` bytes
  at `read_off`. `expect` is `auth` (the open or the read fails) or `ok`
  (the bytes are the base plaintext's). An empty object's one chunk is
  opened when the reader is opened, so its `auth` cases fail at the
  open, before any read.
- `keyfile.json` (Go only): key file `text` that must parse (`ok`, with
  the roots' `root_key_ids`, the current first) or be `refused`.
- `derive.json`: every derivation above for fixed roots and a fixed server
  secret.
- `wrap.json`: `ok` cases wrap `key` under `wrapping_key` with `nonce`
  to `ad` and `wrapped`; `auth` cases unwrap `wrapped` with the given
  fields and must fail.
