#!/usr/bin/env bash
# make chart-kind: install the chart on a throwaway kind cluster and run the
# compose smoke suite against it.
#
#   1. images neptone-*:$NEPTONE_IMAGE_TAG (default helm; built if missing,
#      CHART_KIND_REBUILD=1 forces), synthetic fixtures if missing
#   2. dev PKI exactly as compose: audio/deploy/compose/bin/prep.sh and
#      console-prep.sh in the devtools image, on neptone-chart-test-* volumes
#   3. kind cluster neptone-chart-test (pinned node image, NodePort range
#      opened to 8000-32767), images loaded, Secrets created from the PKI
#   4. helm install with bootstrap.enabled=true (init Job), then upgrade to
#      serving; scan and podcast-indexer Jobs from their CronJobs
#   5. smoke.sh provision + check from a container on the kind network
#      (books, podcasts, music, transcoding, enrollment, refusal suite), the
#      console bound and probed upstream through its NetworkPolicy, a TLS
#      rotation picked up without a restart
#   6. cluster and volumes deleted (CHART_KIND_KEEP=1 keeps them)
#
#   run.sh clean    delete what a previous run left behind
# CHART_KIND_SUFFIX isolates the cluster, Docker network, volumes and work
# directory. Pair it with a unique CHART_IMAGE_TAG for concurrent runs.
set -euo pipefail
cd "$(dirname "$0")/../../../.."
root=$PWD
tag=${NEPTONE_IMAGE_TAG:-helm}
suffix=${CHART_KIND_SUFFIX:-}
if [[ -n $suffix && ! $suffix =~ ^[a-z0-9][a-z0-9-]{0,23}$ ]]; then
  echo "chart-kind: invalid CHART_KIND_SUFFIX" >&2
  exit 2
fi
cluster=neptone-chart-test${suffix:+-$suffix}
network=kind
if [[ -n $suffix ]]; then
  network=$cluster
  export KIND_EXPERIMENTAL_DOCKER_NETWORK="$network"
fi
ns=neptone-kind
rel=nt
fn=$rel-neptone
node_image=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
work=$root/audio/deploy/tests/.out/kind${suffix:+-$suffix}
fixtures=$root/audio/fixtures/cache/synthetic
volumes=(pki tls bootstrap console)
bin=$(audio/deploy/tests/tools.sh helm kind kubectl | tail -n 1)
export PATH=$bin:$PATH KUBECONFIG=$work/kubeconfig

log() { printf '\n==> %s\n' "$*"; }
vol() { printf '%s-%s' "$cluster" "$1"; }

clean() {
  if [[ ! -f $work/.owner || $(cat "$work/.owner") != "$cluster" ]]; then
    echo "chart-kind: refusing cleanup without this run's ownership marker" >&2
    return 1
  fi
  if grep -qx "$cluster" <<<"$(kind get clusters)"; then kind delete cluster --name "$cluster"; fi
  local v
  for v in "${volumes[@]}"; do
    if [[ $(docker volume inspect -f '{{index .Labels "org.neptone.chart-test"}}' "$(vol "$v")" 2>/dev/null) == "$cluster" ]]; then
      docker volume rm "$(vol "$v")" >/dev/null
    fi
  done
  if [[ -n $suffix && $(docker network inspect -f '{{index .Labels "org.neptone.chart-test"}}' "$network" 2>/dev/null) == "$cluster" ]]; then
    docker network rm "$network" >/dev/null
  fi
  # Published podcast batches are read-only by design.
  if [[ -d $work ]]; then chmod -R u+w "$work"; rm -rf "$work"; fi
}

if [[ ${1:-} == clean ]]; then clean; exit 0; fi

on_exit() {
  local rc=$?
  if ((rc != 0)) && [[ -f $KUBECONFIG ]]; then
    echo "chart-kind: FAILED; diagnostics:" >&2
    kubectl -n "$ns" get pods,jobs,pvc -o wide >&2 || true
    kubectl -n "$ns" logs "statefulset/$fn-api" --tail 40 >&2 || true
  fi
  if [[ ${CHART_KIND_KEEP:-0} == 1 ]]; then
    echo "chart-kind: kept cluster $cluster (KUBECONFIG=$KUBECONFIG); run 'make chart-kind-clean' when done"
  else
    clean
  fi
  exit "$rc"
}

