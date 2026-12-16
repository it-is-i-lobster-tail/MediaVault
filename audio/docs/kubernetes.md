# Kubernetes deployment (Helm chart)

The chart in `deploy/helm/neptone` runs the same production images as the
compose stack (`deploy/compose`). It renders the same configuration files, at
the same container paths. There is no cluster for it yet, so it is checked
offline (`make chart-test`) and on a throwaway kind cluster
(`make chart-kind`). See [Testing](#testing).

| Workload | Kind | Network |
| --- | --- | --- |
| `neptone-api` | StatefulSet, 1 pod by default, 2 for standby, 2 or more for active/active | ingress on listener (8443), enrollment (8444) and operator (8446) ports. PostgreSQL only adds DNS and exact primary destinations |
| `neptone-indexer` (library scan) | CronJob `<release>-scan` | none |
| `neptone-podcast-indexer` | CronJob `<release>-pindex` | none |
| `neptone-podcast-collector` (optional) | CronJob `<release>-pcollect` | egress: DNS, then HTTPS to public addresses only |
| `neptone-console` (optional, off by default) | Deployment, 1 replica | ingress on 8445 from `console.allowedSources`; egress to the operator API on 8446, DNS and configured OIDC addresses |
| `neptone-api init` (first install only) | Job `<release>-init` | PostgreSQL only adds DNS and exact primary destinations |

Every pod runs as UID/GID 65532 with `runAsNonRoot`, a read-only root
filesystem, all capabilities dropped, `allowPrivilegeEscalation: false`,
seccomp `RuntimeDefault`, no service-account token and no service links.
Every container has CPU, memory and ephemeral-storage requests and limits.
Every `emptyDir` has a size limit. Mesh sidecar injection is disabled with
annotations, because a sidecar would add a second TLS layer. With media on
claims or NFS, the release passes the **Restricted** Pod Security level;
`make chart-kind` enforces it.

## Install

1. **Namespace.** Use one dedicated namespace per release. The chart refuses
   `default` and `kube-*`, and its default-deny NetworkPolicy selects every pod
   in the namespace.

   ```sh
   kubectl create namespace neptone
   kubectl label namespace neptone pod-security.kubernetes.io/enforce=restricted
   ```

2. **Images.** Push the `api`, `indexer`, `podcast-indexer`,
   `podcast-collector` and `console` targets (`deploy/README.md`) and record
   their digests. Values take `repository` and `digest`; a tag alone is
   refused unless `images.allowTagOnly` is set, which is for throwaway
   clusters only.

3. **PKI and Secrets.** See [Secrets](#secrets).

4. **Values.** Start from `deploy/tests/values/full.yaml` (everything on) or
   `minimal.yaml`, both layered over `base.yaml`. `values.schema.json` refuses
   unknown keys, and the templates refuse inconsistent combinations, naming
   the key to fix.

5. **First install (bootstrap).** `neptone-api init` initializes empty storage
   and enrolls the operator. For [PostgreSQL](#external-postgresql-18),
   provision the empty database first. For a standby deployment omit
   `--wait` on the serving upgrade and check routing as described below.

   ```sh
   kubectl -n neptone create secret generic neptone-bootstrap \
     --from-file=bootstrap.json=operator-enrollment.json
   helm install neptone deploy/helm/neptone -n neptone -f my-values.yaml \
     --set bootstrap.enabled=true --set bootstrap.secretName=neptone-bootstrap
   kubectl -n neptone wait --for=condition=complete job/neptone-init --timeout=300s
   helm upgrade neptone deploy/helm/neptone -n neptone -f my-values.yaml --wait
   kubectl -n neptone delete secret neptone-bootstrap
   ```

   `bootstrap.json` is
   `{"uri":"urn:neptone:operator:<label>","fingerprint":"<spki sha256>","account_id":"<id>","role":"operator"}`,
   the same file `deploy/compose/bin/prep.sh` writes. The bootstrap phase
   renders the claims, the config and the init Job, but no API, Service, scan
   or console. The serving phase drops the Job.

6. **Libraries are fixed at init.** `init` registers the configured library
   IDs, and `serve` refuses a scanned library that `init` did not register
   (`unregistered configured library`). Podcast-only libraries are the
   exception: they are registered at start. So configure every scanned
   library before the first install.

7. **Scan.** The scan CronJob runs on `scan.schedule`. To run it now:

   ```sh
   kubectl -n neptone create job --from=cronjob/neptone-scan scan-now
   ```

   The API imports new catalog generations and podcast reports every minute.

## Secrets

The chart never creates or reads credential material. It references Secrets
that you create. Keys are exact; the files are projected into the paths the
binaries read (`docs/enrollment.md` "TLS directory", `docs/console.md`
"Configuration").

| Value | Keys | Becomes | Notes |
| --- | --- | --- | --- |
| `tls.serverSecret` | `cert.pem`, `key.pem` | `/etc/neptone/tls/cert.pem`, `key.pem` | server leaf + intermediates under the **server** root, ML-DSA-65, exactly one DNS SAN = `serverName` |
| `tls.trustSecret` | `server-ca.pem`, `listener-ca.pem`, `operator-ca.pem` | `/etc/neptone/tls/…` | the three roots, which must have distinct keys. Public material. The console also reads `server-ca.pem` and `operator-ca.pem` from this Secret |
| `tls.issuingSecret` | `issuing-ca.pem`, `issuing-key.pem` | `/etc/neptone/tls/…` | online issuing intermediate under the listener root. Required when `api.enrollment.enabled` |
| `bootstrap.secretName` | `bootstrap.json` | `/etc/neptone/bootstrap/bootstrap.json` | first install only; delete it afterwards |
| `console.tls.webSecret` | `tls.crt`, `tls.key` (+ optional CA key named by `console.tls.webCAKey`) | `/etc/neptone-console/web-cert.pem`, `web-key.pem`, `web-ca.pem` | browser certificate, ECDSA P-384. A cert-manager `kubernetes.io/tls` Secret works |
| `console.tls.apiClientSecret` | `cert.pem`, `key.pem` | `/etc/neptone-console/api-cert.pem`, `api-key.pem` | ML-DSA-65 `urn:neptone:console:<label>` under the operator root, bound to an operator account |
| `console.bootstrapSecret` | `bootstrap-secret` | `/etc/neptone-console-secret/bootstrap-secret` | private console only, 32–512 unpredictable bytes |
| `postgresql.clientSecret` | `ca.crt`, `client.crt`, `client.key` | `/db-certs/` | dedicated PostgreSQL CA and client identity for API and init only |
| `console.oidcSecret` | `oidc.json`, `ca.pem` | `/etc/neptone-console-secret/` | named operators and identity provider trust bundle, required for public access |
| `podcasts.collector.registrySecret` | `podcast-origins.json` | `/config/podcast-origins.json` | the collector registry (`docs/podcast-ingest.md`) |
| `podcasts.collector.origins[].secretName` | any (the registry's `cert`, `key`, `own_ca`, `peer_ca` paths) | `/credentials/<id>/` | strict origins only |

The same Secret may back several API rows. For example, one Secret can hold
all seven TLS files. Separate Secrets let you rotate or restrict them
independently. The template refuses to reuse an API TLS Secret as the
bootstrap, console-bootstrap, console-client or collector Secret. Files are
mode 0440 with group 65532: readable by the service, never world-readable
(the console warns about a world-readable secret).

Example from a `neptone-pki` working directory, using compose's layout
(`deploy/compose/bin/prep.sh` shows every command):

```sh
kubectl -n neptone create secret generic neptone-server-tls --from-file=server/cert.pem --from-file=server/key.pem
kubectl -n neptone create secret generic neptone-trust \
  --from-file=server-ca.pem=server-ca/ca.pem --from-file=listener-ca.pem=listener-ca/ca.pem --from-file=operator-ca.pem=operator-ca/ca.pem
kubectl -n neptone create secret generic neptone-issuing --from-file=issuing/issuing-ca.pem --from-file=issuing/issuing-key.pem
```

### Rotation

- **API.** The API re-reads its TLS directory every 10 seconds and follows the
  kubelet's `..data` link. The three Secrets are one projected volume with
  no `subPath`, so the kubelet swaps all files at once (within its sync
  period, typically under a minute and a half). Update a Secret in place and
  the running pod picks it up. Watch the log for `tls_bundle_rotated`, or
  `tls_bundle_rejected` with a reason if the new bundle is invalid; the
  previous bundle then stays in force. There is no checksum annotation on
  purpose. An issuer-only change keeps open connections. `make chart-kind`
  proves this: it replaces the issuing pair, sees the rotation logged with
  the same pod and no restart, and enrolls a device under the new
  intermediate.
- **Console.** It re-reads its certificate files when they change, both the
  browser pair and the API client pair. The bootstrap secret is read once
  at start, so after changing it run
  `kubectl rollout restart deploy/<release>-console`.
- **Configuration.** The API reads `config.json` once. The pod template
  carries `checksum/config`. A change triggers a rolling restart on a
  single replica or an active/active pair. For the standby profile, replace pods manually.

## Exposure under strict TLS

The API terminates TLS itself: TLS 1.3 only, X25519MLKEM768 only, ML-DSA-65
chains in both directions, mutual TLS on the main and operator listeners. The enrollment
listener uses the same profile without a client certificate. Nothing in front
of it may terminate, re-encrypt or inspect TLS. **A TLS-terminating Ingress,
an L7 load balancer or a service mesh is unsupported.** None of them can do
ML-DSA client authentication, and they would replace the post-quantum key
exchange with their own.

Supported paths, all L4 passthrough:

- **`api.service.type: LoadBalancer`** (or `NodePort`). Two Services:
  `<release>-api` (8443) and `<release>-enroll` (8444). `externalTrafficPolicy:
  Local` is the default, so the API sees client addresses. The enrollment
  listener's rate limits work per source address and must not sit behind NAT
  that collapses sources. Set `loadBalancerSourceRanges` to narrow exposure.
  The chart adds the annotation `neptone/load-balancer: requested`, which the
  policy test requires on every LoadBalancer Service.
- **Gateway API `TLSRoute`** (`gateway.enabled`). The chart renders one
  route each for the API, enrollment and console. Each attaches to the
  `parentRefs` you name and matches SNI = `serverName` (console:
  `console.name`). The Gateway listener must be `protocol: TLS` with
  `tls.mode: Passthrough`:

  ```yaml
  # Owned by the cluster operator, not this chart.
  apiVersion: gateway.networking.k8s.io/v1
  kind: Gateway
  metadata: {name: edge, namespace: gateway-system}
  spec:
    gatewayClassName: <class>
    listeners:
      - {name: neptone-api, port: 8443, protocol: TLS, tls: {mode: Passthrough}, allowedRoutes: {namespaces: {from: All}, kinds: [{kind: TLSRoute}]}}
      - {name: neptone-enroll, port: 8444, protocol: TLS, tls: {mode: Passthrough}, allowedRoutes: {namespaces: {from: All}, kinds: [{kind: TLSRoute}]}}
  ```

  Both API listeners use the same SNI, so they need distinct Gateway
  listeners (ports), not just distinct hostnames. Then allow the gateway's
  data-plane pods in `api.allowedSources` and `api.enrollmentAllowedSources`,
  for example `{namespaceSelector: {kubernetes.io/metadata.name: gateway-system}}`.
  Many gateways proxy the connection, so the API sees the gateway's address,
  and the enrollment limiter then treats all clients as one source. Prefer a
  LoadBalancer Service for the enrollment listener unless the gateway
  preserves source addresses (PROXY protocol is not supported).
- **ingress-nginx `--enable-ssl-passthrough`** works the same way: an Ingress
  with `nginx.ingress.kubernetes.io/ssl-passthrough: "true"` hands over the
  raw TCP stream. It has the same source-address caveat, and the chart
  renders no Ingress objects. The policy test rejects any `Ingress`,
  `HTTPRoute` or `GRPCRoute` in the release.

Phones dial `api.enrollment.enrollAddress` and `apiAddress`, which go into
the enrollment QR code. They must be the externally reachable `host:port`
of the two passthrough paths. The TLS server name is `serverName` either way.

### Administration profiles

**Upgrade impact.** Deploy the matching chart and images together. Close
external access during rollout and rollback. The new chart runs
`neptone-api serve-admin`, which older binaries reject. Its private bind
uses `status.podIP` and `admin.service.port`. A missing, wildcard or
non-private pod IP fails startup. Use an RFC 1918 or IPv6 ULA pod network.
Do not also supply `admin_listen` in the JSON configuration. The standalone
`serve` command retains its literal `admin_listen` option and shared socket
when omitted.

Move operator CLI connections from `<release>-api:8443` to
`<release>-admin:8446` and retain the same TLS server name, operator
certificate and roots. Phone addresses and enrollment QR codes stay the
same. The API rejects operators on the main socket, including shared
routes such as `/v1/me`, and rejects listener accounts on the operator
socket. The console uses the operator Service automatically. Bind the
console identity over that Service before admitting browser users.

`admin.profile` and `console.profile` are independent. Both default to
`private`. This permits only ClusterIP Services and explicit pod or
namespace selectors. No gateway route or IP source is accepted. The
console is off by default. If enabled it automatically gets access to the
operator socket. To permit a trusted in-cluster administration client,
use a restricted namespace and selectors like these.

```yaml
admin:
  allowedSources:
    - namespaceSelector: {kubernetes.io/metadata.name: operations}
      podSelector: {app: operator-client}
```

Select `public` only for an endpoint that needs external access.
Provide explicit allowed sources, a NodePort or L4 LoadBalancer (the
console can also use a passthrough TLSRoute), and a source firewall at
the network edge. The chart refuses /0 administration sources. For a
Gateway allow only its data-plane pods, and enforce the user IP allowlist
on that Gateway. A public operator port always requires strict operator
mTLS. It grants direct CLI access independently of the console's login
policy. Leave it private if all outside operators must use browser MFA.

```yaml
admin:
  profile: public
  service:
    type: LoadBalancer
    loadBalancerSourceRanges: [198.51.100.42/32]
  allowedSources: [{cidr: 198.51.100.42/32}]
console:
  enabled: true
  profile: public
  name: console.example.net
  service:
    type: LoadBalancer
    loadBalancerSourceRanges: [192.0.2.0/24]
  allowedSources: [{cidr: 192.0.2.0/24}]
  tls: {webSecret: console-web, apiClientSecret: console-api}
  oidcSecret: console-oidc
  oidcDestinations: [203.0.113.7/32]
```

Replace every example address. For public browser access supply a separate
OIDC Secret and omit `bootstrapSecret`. The same OIDC setup works privately.
Register one exact HTTPS origin with callback `/auth/callback`. Require the
provider to enforce phishing-resistant MFA for the configured signed
`acr`. See [console setup](console.md) for `oidc.json`. Mount its provider
CA bundle in `ca.pem`. Allow every discovery, token and signing-key endpoint
by single IP (/32 or /128) on TCP 443. Restart the console after updating
the Secret. Test login, denied identities, and audit attribution behind the
closed firewall before opening access.

### NetworkPolicy

`networkPolicy.namespaceDefaultDeny` (on by default) denies all ingress and
egress for every pod in the namespace. On top of that, each workload gets its
own policy. The policy test checks that a workload policy selects every pod
and that every policy restricts egress.

- **API**: ingress on 8443 from `api.allowedSources`, on 8446 from
  `admin.allowedSources` and the console pods,
  on 8444 from `api.enrollmentAllowedSources`. SQLite has no egress.
  PostgreSQL permits DNS and the primary IPs on the configured TCP port.
- **Console**: ingress on its port from `console.allowedSources`; egress to
  the API pods on 8446, cluster DNS (`networkPolicy.dns`) and HTTPS to
  the configured OIDC destinations when named access is enabled.
- **Scan, podcast indexer, init** have no ingress or egress except for
  PostgreSQL init, which has the database and DNS rules above.
- **Collector**: DNS, then TCP 443 (plus `podcasts.collector.allowPorts`) to
  `0.0.0.0/0` and `::/0` minus RFC 1918, shared-carrier, loopback, link-local
  (including 169.254.169.254 metadata), documentation, benchmarking, 6to4
  relay, multicast, reserved, ULA, NAT64 and Teredo ranges. Add a publicly
  routed cluster range with `networkPolicy.collectorExtraExcept`.
  `podcasts.collector.privateDestinations` opens exact `/32` or `/128` +
  port pairs for strict origins with `allow_private`. The collector enforces
  the same address policy at dial time (`docs/podcast-ingest.md`), so the
  network layer is the second line.

Entries in the source lists are `{cidr: …}` or
`{namespaceSelector: {…}, podSelector: {…}}` (either selector may be
omitted, not both). A NetworkPolicy is reachability, never authorization.
The API still requires an enrolled ML-DSA client certificate.

## Storage

| Volume (`persistence.*`) | Mounted by | Notes |
| --- | --- | --- |
| `state` | API (rw), init | SQLite + WAL, or a per-pod emptyDir with PostgreSQL. Default `ReadWriteOncePod`, which fences a second writer at the CSI layer where the driver supports it. Needs real POSIX locks and fsync: no NFS. |
| `backups` | API (rw), init | SQLite verified snapshots (`snapshot-<time>/neptone.db` + `manifest.json`), written at start, before every schema migration and every `api.backupIntervalSeconds`. Put it on storage independent of `state`. |
| `exchange` | scan (rw), API (ro) | Catalog generations. Mounted by two pods at once. |
| `transcodeCache` | API (rw) | Disposable cache with its own `storageClass` and `size`, or `type: emptyDir`. Never backed up. `transcode.cacheMaxBytes: 0` uses 90 % of `size`. An explicit value must be 1 MiB..1 PiB and leave 10 % free. |
| `podcastStaging` | collector or your bundle publisher (rw), podcast indexer and API (ro) | Atomic rename and directory fsync required. |
| `podcastReports` | podcast indexer (rw), API (ro) | |
| `podcastStore` | API (rw) | Accepted podcast audio. Back it up with `state`. |
| `podcastRequests` | API (rw), collector and podcast indexer (ro) | online mode only |
| `collectorState` | collector (rw) | private checkpoints and run reports |

Each entry either names an `existingClaim` or lets the chart create a PVC
(`storageClass`, `size`, `accessModes`, `annotations`; `storageClass: "-"`
means an empty class for static binding). Chart-created claims carry
`helm.sh/resource-policy: keep` (`persistence.retainOnUninstall`), so
`helm uninstall` leaves state and backups in place. The template refuses two
volumes on one claim, a media claim that is also a service volume, and
`ReadWriteOncePod` on a volume that two pods mount.

**Shared volumes and nodes.** `exchange`, `podcastStaging`, `podcastReports`
and `podcastRequests` are open in the API pod while a job writes or reads
them. With `ReadWriteOnce` both pods must be on the same node.
`jobs.colocateWithApi` (on by default) gives every job pod a required
podAffinity to the API pod's node. Jobs then wait while the API is down. With
`ReadWriteMany` storage, set it to `false`.

**Libraries.** Each library has an `id`, a `kind` (`audiobook` or `music`)
and a `root`. An audiobook library may add one `musicRoot`: a mixed library,
one grant, two sibling roots. Each root has a `mountPath` under `/media/`
and exactly one source:

- `existingClaim: {claimName, subPath}`: one claim can hold several roots
  through `subPath`.
- `nfs: {server, path}`.
- `hostPath: {path}`, for single-node clusters only. Restricted Pod Security
  refuses it, and the policy test warns.

All roots are mounted read-only and must not overlap. Every root needs a
`.neptone-library` sentinel naming its library (`docs/music.md`). The paths
in the API and indexer configuration are the mount paths, so the same values
always produce matching configs for both.

## External PostgreSQL 18

SQLite remains the default. For the PostgreSQL profile, pin the API
image built with PostgreSQL support in `images.api` for both bootstrap and
serving. Layer [postgresql.yaml](../deploy/tests/values/postgresql.yaml)
over your normal values. Replace every sample address, database, role
and Secret name. The chart provisions no database or replication service.

```yaml
postgresql:
  enabled: true
  host: db.example.net
  port: 5432
  database: neptone
  user: neptone
  readers: 4
  clientSecret: neptone-db-credentials
  destinations: [192.0.2.7/32]
```

Only the current writable primary may answer `host`. Use a DNS name on
its certificate and list all possible primary IPs individually (/32
or /128) in the NetworkPolicy. Validate CNI enforcement and NAT on
the actual path. Supply a dedicated client Secret mounted read-only
with mode 0440, owner root, group 65532. Do not share it with the API
or console TLS identities. Verify the database channel, replication,
backup and recovery connections separately. Use session-preserving
connections directly to the primary. Transaction pooling breaks
session advisory locks.

Run bootstrap only for an empty deployment. Switching the values
does not migrate SQLite data. For migration, stop the writer, back
up and verify the source, migrate offline, then validate the target
before starting the new serving release. Keep the old writer fenced.
The state directory is per-pod scratch under PostgreSQL. Do not
attach the SQLite PVC. Arrange independent database backups and
point-in-time recovery together with matching podcast and media data.
A chart rollback cannot reverse a schema or data change.

### Requirements for both NeptoneD HA modes

Enable either HA profile only with **synchronous primary
failover and reliable fencing**. The platform must prevent the old
primary from ever accepting writes after promotion and fence a lost
node before forcing replacement. The standby profile elects one API writer. In active/active, all
API pods hold compatible shared session locks and accept writes.
Neither profile can coordinate two writable database primaries. Rehearse primary loss, node isolation, network partitions and
recovery with disposable test data before enabling external access.

Provide one schedulable node per API replica. The chart requires hard host anti-affinity, shared multi-node
media, ReadWriteMany for backups and exchange, and ReadWriteMany for
every enabled shared podcast volume. Verify actual access modes on
existing claims yourself. The transcode cache must use `emptyDir`.
Size the API ephemeral storage budget to cover the configured cache,
local state, transient files and logs on each node. Keep all pods
on the same database and identity bundle. Do not add an autoscaler.
The console remains a single replica. Switching between standalone and HA
requires recreating the StatefulSet because pod management is immutable.
Stop all API pods and fence lost nodes before changing modes.

### Active/active API pods

Layer [active-active.yaml](../deploy/tests/values/active-active.yaml)
over your external database and storage values. For four NeptoneD API
instances use the following application settings.

```yaml
api:
  mode: active-active
  replicas: 4
```

All four instances accept reads and writes. The chart sets
`storage.active_active` for serving only. Bootstrap runs once. All replicas start in parallel and should become
Ready. Each API Service routes to every Ready pod. The disruption budget
permits one voluntary eviction when all pods are healthy.

Set `api.replicas` to the desired number of API pods (minimum 2 in
active-active mode). The chart defaults to `api.mode: standalone` with
one API pod. Remove legacy `postgresql.activeActive`,
`postgresql.activeReplicas` and `postgresql.standby` keys before upgrading.
The schema rejects them to prevent silently changing the deployment mode. For example, to scale an existing active/active release
to four, include the complete serving values for that release and run

```sh
helm upgrade neptone deploy/helm/neptone -n neptone -f production.yaml \
  --set api.replicas=4 --wait
```

Persist the new count in your release values for subsequent upgrades.
Changing only this count leaves the pod template unchanged. To scale in,
drain the highest ordinal first, reduce the count by one and repeat the
routing checks below before removing another pod. A disruption budget
does not protect against a direct reduction in replica count. Existing
streams on a removed process may need to reconnect.

Each replica needs private state and transcode cache directories. The
chart uses per-pod `emptyDir` volumes. Use identical media sources,
FFmpeg builds and encoding settings. Verify that the shared backup
directory and podcast store support POSIX file locks across nodes.
Budget at least `replicas × (postgresql.readers + 1)` database sessions
plus headroom for startup, probes and operations. With four replicas and
four readers each, allow 20 application sessions plus that headroom. Stream, connection and queue
limits apply per pod. In-flight revocation on a peer takes effect after
database polling. Test that behavior before opening ingress.

Use rolling updates only for compatible releases. For incompatible schema
or configuration changes, stop all pods and verify backups first.
Check the settled release, then repeat after replacing one pod at a
time in a disposable environment.

```sh
kubectl -n neptone rollout status sts/neptone-api
kubectl -n neptone get sts,pods,services,endpointslices -o json >active.json
python3 deploy/tests/check_standby.py neptone-api active.json --active-active
```

The checker verifies placement, revision, readiness and Service endpoints.
Also test writes through each pod and reads through its peers, plus
continued service during a single pod outage.

### Active and standby API pods

Layer [standby.yaml](../deploy/tests/values/standby.yaml) over your
external database values to set `api.mode: standby` and `api.replicas: 2`. Never attach a second writer.

The StatefulSet uses `Parallel` and `OnDelete`. Both pods must pass
liveness. Only the lock holder passes readiness and receives traffic.
The disruption budget blocks ordinary evictions. Expect **one of two
Ready**. Avoid `helm --wait`, automatic rollback on readiness timeout
and `kubectl rollout status` for this profile. Moving between single
and standby configurations changes the immutable pod management policy.
Use a planned outage and recreate the StatefulSet only after both
the old process and its connections are confirmed gone.

For compatible image changes, upgrade the template first. Identify the
standby by readiness and database lock ownership. Replace it gracefully,
verify its new revision and liveness and confirm it remains unready.
Then stop the active pod gracefully, verify the waiting replica has
taken over, and verify that the replacement is live and unready. For
incompatible migrations fence and stop both pods first. Test rollback
on a restored copy. Apply the same controlled restart for database
certificate rotation while the old credentials are still valid.

For a failover drill, capture settled snapshots before and after graceful
active-pod replacement at the same revision. Use the actual namespace
and StatefulSet name. The checker only reads JSON. It checks placement,
revision, readiness, API Service routing and whether the previous standby
became active.

```sh
kubectl -n neptone get sts,pods,services,endpointslices -o json >before.json
python3 deploy/tests/check_standby.py neptone-api before.json
# After the planned handoff has settled
kubectl -n neptone get sts,pods,services,endpointslices -o json >after.json
python3 deploy/tests/check_standby.py neptone-api after.json --previous before.json
```

Keep the snapshots private. These observations cannot prove fencing
or data durability. Independently record database lock ownership,
write refusal on the old primary, audit continuity, retry behavior and
recovery time. Stop ingress if multiple writers are suspected.

## SQLite upgrades and rollback

- **Single writer, always.** The API is a StatefulSet with `replicas: 1`. A
  StatefulSet never starts a second pod for ordinal 0 until the old pod is
  confirmed gone, even when a node is lost (unlike a Deployment, which can
  briefly run two). Its rolling update deletes before it creates. The API
  also takes a lock in the state directory. An upgrade therefore means
  downtime: the old pod stops (`terminationGracePeriodSeconds`, 30 s by
  default), then the new one starts.
- **Schema migrations run at start.** `serve` writes a pre-migration
  snapshot into `backups`, then migrates. If the snapshot fails, it refuses
  to start (`required pre-migration snapshot failed`). The startup probe
  allows 3 minutes (`api.probes.startup`). Raise it for a large database.
- **Rollback.** `helm rollback` restores manifests, not the database. A newer
  schema is not readable by an older binary. To roll back across a
  migration, scale down (`kubectl scale sts/<release>-api --replicas=0`;
  the chart sets 1 again on the next upgrade), restore the pre-migration
  snapshot (below), then `helm rollback`.
- **Disruptions.** With `api.podDisruptionBudget.enabled` the chart renders
  `maxUnavailable: 0`, so node drains block until you schedule the downtime
  yourself. Off by default: a drain then simply restarts the API elsewhere,
  if its storage can follow. Never force-delete the API pod on an
  unreachable node unless that node is fenced. Forcing it is how two
  writers happen.
- **Unsupported, deliberately:** more than one API replica, a
  HorizontalPodAutoscaler, or any change that runs two API pods at once;
  TLS termination in front of the API, the enrollment listener or the
  console; HTTP health checks (there is no plaintext port; the probes are
  `neptone-api probe readiness|liveness` and `neptone-console probe`); a
  service-mesh sidecar.

## SQLite backup and restore

The API writes verified snapshots itself (`VACUUM INTO`, an integrity check
and a SHA-256 manifest), at start and every `api.backupIntervalSeconds`
(default 3600). No backup CronJob is needed, and no second pod may open the
database. Copy `snapshot-*` directories off the `backups` volume with your
storage tooling (volume snapshots, or a reader with its own read-only mount
on RWX storage). Back up `podcastStore` along with them; the podcast backup
manifest refers to its files. The transcode cache and exchange are rebuilt
on demand. Media is yours to back up separately.

Restore into an empty state volume while the API is stopped:

1. `kubectl scale sts/<release>-api --replicas=0` and wait for the pod to go.
2. Copy `snapshot-<time>/neptone.db` to `neptone.db` on the state volume
   (owned 65532, mode 0600). Remove any `neptone.db-wal`/`-shm` left from the
   old database. Check `sha256sum` against the snapshot's `manifest.json`.
3. Use the same chart and image version that wrote the snapshot, or a newer
   one, which migrates forward.
4. Keep normal pods scaled down. Run one offline maintenance process with
   the same API configuration and exclusive access to the state volume.
   Supply a newly issued operator enrollment from a protected mount and run
   `neptone-api recover-operator -enrollment /trusted/operator.json -disable-existing`.
   This invalidates restored device bindings, cancels outstanding enrollment
   codes and removes grants. The transaction records the recovery in the audit
   log. The new binary refuses to serve a marked snapshot until it succeeds.
   Apply the same procedure to older, unmarked backups.
5. Remove the maintenance process and temporary mount. Bring up one API replica
   behind the closed firewall. Verify status, audit, denial of old credentials
   and a fresh enrollment. Reapply reviewed grants, re-enroll clients and
   rotate the console binding before opening access.

## Values reference

`values.yaml` documents every key next to its default. `values.schema.json`
is strict: `additionalProperties: false` everywhere except free-form maps
(annotations, selectors, tolerations, affinity). The cross-field rules are in
`templates/_validate.tpl`. These include enrollment addresses and the issuing
Secret when enrollment is on; the console disabled by default, or complete
with its OIDC or private bootstrap secret; cache bounds; non-overlapping library roots;
unique IDs; podcast sources pointing at configured libraries; online and
offline sources not mixed; distinct claims and Secrets.

## Testing

`make chart-test` is fully offline apart from the first tool download. CI
runs it in the `chart` job.

- **Tools**: `deploy/tests/tools.sh`. Pinned helm v3.22.2, kubeconform
  v0.8.0, conftest v0.71.1 (plus kind v0.33.0 and kubectl v1.37.0 for
  `chart-kind`). Every download is checked against the SHA-256 in
  `deploy/tests/tools.lock`. Kubernetes JSON schemas are pinned by commit
  and SHA-256 in `deploy/tests/schemas.lock`.
- **Matrix**: `deploy/tests/values/*.yaml` layered over `base.yaml`:
  minimal, compose, full, console on/off, podcasts offline/online, music
  only, enrollment off, existing claims, storage classes, hostPath,
  bootstrap, PostgreSQL, standby and active/active, including both HA init jobs.
- **Checks**:
  - `helm lint --strict`.
  - `kubeconform -strict` against Kubernetes 1.30.0 and 1.37.0 (and the
    TLSRoute CRD).
  - conftest policies in `deploy/tests/policy`, with a self-test that
    seeded violations are caught: non-root, read-only FS, digests, no
    floating tags, resources, no host namespaces, one API pod by default with
    multiple pods allowed only for explicit NeptoneD HA modes, LoadBalancer only on request, no Ingress, exec
    probes only, a NetworkPolicy for every pod, single-IP database and
    OIDC egress, collector egress with private ranges excluded, no Secrets outside api, console
    and collector, no `subPath` on Secret mounts.
  - Contract assertions.
  - Golden files: the compose scenario must equal
    `deploy/compose/config/{api,indexer,init}.json`, except the main
    listener's bind host. Each scenario's rendered configs have a snapshot
    in `deploy/tests/golden` (`make chart-golden` rewrites them).
  - The real binaries, built from the tree, validate every rendered
    configuration.
  - Cross-field and schema rejection cases, including invalid exposure and HA settings.
- **Binary validation.** There is no dedicated "check config" subcommand.
  Every `neptone-api` subcommand loads and validates the configuration
  first. The test runs `neptone-api probe liveness` and expects the probe
  error, not `could not load validated config`. `neptone-indexer` exits 2
  for configuration errors. `neptone-console serve` checks timeouts and
  origins before it needs certificates.

`make chart-kind` creates the kind cluster `neptone-chart-test` (pinned node
image) and does a full install:

1. Builds images with tag `helm` if they are missing.
2. Generates the dev PKI with compose's own `prep.sh` and `console-prep.sh`.
3. Enforces Restricted Pod Security on the namespace.
4. Installs in bootstrap phase, then upgrades to serving.
5. Runs the scan and podcast jobs.
6. Runs compose's `smoke.sh provision` and `check` through NodePorts 8443,
   8444 and 8446, from a container on the kind network. This covers books,
   podcasts, music, transcoding and downloads, enrollment, and the
   handshake refusal suite.
7. Binds the console and probes the API through the console's
   NetworkPolicy.
8. Rotates the issuing intermediate in place and checks it is picked up
   without a restart.
9. Upgrades the operator Service from NodePort to private ClusterIP.
   Checks that the old NodePort is unreachable, an operator on the
   listener port still receives HTTP 403 and the console upstream
   probe still authenticates through the private operator Service.
10. Deletes the cluster and its test volumes.

For isolated runs, set a unique suffix and corresponding image tag.
The suffix isolates the cluster, network, volumes, kubeconfig and
temporary PKI. Use only lowercase letters, digits and hyphens and
start with a letter or digit. Choose a maximum of 24 characters.

```sh
export CHART_KIND_SUFFIX=qa-01 CHART_IMAGE_TAG=qa-01
make chart-kind
```

`CHART_KIND_KEEP=1` keeps the cluster. Run `make chart-kind-clean` with
the same suffix from the same checkout to remove it later. Cleanup
requires the ownership marker in the work directory. The smoke run
refuses pre-existing resources and leaves image tags in place.

**What only a real cluster can show:** the CSI driver's actual
`ReadWriteOncePod` fencing and lock/fsync behavior; the CNI's NetworkPolicy
enforcement for node-originated and NAT'd traffic and for IPv6; a real L4
load balancer or Gateway preserving passthrough and source addresses; node
loss and StatefulSet failover timing; restore time on representative
volumes; image signing and admission policy; and collector egress to real
public feeds. `deploy/tests/platform-evidence.md` lists the evidence to
collect.
