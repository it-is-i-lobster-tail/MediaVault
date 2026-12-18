# s3spike (MV-19)

A test tool, not part of the server. It checks an S3-compatible store
behind the front door with three clients:

| `-impl` | Client |
| --- | --- |
| `light` | `core/objectstore`, MediaVault's own client (standard library only) |
| `sdk` | aws-sdk-go-v2 with its default checksums (CRC32 on uploads) |
| `sdk-required` | aws-sdk-go-v2 with checksums only where S3 requires them |

This directory is its own Go module, so aws-sdk-go-v2 is not a MediaVault
dependency. `go build ./...` at the repository root does not build it.

## What it checks

`-test functional` runs 11 checks per client: put, head, range read and
delete; an awkward key (spaces, `ü`, `+`, `%`, `?`, `#`) round trip; list
pagination; a missing key is an error; a three-part presigned multipart
upload with a read across a part boundary; listing and aborting an upload;
completing with a wrong ETag fails; a presigned URL cannot be reused for
another part; setting the abort-incomplete-uploads lifecycle rule; and two
checks of the store itself (an expired presigned URL and a wrong secret are
refused).

`-test upload` sends one large object as a multipart upload, by presigned
URLs (`-mode presign`, as an app would) or by `UploadPart` (`-mode direct`,
as the server would), then downloads it and compares SHA-256. The data is a
seeded stream, so nothing is stored on the client.

It reports the TLS version, cipher suite and key-exchange group it got.
With `-strict-tls` (the default) it offers only TLS 1.3 and X25519MLKEM768.

## Set up the store

```sh
cd tools/s3spike/deploy
sudo MV19_DIR=/srv/mv19 ./setup.sh                 # Garage, block_size 1M
sudo MV19_DIR=/srv/mv19 MV19_SEAWEED=1 ./setup.sh  # also SeaweedFS on :8444
sudo MV19_DIR=/srv/mv19 MV19_BLOCK=10M ./setup.sh  # change Garage's block size
```

Garage v2.6.0 (one node) and SeaweedFS 4.48 sit behind the front door's
TLS profile (`deploy/haproxy.cfg`): Garage on 8443, SeaweedFS on 8444,
both under the host name `s3.test-machine.local` (`MV19_HOST` changes it).
Nothing else is published. `setup.sh` writes `$MV19_DIR/certs/ca.pem` and
`$MV19_DIR/keys.env` (0600; the same key works on both stores).

## Build and run

```sh
cd tools/s3spike && go build -o s3spike .
K="-ca /srv/mv19/certs/ca.pem -keys /srv/mv19/keys.env"
./s3spike -endpoint https://s3.test-machine.local:8443 $K -test functional
```

## The MV-19 matrix

Run each from the VM (store and front door cost) and, where noted, from a
client on the LAN (the real path an app takes). Delete nothing by hand: the
tool removes what it made unless `-keep`.

1. Functional, all clients, Garage: `-test functional`.
2. 20 GiB presigned upload, Garage, each client:
   `-test upload -size 20GiB -part 64MiB -parallel 4 -impl light`, then
   `-impl sdk`, then `-impl sdk-required`. Repeat `light` and `sdk` from a
   LAN client.
3. Same as 2 with `-mode direct` (`light` and `sdk`).
4. `MV19_BLOCK=10M ./setup.sh`, then 2 again for `light`.
5. Part size and parallelism: `light` with `-part 16MiB -parallel 8` and
   `-part 256MiB -parallel 2`.
6. SeaweedFS: `MV19_SEAWEED=1 ./setup.sh`, then 1 and 2 (`light`, `sdk`)
   against port 8444.
7. TLS refusals, with the front door image's OpenSSL:
   `openssl s_client -connect HOST:8443 -tls1_2` and
   `-tls1_3 -ciphersuites TLS_AES_128_GCM_SHA256` and
   `-tls1_3 -groups X25519` must all fail.

Locally (Docker on one machine, 512 MiB, 64 MiB parts, 4 in flight) every
client passes every check on both stores through the front door.
