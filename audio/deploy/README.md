# Neptone deployment and pilot checks

This directory provisions the application workloads, not a Kubernetes cluster, PKI, CSI, TCP load balancer, OCI registry, or backup transport. Do not infer a production PQC sign-off from successful template validation.

## Source and images

From the source root, run `go test ./...` with Go 1.27.5 and run the chart contract tests below. Build Linux OCI images using an approved source build host. Pin the builder image with `@sha256:` (correct architecture, Go 1.27.5, gcc with static libc, make, xz and binutils); do not use a mutable base tag. On that build host, acquire and verify the upstream FFmpeg 9.1 source under [FFmpeg's release verification instructions](https://ffmpeg.org/download.html#releases). Place the verified archive at `deploy/images/source/ffmpeg-9.1.tar.xz`; the build additionally enforces its SHA-256. Do not package local credentials into build inputs. The indexer intentionally ships a standalone ffprobe with only the local `file` protocol and MOV and MP3 demuxers. If distributing the indexer artifact, make its corresponding FFmpeg source, build script, and license available with it; see [FFmpeg’s legal guidance](https://ffmpeg.org/legal.html).

```sh
# Pilot local example; replace these with approved identifiers, no credentials in values.
: "${PINNED_BUILDER_IMAGE:?set the full image digest reference}"
case "$PINNED_BUILDER_IMAGE" in *@sha256:*) ;; *) exit 1 ;; esac
docker buildx build --build-arg BUILDER_IMAGE="$PINNED_BUILDER_IMAGE" \
  --file deploy/images/Dockerfile --target api --tag neptone-api:pilot --load .
docker buildx build --build-arg BUILDER_IMAGE="$PINNED_BUILDER_IMAGE" \
  --file deploy/images/Dockerfile --target indexer --tag neptone-indexer:pilot --load .
```

For a release, verify build tools and input digests, scan images and dependencies, use approved builds that attach a provenance attestation and SBOM (BuildKit `--provenance=mode=max --sbom=true`), sign immutable image digests and a packaged chart using the organization's approved offline signing or artifact workflow, verify the signatures in preflight and admission, and preload or pull only through an audited platform path. Neither the sample values nor the example above publish anything. A connected build pipeline is part of the audit if within the production boundary; it is distinct from workload egress.

## Administration

[Compose profiles](compose/README.md#administration-profiles) cover the
local split and a separate external serving overlay. The
[Helm profiles](../docs/kubernetes.md#administration-profiles) separate
operator mTLS from phone traffic by default and control exposure of the
operator API and browser console independently. Move existing operator
clients to the new Service before reopening access. Public browser
access requires named OIDC with a provider-enforced MFA policy.

## Kubernetes

The Helm chart (`deploy/helm/neptone`) is documented in
[docs/kubernetes.md](../docs/kubernetes.md). That page covers install and the
bootstrap phase, the exact Secret keys, passthrough-only exposure,
NetworkPolicy, storage, upgrades, rollback, backup and restore. Before
installing:

1. Use one **dedicated namespace** and one release, and enforce Restricted
   Pod Security pinned to the cluster minor. The chart installs a
   namespace-wide default-deny policy. If you want it to cover the install
   gap and outlive `helm uninstall`, also install an administratively owned
   copy first.
2. Choose storage. For [external PostgreSQL 18 and an optional standby](../docs/kubernetes.md#external-postgresql-18),
   verify synchronous failover and fencing before enabling standby.
   With the default SQLite backend, `state` needs real POSIX locking and fsync, ideally with a
   CSI driver that enforces **ReadWriteOncePod**. `backups` should sit on
   storage independent of `state`. The shared volumes (`exchange`, podcast
   staging, reports and requests) must not use ReadWriteOncePod. With
   ReadWriteOnce, jobs are pinned to the API's node.
3. Create a sentinel `.neptone-library` in every media root, containing that
   library's exact ID. Publish media with atomic replacement.
4. Provide only L4 passthrough in front of the API, the enrollment listener
   and the console: a LoadBalancer Service, or a Gateway `TLSRoute` with a
   `Passthrough` listener. Never terminate TLS.

Offline checks: `make chart-test`. It downloads pinned, checksum-verified
helm, kubeconform and conftest, then runs lint, the render matrix, strict
schemas, policies, golden configs against `deploy/compose/config`, the real
binaries validating rendered configs, and negative cases. On a disposable
local cluster, `make chart-kind` installs the chart and runs the compose
smoke suite against it.

## Evidence to collect before production

- On a disposable cluster with enforced PSS, CNI and representative CSI, install with test identities and harmless fixtures. Send the same strict handshake refusal suite through the chosen real TCP frontend; positive clients must negotiate the exact group and both ML-DSA certificates. Denied clients must reach no HTTP handler. Prove access on the intended platform; a desktop protocol pass is not proof of iOS playback.
- Test actual effective policies, not whether NetworkPolicy YAML exists. From separately controlled safe test workloads, check denied DNS/API/external reachability and incorrect ingress sources. Inspect flows and rules without adding production sidecars or bypass listeners. Verify node-originated traffic and NAT behavior independently.
- Scan twice and interrupt a scan. Check scheduled Job resources, read-only media access, exchange publication, scanner isolation, and access to a prior validated catalog throughout. Rehearse two-device resume and revoke during playback.
- Inventory control-plane, platform, storage, observability, image distribution, offsite backup and certificate provisioning network legs. Approve only when every in-scope leg has peer identities, algorithms, downgrade/refusal and evidence. Unknown or classical-only paths block all-connections production sign-off.
- Rehearse expired identity, renewal, hard failure/fencing, backup partition, storage pressure, major scan, and restore timing. Check route behavior and exit ownership on the same deployment, not just the application process.

## Offline podcast bundles

The offline operator publishes a new atomic local batch directory per feed snapshot, with `offline.json` alongside its local RSS and audio files. Use exact case-sensitive RSS GUIDs for the audio mapping. The fallback key for an episode with no GUID is `enclosure:` plus the lowercase SHA-256 of the exact stable HTTPS enclosure URL without a query or fragment; use GUIDs for new fixture bundles rather than relying on this fallback. For example, with `<guid>episode-001</guid>` in `snapshot.xml`, use `{"version":1,"source":"example-show","generation":1,"feed":"snapshot.xml","audio":{"episode-001":"episode.mp3"}}` in `offline.json` inside a unique batch directory. Do not edit inspected generations in place. Remove completed input and report pairs under operator control once the import receipt is recorded and backups have satisfied retention requirements. Watch both claims' size and entry counts. Online runs use the API acknowledgment file to remove committed staged audio and then retire the corresponding inspection report.

**Online collection is opt-in** (`podcasts.collector.enabled`). Every source
in the install then becomes online. Mixing offline-authoritative and
collector-authoritative sources in one staging volume is refused by the API
configuration and by the chart. Qualify every feed and media origin first.
The collector registry and per-origin credentials stay in Secrets, never in
Helm values; see docs/kubernetes.md and docs/podcast-ingest.md.
