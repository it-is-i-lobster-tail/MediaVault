# Paired Linux release candidates

The manual `ci` workflow on protected `main` produces a downloadable Linux
amd64 candidate. It has no package, release or deployment write permission.
Signing requires a separate protected environment and explicit approval.
A successful build by itself does not authorize deployment.

## One-time setup

1. Protect `main` and require review of workflows, signing code, build
   inputs and dependency changes. Create the `neptone-release` environment
   before use. Limit it to protected main, require independent approval
   and prohibit self-review. Restrict release dispatch to trusted maintainers.
2. Grant the workflow read-only access to the sibling `Neptone` repository
   through `NEPTONE_CLIENT_READ_TOKEN`, scoped to that repo's contents only.
   Use a short-lived credential where possible. Review the client commit
   independently, including Swift generation, simulator and live paired E2E
   evidence. The Linux gate checks the committed contract, ancestry of
   `API/CONTRACT_SOURCE`, SHA-256 and generated Swift header digests. It
   never invokes the client scripts. Preserve contract source ancestry
   when merging, or update the client provenance after a squash.
3. Set repository variable `NEPTONE_RELEASE_BUILDER` to a reviewed
   `registry.example.org/team/builder@sha256:<64-lowercase-hex>` reference
   accessible to the runner. Use the Go version in `go.mod`, Linux amd64,
   gcc, make, pkg-config, xz, binutils and libc static archives. Verify the
   toolchain and provenance separately. The release build rejects tags.
4. On an isolated trusted host with the reviewed checkout and its pinned
   Go version, generate a **dedicated** ML-DSA-65 signing key. Keep it
   separate from device and service PKI. Choose a new directory outside the
   checkout on encrypted storage.

   ```sh
   umask 077
   GOPROXY=off go run ./scripts/release-manifest keygen "$KEY_DIR"
   ```

   Store the single base64 line from `seed` as the environment secret
   `NEPTONE_RELEASE_SEED`. Set `NEPTONE_RELEASE_PUBLIC` in that environment
   to the base64 line from `public`. Distribute the public file independently
   to verifiers through an authenticated channel. Never upload the seed
   with a build. Restrict access to its backup. Replace both settings and
   redistribute trust on rotation. Revoke trust and investigate affected
   runs before using any candidate after a suspected compromise.

## Check and sign

Record full commit IDs for both repositories. From a backend checkout with
full history and a sibling client checkout, run the Linux pairing gate locally
with independently reviewed IDs.

```sh
scripts/verify-pair.sh ../Neptone "$CLIENT_SHA" "$BACKEND_SHA"
```

Select **Actions → ci → Run workflow** on main. Supply `client_revision`.
Leave `release` off to test pairing without signing. Enable it for a
candidate. A release requires all CI jobs, including PostgreSQL transport
and application tests, the system suite, corpus and console. Confirm the
workflow SHA, client SHA, builder digest and CI evidence before granting
environment approval. Start a fresh run if a signing retry needs a new
candidate. The signing job accepts only the artifact for its own run and
attempt.

The build creates six OCI archives, `neptone.yaml` and the Helm chart
`neptone.tgz`. Use `neptone-api` for SQLite and `neptone-api-postgres` for
PostgreSQL. The PostgreSQL API uses the same static media binaries and
its own digest-pinned cgo builder and runtime bases in
`deploy/images/Dockerfile.postgres18`. Review its distribution packages
separately because the apt packages can change between builds. A separate runner builds the signer offline from the reviewed
revision, downloads the candidate, checks the contract and signs
`release.json` using ML-DSA-65 with a release-specific context. The manifest
covers the exact commit pair, production builder, SHA-256 of each file and
OCI image manifest digests. `release.sig` is a detached binary signature.
No publication or cluster changes occur.

## Verify before promotion

Download only `neptoned-<backend-commit>-<run-id>-<attempt>`. Discard unsigned
artifacts. Extract to a fresh directory. Keep the trusted public key,
verification tools and expected revisions outside it. Use a trusted copy of
this verifier. Set `BUILDER` from the approved build record. Do not derive
expected inputs or the public key from the download.

```sh
GOPROXY=off go run ./scripts/release-manifest verify \
  "$CANDIDATE_DIR" "$BACKEND_SHA" "$CLIENT_SHA" "$BUILDER" "$TRUSTED_PUBLIC_FILE"
```

Stop on any error. The verifier checks the signature, exact expected files,
all archive bytes, each OCI blob and the single image manifest digest.
Retain the verified bundle and run evidence in immutable storage before the
workflow artifact expires (30 days or the repository retention cap).
For a separately authorized registry promotion, require digest preservation.
Compare the registry's raw image manifest SHA-256 with each signed
`oci_manifests` value and use `repository@sha256:...` in deployment values.
The digest of a tar file or Docker configuration identifies different bytes.
Reject rewritten manifests. Admission policy, signing key custody, approved
registry and production rollout remain operator controls.

## Investigate a blocked run

Inspect **Actions** and the check annotations for the exact commit. Record the
run URL, event, runner label, job and first failing step. A job waiting for
environment approval or concurrency differs from one refused before startup.
For pre-start refusals an owner should check Actions permissions, hosted
runner quota and billing notices. Check runner connectivity for a queued
self-hosted Mac. For Docker failures inspect runner disk, builder platform,
source checksum and pull errors. Preserve redacted logs. Keep release gates
in place and rerun on the reviewed pair after the cause is resolved.

Local verification includes `go test -race ./scripts/release-manifest`,
`shellcheck scripts/release-build.sh scripts/verify-pair.sh` and
`actionlint .github/workflows/ci.yml`. The Go tests use disposable keys and
synthetic OCI data with stand-ins for Docker and skopeo. They do not attest to hosted execution or deployment.