# Refuse collisions before creating any test resources. Do not adopt
# leftovers, even if a different checkout has the same cluster name.
[[ ! -e $work && ! -L $work ]] || { echo "chart-kind: work directory exists: $work" >&2; exit 1; }
clusters=$(kind get clusters)
containers=$(docker ps -a --format '{{.Names}}')
existing_volumes=$(docker volume ls --format '{{.Name}}')
networks=$(docker network ls --format '{{.Name}}')
if grep -qx "$cluster" <<<"$clusters" || grep -q "^$cluster-" <<<"$containers" ||
   grep -q "^$cluster-" <<<"$existing_volumes" || { [[ -n $suffix ]] && grep -qx "$network" <<<"$networks"; }; then
  echo "chart-kind: resources for $cluster already exist" >&2
  exit 1
fi

# ------------------------------------------------------------------ inputs --
log "images neptone-*:$tag and synthetic fixtures"
images=(api indexer podcast-indexer console devtools)
missing=0
for i in "${images[@]}"; do docker image inspect "neptone-$i:$tag" >/dev/null 2>&1 || missing=1; done
if ((missing)) || [[ ${CHART_KIND_REBUILD:-0} == 1 ]]; then NEPTONE_IMAGE_TAG=$tag audio/scripts/build-images.sh all; fi
[[ -f $fixtures/libraries/mixed-music/.neptone-library ]] || audio/scripts/fetch-fixtures.sh --synthetic

mkdir -p "$(dirname "$work")"
mkdir -m 0700 "$work"
printf '%s\n' "$cluster" >"$work/.owner"
trap on_exit EXIT
if [[ -n $suffix ]]; then
  docker network create --driver bridge --label "org.neptone.chart-test=$cluster" "$network" >/dev/null
fi
mkdir -p "$work/dev/bin" "$work/staging" "$work/tls" "$work/console"
# The read-only fixture mount is consumed by UID 65532 even if the host
# build uses a private umask. Its parent and credentials remain private.
chmod 0755 "$work/staging"

# --------------------------------------------------------------------- PKI --
log "dev PKI (audio/deploy/compose/bin/prep.sh, console-prep.sh)"
for v in "${volumes[@]}"; do docker volume create --label "org.neptone.chart-test=$cluster" "$(vol "$v")" >/dev/null; done
tmpfs=()
for v in state backup exchange podcast-staging podcast-reports podcast-store transcode-cache; do tmpfs+=(--tmpfs "/vol/$v"); done
devtools=(docker run --rm --name "$cluster-prep-$$" --user 0:0 --network none
  -e NEPTONE_SERVER_NAME=localhost -e NEPTONE_CONSOLE_NAME=localhost -e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)"
  -v "$root/audio/deploy/compose/bin:/opt/neptone:ro" -v "$(vol pki):/pki" -v "$(vol tls):/tls" -v "$(vol bootstrap):/bootstrap"
  -v "$(vol console):/console" -v "$work/dev:/out" "${tmpfs[@]}" "neptone-devtools:$tag")
"${devtools[@]}" bash /opt/neptone/prep.sh
"${devtools[@]}" bash /opt/neptone/console-prep.sh
# Copy the Secret material out of the volumes (keys stay under .out/kind,
# which the run deletes).
"${devtools[@]}" sh -c 'tar -C /tls -cf - . ' | tar -C "$work/tls" -xf -
"${devtools[@]}" sh -c 'tar -C /console -cf - .' | tar -C "$work/console" -xf -
"${devtools[@]}" cat /bootstrap/bootstrap.json >"$work/bootstrap.json"

# Offline podcast bundles, published atomically like compose's podcast-publish.
docker run --rm --name "$cluster-publish-$$" --network none --user "$(id -u):$(id -g)" \
  -v "$root/audio/deploy/compose/bin:/opt/neptone:ro" -v "$fixtures/podcasts/bundles:/bundles:ro" -v "$work/staging:/staging" \
  "neptone-devtools:$tag" bash /opt/neptone/publish-podcasts.sh /bundles /staging

