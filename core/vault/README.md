# core/vault

The encrypted object format of MediaVault ("MVOB v1") and the key wraps
that keep its keys ("MVWK v1"). Standard library only; it imports nothing
else from MediaVault. This file is the specification other platforms
implement; the vectors in `testdata/vectors` are its test.

Notation: `||` is concatenation; `u32be`/`u64be` are big-endian unsigned
integers of 4 and 8 bytes; `lp(s)` is one byte holding `len(s)` followed by
the bytes of `s`; `HKDF` is HKDF-SHA384 (RFC 5869) with the given secret,
salt, info and output length; `GCM-Seal(k, nonce, p, ad)` is AES-256-GCM
returning ciphertext then the 16-byte tag.

## Keys

Every object has its own random 32-byte DEK. A DEK is stored wrapped under
its library's KEK of some generation; a KEK is stored wrapped under the
root wrapping key the keyring derives. Keys are `vault.Key`, which prints
`[redacted]` in every format.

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
caller's salt or continues sealing under an existing header (the vectors
fix it through an unexported constructor used only by tests).

## Context

`ctx = lp(blob_id) || lp(kind)`. Both are 1..255 bytes of printable ASCII
without spaces (0x21..0x7E). Blobs are immutable, so there is no version.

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
fails. It verifies a chunk's tag before releasing any of its bytes.
Every one of these failures, a refused header included, is the one error
`vault.ErrAuth`.

## Key wraps (MVWK v1)

`wrapped = nonce || GCM-Seal(wrapping key, nonce, key, ad)`, 60 bytes,
`nonce` 12 random bytes.

| Use | Wrapping key | AD |
| --- | --- | --- |
| DEK | library KEK | `"MVWK v1 dek" || 00 || lp(blob_id) || library_id (16) || u32be(kek_generation)` |
| KEK | root wrapping key | `"MVWK v1 library" || 00 || library_id (16) || u32be(generation) || root_key_id (16)` |

`blob_id` follows the context rule; `library_id` is the UUID's 16 raw
bytes; `root_key_id` is the 16-byte id the keyring gives the root key.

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
  (the bytes are the base plaintext's).
- `wrap.json`: `ok` cases wrap `key` under `wrapping_key` with `nonce`
  to `ad` and `wrapped`; `auth` cases unwrap `wrapped` with the given
  fields and must fail.