# Refusal suite binary for smoke.sh (static, the Docker VM's architecture).
arch=$(docker info --format '{{.Architecture}}')
case "$arch" in aarch64 | arm64) goarch=arm64 ;; x86_64 | amd64) goarch=amd64 ;; *) echo "unsupported docker arch $arch" >&2; exit 1 ;; esac
GOOS=linux GOARCH=$goarch CGO_ENABLED=0 GOFLAGS=-buildvcs=false go test -c -tags neptone_e2e -o "$work/dev/bin/refusal.test" ./audio/deploy/compose/e2e

# ----------------------------------------------------------------- cluster --
log "kind cluster $cluster ($node_image)"
cat >"$work/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
nodes:
  - role: control-plane
    extraMounts:
      - {hostPath: "$fixtures/libraries", containerPath: /fixtures/libraries, readOnly: true}
      - {hostPath: "$work/staging", containerPath: /fixtures/staging, readOnly: true}
kubeadmConfigPatches:
  - |
    kind: ClusterConfiguration
    apiServer:
      extraArgs:
        - name: service-node-port-range
          value: "8000-32767"
EOF
kind create cluster --name "$cluster" --image "$node_image" --config "$work/kind.yaml" --kubeconfig "$KUBECONFIG" --wait 120s
for i in "${images[@]}"; do
  [[ $i == devtools ]] && continue
  kind load docker-image --name "$cluster" "neptone-$i:$tag"
done
node_ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$cluster-control-plane")
subnet=$(docker network inspect "$network" -f '{{range .IPAM.Config}}{{.Subnet}} {{end}}' | tr ' ' '\n' | awk '/\./ {print; exit}')

kubectl create namespace "$ns"
kubectl label namespace "$ns" pod-security.kubernetes.io/enforce=restricted pod-security.kubernetes.io/enforce-version=latest
k() { kubectl -n "$ns" "$@"; }
k create secret generic neptone-server-tls --from-file=cert.pem="$work/tls/cert.pem" --from-file=key.pem="$work/tls/key.pem"
k create secret generic neptone-trust --from-file="$work/tls/server-ca.pem" --from-file="$work/tls/listener-ca.pem" --from-file="$work/tls/operator-ca.pem"
k create secret generic neptone-issuing --from-file="$work/tls/issuing-ca.pem" --from-file="$work/tls/issuing-key.pem"
k create secret generic neptone-bootstrap --from-file=bootstrap.json="$work/bootstrap.json"
k create secret generic neptone-console-web --from-file=tls.crt="$work/console/web-cert.pem" --from-file=tls.key="$work/console/web-key.pem" --from-file=ca.crt="$work/console/web-ca.pem"
k create secret generic neptone-console-api --from-file=cert.pem="$work/console/api-cert.pem" --from-file=key.pem="$work/console/api-key.pem"
k create secret generic neptone-console-bootstrap --from-file=bootstrap-secret="$work/console/bootstrap-secret"
# Static claims over the node's fixture mounts: media (mounted read-only by
# the chart) and the pre-published podcast staging tree.
static_claim() { # name node-path
  k apply -f - <<EOF
apiVersion: v1
kind: PersistentVolume
metadata: {name: $ns-$1}
spec:
  capacity: {storage: 1Gi}
  accessModes: [ReadWriteOnce]
  persistentVolumeReclaimPolicy: Retain
  storageClassName: ""
  claimRef: {namespace: $ns, name: kind-$1}
  hostPath: {path: $2, type: Directory}
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata: {name: kind-$1}
spec:
  accessModes: [ReadWriteOnce]
  storageClassName: ""
  volumeName: $ns-$1
  resources: {requests: {storage: 1Gi}}
EOF
}
static_claim media /fixtures/libraries
static_claim podcast-staging /fixtures/staging

values=(-f audio/deploy/tests/kind/values.yaml
  --set "images.api.tag=$tag,images.indexer.tag=$tag,images.podcastIndexer.tag=$tag,images.podcastCollector.tag=$tag,images.console.tag=$tag"
  --set-json "admin.allowedSources=[{\"cidr\":\"$subnet\"}]"
  --set-json "api.allowedSources=[{\"cidr\":\"$subnet\"}]" --set-json "api.enrollmentAllowedSources=[{\"cidr\":\"$subnet\"}]")

# ------------------------------------------------------------------ install --
log "helm install: bootstrap phase (neptone-api init)"
helm install "$rel" audio/deploy/helm/neptone -n "$ns" "${values[@]}" --set bootstrap.enabled=true --set bootstrap.secretName=neptone-bootstrap
k wait --for=condition=complete "job/$fn-init" --timeout=180s
k logs "job/$fn-init" | tail -n 3

log "helm upgrade: serving phase"
helm upgrade "$rel" audio/deploy/helm/neptone -n "$ns" "${values[@]}" --wait --timeout 5m
k get statefulset,deployment,pods -o wide
[[ "$(k get statefulset "$fn-api" -o jsonpath='{.spec.replicas}')" == 1 ]]

log "scan + podcast inspection (Jobs from the CronJobs)"
k create job --from="cronjob/$fn-scan" scan-1
k create job --from="cronjob/$fn-pindex" pindex-1
k wait --for=condition=complete job/scan-1 job/pindex-1 --timeout=300s
k logs job/scan-1 | tail -n 4

# --------------------------------------------------------------------- smoke --
smoke() {
  docker run --rm --name "$cluster-smoke-$$" --network "$network" --add-host "api:$node_ip" --user "$(id -u):$(id -g)" \
    --read-only --cap-drop ALL --security-opt no-new-privileges:true --tmpfs /tmp:mode=1777 \
    -e HOME=/tmp -e NEPTONE_SERVER_NAME=localhost -e NEPTONE_OPERATOR_PORT=8446 \
    -v "$root/audio/deploy/compose/bin:/opt/neptone:ro" -v "$work/dev:/out:ro" -v "$work/dev/devices:/devices:ro" -v "$work/dev/console:/console:ro" \
    "neptone-devtools:$tag" bash "/opt/neptone/$1" "${@:2}"
}
log "smoke: provision devices (operator over strict mTLS through the NodePort)"
smoke smoke.sh provision
log "smoke: check (books, podcasts, music, transcoding, enrollment, refusals)"
smoke smoke.sh check

log "console: bind its identity, probe the API through the console NetworkPolicy"
smoke console-provision.sh
k exec "audio/deploy/$fn-console" -- /usr/local/bin/neptone-console probe -upstream
echo "console: upstream probe OK (console -> API strict mTLS, DNS + 8446 egress only)"

log "TLS rotation without restart: replace the issuing pair in place"
restarts=$(k get pod "$fn-api-0" -o jsonpath='{.status.containerStatuses[0].restartCount}')
uid=$(k get pod "$fn-api-0" -o jsonpath='{.metadata.uid}')
"${devtools[@]}" sh -c 'neptone-pki intermediate -ca /pki/listener-ca -dir /tmp/new -days 90 >/dev/null && tar -C /tmp/new -cf - issuing-ca.pem issuing-key.pem' | tar -C "$work/tls" -xf -
k create secret generic neptone-issuing --from-file="$work/tls/issuing-ca.pem" --from-file="$work/tls/issuing-key.pem" --dry-run=client -o yaml | k apply -f -
rotated=
for ((i = 0; i < 60; i++)); do
  rotated=$(k logs "$fn-api-0" --since=5m | grep '"tls_bundle_rotated"' || true)
  [[ -n $rotated ]] && break
  sleep 5
done
[[ -n $rotated ]] || { echo "API did not log tls_bundle_rotated within 5 min" >&2; exit 1; }
echo "$rotated" | tail -n 1
[[ "$(k get pod "$fn-api-0" -o jsonpath='{.metadata.uid}')" == "$uid" ]]
[[ "$(k get pod "$fn-api-0" -o jsonpath='{.status.containerStatuses[0].restartCount}')" == "$restarts" ]]
smoke smoke.sh enroll-test
echo "rotation: picked up in place (same pod, no restart); enrollment works with the new intermediate"

log "switch operator API to private: remove NodePort, retain the console route"
helm upgrade "$rel" audio/deploy/helm/neptone -n "$ns" "${values[@]}" \
  --set admin.profile=private,admin.service.type=ClusterIP,admin.service.nodePort=0 \
  --set-json 'admin.allowedSources=[]' --wait --timeout 3m
[[ "$(k get svc "$fn-admin" -o jsonpath='{.spec.type}')" == ClusterIP ]]
[[ -z "$(k get svc "$fn-admin" -o jsonpath='{.spec.ports[0].nodePort}')" ]]
smoke smoke.sh private-admin
k exec "audio/deploy/$fn-console" -- /usr/local/bin/neptone-console probe -upstream
log "chart-kind: PASS"
