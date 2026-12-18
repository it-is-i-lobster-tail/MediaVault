#!/usr/bin/env bash
# The cluster test (CI job `chart`): the chart on a kind cluster.
#
#   deploy/test/kind.sh                 build everything, run, clean up
#   deploy/test/kind.sh --prepare-prev DIR
#                                       write the "previous release" source
#                                       into DIR and print the commit
#
# The previous release is PREV_REF if set, else the newest v* tag, else HEAD
# itself: until a release is tagged the schema is one file edited in place,
# so no earlier commit's database can be upgraded. When its tree has the chart and the
# image build (core/deploy/chart/mediavault, video/deploy/docker), it is installed as it
# was: its own chart and its own images, and step 4 upgrades both. When it
# does not (main before phase 5), it is built with this branch's
# deploy/docker and Makefile and installed with this branch's chart, so
# step 4 upgrades the images only; the script says so. When the previous
# release is HEAD itself (no tag yet), the upgrade is vacuous and the script
# says that too.
#
# helm, kubectl and kind run only inside the mediavault-k8s-tools image
# (deploy/test/k8s-tools), which drives the host's Docker through its socket
# with --network host; the script re-runs itself there. Nothing is installed
# on the host.
#
# Steps:
#  1. images (current and previous release, the test driver), a kind cluster
#     with Calico whose NetworkPolicy enforcement is checked, a namespace
#     enforcing the restricted Pod Security Standard (checked too), images
#     loaded;
#  2. the fake OIDC issuer behind TLS, the fixture library on the node, the
#     chart installed with the previous release's images;
#  3. the smoke in a pod through the shipped mediavaultctl: sign in, claim the
#     setup code, create libraries, scan (probes, keyframes, artwork),
#     browse, play direct, HLS copy and software transcode, user data;
#  4. helm upgrade to the current images, the smoke again, checking the same
#     user, libraries and user data survived and saying whether the
#     database was migrated; the watcher's settings and inotify, and a
#     change on the node starting a scan;
#  5. isolation probes: pods carrying the worker's and the server's labels,
#     and pods without them, each reaching only what the policies allow; the
#     worker pod's token and root filesystem;
#  6. the backup CronJob triggered once, a verified backup file on its claim.
#
# Environment:
#   KIND_PREBUILT=1    use SERVER_IMAGE, WORKER_IMAGE, PREV_SERVER_IMAGE and
#                      PREV_WORKER_IMAGE as they are (CI builds them with a
#                      cache); else they are built here
#   PREV_REF           the previous release's commit (default: the newest
#                      v* tag, else HEAD)
#   KEEP_CLUSTER=1     leave the cluster running at the end
#   KIND_TOOLS_IMAGE   the tooling image, if already built
set -euo pipefail

cd "$(dirname "$0")/../.."
# The git repository is MediaVault; the video service is its video/ tree.
ROOT=$(cd .. && pwd)

git_() { git -c safe.directory='*' "$@"; }

# resolve_prev sets PREV_COMMIT, PREV_WHAT (how it was chosen) and
# PREV_MODE: release (its own chart and images) or images (its images with
# this branch's chart and build glue).
resolve_prev() {
	local tag
	if [ -n "${PREV_REF:-}" ]; then
		PREV_COMMIT=$(git_ rev-parse "$PREV_REF^{commit}")
		PREV_WHAT="PREV_REF $PREV_REF"
	elif tag=$(git_ for-each-ref --count=1 --sort=-v:refname --format='%(refname:short)' 'refs/tags/v*') && [ -n "$tag" ]; then
		PREV_COMMIT=$(git_ rev-parse "$tag^{commit}")
		PREV_WHAT="release tag $tag"
	else
		PREV_COMMIT=$(git_ rev-parse HEAD)
		PREV_WHAT="HEAD (no release tag yet)"
	fi
	# A commit from before the video service came to MediaVault has nothing
	# to install: the upgrade starts from HEAD instead (and says so).
	if ! git_ cat-file -e "$PREV_COMMIT:video/cmd/mediavault-video" 2>/dev/null; then
		PREV_WHAT="$PREV_WHAT (${PREV_COMMIT:0:12} has no video service; using HEAD)"
		PREV_COMMIT=$(git_ rev-parse HEAD)
	fi
	if git_ cat-file -e "$PREV_COMMIT:core/deploy/chart/mediavault/Chart.yaml" 2>/dev/null &&
		git_ cat-file -e "$PREV_COMMIT:video/deploy/docker" 2>/dev/null; then
		PREV_MODE=release
	else
		PREV_MODE=images
	fi
}

# prev_notes prints, on stderr, what the upgrade step can and cannot prove.
prev_notes() {
	echo "previous release: $PREV_WHAT, ${PREV_COMMIT:0:12}" >&2
	if [ "$PREV_MODE" = release ]; then
		echo "previous release installed with its own chart and images; the upgrade step upgrades both" >&2
	else
		echo "NOTE: the previous release has no chart or image build of its own: it is built with this branch's deploy/docker and Makefile and installed with THIS BRANCH'S CHART, so the upgrade step upgrades the images only, not the chart" >&2
	fi
	if [ "$PREV_COMMIT" = "$(git_ rev-parse HEAD)" ]; then
		echo "NOTE: the previous release is HEAD itself (no release is tagged yet): previous and current are the same commit, so the upgrade step is VACUOUS (it proves only that helm upgrade of an unchanged release succeeds)" >&2
	fi
}

# The previous release's source. Without a build of its own (main before
# phase 5) it gets today's build glue: no deploy/ there, and its Makefile
# lacks the per-image targets.
prepare_prev() {
	local dir=$1
	resolve_prev
	mkdir -p "$dir"
	git_ -C "$ROOT" archive "$PREV_COMMIT" | tar -x -C "$dir"
	if [ "$PREV_MODE" = images ]; then
		rm -rf "$dir/video/deploy/docker"
		mkdir -p "$dir/video/deploy"
		cp -R deploy/docker "$dir/video/deploy/docker"
		cp Makefile "$dir/video/Makefile"
	fi
	prev_notes
	echo "$PREV_COMMIT"
}

if [ "${1:-}" = --prepare-prev ]; then
	prepare_prev "${2:?usage: kind.sh --prepare-prev DIR}"
	exit 0
fi

# ---------------------------------------------------------------- re-run in the tooling image
if [ -z "${KIND_SH_INSIDE:-}" ]; then
	TOOLS_IMAGE=${KIND_TOOLS_IMAGE:-mediavault-k8s-tools}
	if ! docker image inspect "$TOOLS_IMAGE" >/dev/null 2>&1; then
		docker build -q -t "$TOOLS_IMAGE" deploy/test/k8s-tools >/dev/null
	fi
	# In a git worktree, .git is a file naming a directory of the main
	# checkout's repository: mount that repository at its own path too.
	GITMOUNT=()
	common=$(git_ rev-parse --path-format=absolute --git-common-dir)
	case $common in "$ROOT"/*) ;; *) GITMOUNT=(-v "$common:$common:ro") ;; esac
	exec docker run --rm --init --network host \
		-v "${DOCKER_SOCK:-/var/run/docker.sock}:/var/run/docker.sock" \
		-v "$ROOT:/work:ro" -w /work/video "${GITMOUNT[@]}" \
		-e KIND_SH_INSIDE=1 -e KIND_PREBUILT -e PREV_REF -e KEEP_CLUSTER \
		-e SERVER_IMAGE -e WORKER_IMAGE -e PREV_SERVER_IMAGE -e PREV_WORKER_IMAGE \
		"$TOOLS_IMAGE" bash deploy/test/kind.sh "$@"
fi

# ---------------------------------------------------------------- inside
CLUSTER=mediavault-test
NODE=$CLUSTER-control-plane
NS=mediavault
REL=cm
FULL=$REL-mediavault
SERVER_IMAGE=${SERVER_IMAGE:-mediavault:kind}
WORKER_IMAGE=${WORKER_IMAGE:-mediavault-media:kind}
PREV_SERVER_IMAGE=${PREV_SERVER_IMAGE:-mediavault:kind-prev}
PREV_WORKER_IMAGE=${PREV_WORKER_IMAGE:-mediavault-media:kind-prev}
DRIVER=mediavault-kind-driver:cur
PREV_DRIVER=mediavault-kind-driver:prev
FXTOOLS=mediavault-smoke-tools:kind
TMP=$(mktemp -d)
export KUBECONFIG=$TMP/kubeconfig
SECONDS=0
STEPS=()
step_name=""
step_start=0

step() {
	[ -n "$step_name" ] && STEPS+=("$(printf '%4ds  %s' $((SECONDS - step_start)) "$step_name")")
	step_name=$*
	step_start=$SECONDS
	printf '\n== %s (%ds)\n' "$*" "$SECONDS"
}

diagnose() {
	echo "---- diagnostics ----"
	kubectl get nodes -o wide || return 0
	kubectl get all,pvc,networkpolicy,cronjob,job,configmap,secret -n "$NS" -o wide || true
	kubectl get pv -o wide || true
	echo "---- events ----"
	kubectl get events -A --sort-by=.lastTimestamp | tail -n 80 || true
	for p in $(kubectl get pods -n "$NS" -o name 2>/dev/null); do
		echo "---- $p ----"
		kubectl describe -n "$NS" "$p" | sed -n '/^Containers:/,/^Events:/p' | grep -E 'State|Reason|Exit Code|Ready|Restart' || true
		kubectl logs -n "$NS" "$p" --all-containers --tail=200 || true
		kubectl logs -n "$NS" "$p" --all-containers --previous --tail=50 2>/dev/null || true
	done
}

cleanup() {
	rc=$?
	if [ $rc -ne 0 ]; then
		diagnose
	fi
	[ -n "$step_name" ] && STEPS+=("$(printf '%4ds  %s' $((SECONDS - step_start)) "$step_name")")
	if [ "${KEEP_CLUSTER:-}" = 1 ]; then
		echo "cluster $CLUSTER kept; kubeconfig: kind get kubeconfig --name $CLUSTER"
	else
		kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
	fi
	docker rm -f "$CLUSTER-fx" "$CLUSTER-gencert" >/dev/null 2>&1 || true
	rm -rf "$TMP"
	echo
	echo "step durations:"
	printf '  %s\n' "${STEPS[@]}"
	if [ $rc -eq 0 ]; then
		echo "kind.sh: PASS in ${SECONDS}s"
	else
		echo "kind.sh: FAIL (exit $rc) after ${SECONDS}s in: $step_name"
	fi
	exit $rc
}
trap cleanup EXIT

fail() {
	echo "kind.sh: $*" >&2
	exit 1
}

repo_of() { echo "${1%:*}"; }
tag_of() { echo "${1##*:}"; }

# copy_out IMAGE PATH DIR: a file from an image (no shell needed in it).
copy_out() {
	local id
	id=$(docker create "$1")
	docker cp "$id:$2" "$3" >/dev/null
	docker rm "$id" >/dev/null
}

# A pod that passes the restricted Pod Security Standard. pod NAME LABELS
# IMAGE [VOLUME_YAML MOUNT_YAML] -- ARGS...; LABELS and the YAML pieces are
# JSON (valid flow YAML).
pod() {
	local name=$1 labels=$2 image=$3 volumes='[]' mounts='[]'
	shift 3
	if [ "$1" != -- ]; then
		volumes=$1 mounts=$2
		shift 2
	fi
	shift
	local args
	args=$(jq -cn '$ARGS.positional' --args -- "$@")
	cat <<EOF
apiVersion: v1
kind: Pod
metadata:
  name: $name
  labels: $labels
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  enableServiceLinks: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    fsGroup: 65532
    seccompProfile: {type: RuntimeDefault}
  containers:
    - name: main
      image: $image
      imagePullPolicy: Never
      args: $args
      env: [{name: HOME, value: /tmp}]
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: {drop: [ALL]}
      volumeMounts: $(jq -c '. + [{"name":"tmp","mountPath":"/tmp"}]' <<<"$mounts")
  volumes: $(jq -c '. + [{"name":"tmp","emptyDir":{"sizeLimit":"256Mi"}}]' <<<"$volumes")
EOF
}

# run_pod NAMESPACE NAME TIMEOUT < manifest: runs a pod to completion,
# prints its log, and fails unless it succeeded. The log is kept in
# $TMP/NAME.log.
run_pod() {
	local ns=$1 name=$2 timeout=$3 phase="" start=$SECONDS
	kubectl apply -n "$ns" -f - >/dev/null
	while [ $((SECONDS - start)) -lt "$timeout" ]; do
		phase=$(kubectl get pod -n "$ns" "$name" -o jsonpath='{.status.phase}' 2>/dev/null || true)
		case $phase in Succeeded | Failed) break ;; esac
		sleep 1
	done
	kubectl logs -n "$ns" "$name" >"$TMP/$name.log" 2>&1 || true
	sed "s/^/  [$name] /" "$TMP/$name.log"
	case $phase in
	Succeeded)
		kubectl delete pod -n "$ns" "$name" --wait=false >/dev/null
		;;
	*)
		kubectl describe pod -n "$ns" "$name" | tail -n 20
		fail "pod $name: $phase after $((SECONDS - start))s"
		;;
	esac
}

# The live pod of a component (not one still terminating after a rollout).
live_pod() {
	kubectl get pod -n "$NS" -l "app.kubernetes.io/instance=$REL,app.kubernetes.io/component=$1" -o json |
		jq -r '[.items[] | select(.metadata.deletionTimestamp == null and any(.status.conditions[]?; .type == "Ready" and .status == "True"))] | if length == 1 then .[0].metadata.name else error("\(length) live pods, want one") end'
}
server_pod() { live_pod server; }
worker_pod() { live_pod media; }

wait_rollout() {
	kubectl rollout status -n "$NS" "deploy/$FULL" --timeout=300s
	kubectl rollout status -n "$NS" "deploy/$FULL-media" --timeout=300s
	# A rolled-out worker Deployment may still have its old pod terminating.
	local start=$SECONDS
	until server_pod >/dev/null 2>&1 && worker_pod >/dev/null 2>&1; do
		[ $((SECONDS - start)) -lt 120 ] || fail "old pods still terminating"
		sleep 1
	done
}

# ================================================================ 1
step "1. images"
SHA=$(git_ rev-parse --short=12 HEAD)
resolve_prev
PREV_SHA=$PREV_COMMIT
echo "current $SHA"
prev_notes 2>&1
PREV_CHART=../core/deploy/chart/mediavault
if [ "$PREV_MODE" = release ]; then
	mkdir -p "$TMP/prev-chart"
	git_ -C "$ROOT" archive "$PREV_COMMIT" core/deploy/chart/mediavault | tar -x -C "$TMP/prev-chart"
	PREV_CHART=$TMP/prev-chart/core/deploy/chart/mediavault
	# Both charts may carry the same version until a release bumps it, so
	# helm history cannot show the chart changed: say how much did.
	n=$(diff -rq "$PREV_CHART" ../core/deploy/chart/mediavault | wc -l || true)
	echo "charts: the previous release's (${PREV_COMMIT:0:12}) and the current one differ in $n files"
fi
if [ "${KIND_PREBUILT:-}" != 1 ]; then
	docker build -q --load -f ../core/deploy/docker/mediavault.Dockerfile --build-arg VERSION="kind-$SHA" -t "$SERVER_IMAGE" .. >/dev/null
	docker build -q --load -f deploy/docker/mediavault-media.Dockerfile -t "$WORKER_IMAGE" .. >/dev/null
	prepare_prev "$TMP/prev" >/dev/null 2>&1
	docker build -q --load -f "$TMP/prev/core/deploy/docker/mediavault.Dockerfile" --build-arg VERSION="kind-prev-${PREV_SHA:0:12}" -t "$PREV_SERVER_IMAGE" "$TMP/prev" >/dev/null
	docker build -q --load -f "$TMP/prev/video/deploy/docker/mediavault-media.Dockerfile" -t "$PREV_WORKER_IMAGE" "$TMP/prev" >/dev/null
	rm -rf "$TMP/prev"
fi
for img in "$SERVER_IMAGE" "$WORKER_IMAGE" "$PREV_SERVER_IMAGE" "$PREV_WORKER_IMAGE"; do
	docker image inspect "$img" >/dev/null || fail "image $img missing"
done
# The driver, with each release's own mediavaultctl.
for which in cur prev; do
	if [ $which = cur ]; then s=$SERVER_IMAGE w=$WORKER_IMAGE d=$DRIVER; else s=$PREV_SERVER_IMAGE w=$PREV_WORKER_IMAGE d=$PREV_DRIVER; fi
	mkdir -p "$TMP/bins-$which"
	copy_out "$s" /mediavaultctl "$TMP/bins-$which/"
	copy_out "$w" /usr/local/bin/ffprobe "$TMP/bins-$which/"
	docker build -q --load -f deploy/test/kind-driver.Dockerfile --build-context "bins=$TMP/bins-$which" -t "$d" .. >/dev/null
done
docker build -q --load -f deploy/test/images-smoke.Dockerfile -t "$FXTOOLS" .. >/dev/null
docker image ls --format '{{.Repository}}:{{.Tag}} {{.Size}}' | grep -E "^($(repo_of "$SERVER_IMAGE")|$(repo_of "$WORKER_IMAGE")|mediavault-kind-driver):" || true

step "1. kind cluster (Calico)"
# kindnet, kind's own CNI, enforces NetworkPolicy but always passes DNS and
# a pod's traffic to its own node (kind's API server), so Calico instead
# (pinned in the tooling image).
kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
cat >"$TMP/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  podSubnet: 192.168.0.0/16
EOF
kind create cluster --name "$CLUSTER" --kubeconfig "$KUBECONFIG" --config "$TMP/kind.yaml"
kubectl apply --server-side -f /opt/calico/calico.yaml >/dev/null
kubectl rollout status -n kube-system ds/calico-node --timeout=300s
kubectl wait --for=condition=Ready node --all --timeout=180s >/dev/null
kubectl rollout status -n kube-system deploy/coredns --timeout=180s
kubectl version | sed 's/^/  /'
kind load docker-image --name "$CLUSTER" "$SERVER_IMAGE" "$WORKER_IMAGE" "$PREV_SERVER_IMAGE" "$PREV_WORKER_IMAGE" "$DRIVER" "$PREV_DRIVER" >/dev/null

API_IP=$(kubectl get svc -n default kubernetes -o jsonpath='{.spec.clusterIP}')
API_EP=$(kubectl get endpointslice -n default -l kubernetes.io/service-name=kubernetes -o jsonpath='{.items[0].endpoints[0].addresses[0]}:{.items[0].ports[0].port}')
DNS=kubernetes.default.svc.cluster.local
NET=1.1.1.1:443

step "1. NetworkPolicy enforcement"
# Not assumed from the CNI: a pod reaches a server, DNS, the API server (its
# service and the node it listens on) and the internet; under deny policies
# it reaches none of them.
kubectl create namespace np-check >/dev/null
pod np-target '{"app":"np-target"}' "$DRIVER" -- listen :8000 | kubectl apply -n np-check -f - >/dev/null
kubectl wait -n np-check pod/np-target --for=condition=Ready --timeout=120s >/dev/null
TARGET_IP=$(kubectl get pod -n np-check np-target -o jsonpath='{.status.podIP}')
checks() { echo "$1:http:http://$TARGET_IP:8000/" "$1:dns:$DNS" "$1:tcp:$API_IP:443" "$1:tcp:$API_EP" "$1:tcp:$NET"; }
# shellcheck disable=SC2046
pod np-before '{"app":"np-client"}' "$DRIVER" -- probe $(checks ok) | run_pod np-check np-before 60
kubectl apply -n np-check -f - >/dev/null <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: deny-target}
spec:
  podSelector: {matchLabels: {app: np-target}}
  policyTypes: [Ingress]
---
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: deny-client}
spec:
  podSelector: {matchLabels: {app: np-client}}
  policyTypes: [Egress]
EOF
sleep 3
# shellcheck disable=SC2046
pod np-after '{"app":"np-client"}' "$DRIVER" -- probe $(checks blocked) | run_pod np-check np-after 60
kubectl delete namespace np-check --wait=false >/dev/null
echo "NetworkPolicy is enforced for pods, DNS, the API server and the internet"

step "1. restricted namespace"
kubectl create namespace "$NS" >/dev/null
kubectl label namespace "$NS" >/dev/null \
	pod-security.kubernetes.io/enforce=restricted pod-security.kubernetes.io/enforce-version=latest \
	pod-security.kubernetes.io/warn=restricted pod-security.kubernetes.io/audit=restricted
# Enforced, not only labelled: a pod breaking the standard is refused.
if out=$(kubectl run -n "$NS" pss-check --image="$DRIVER" --restart=Never --dry-run=server -- ls / 2>&1); then
	fail "a pod violating the restricted standard was admitted: $out"
fi
grep -q 'violates PodSecurity "restricted' <<<"$out" || fail "unexpected refusal: $out"
echo "restricted Pod Security Standard enforced on $NS"

# ================================================================ 2
step "2. issuer, fixtures, install (previous release)"
id=$(docker create --name "$CLUSTER-gencert" "$DRIVER" gencert -out /tmp/certs -hosts "issuer.$NS.svc,issuer.$NS.svc.cluster.local")
docker start -a "$id" >/dev/null
docker cp "$id:/tmp/certs" "$TMP/" >/dev/null
docker rm "$id" >/dev/null
kubectl create configmap -n "$NS" issuer-ca --from-file=ca.crt="$TMP/certs/ca.crt" >/dev/null
kubectl create secret tls -n "$NS" issuer-tls --cert="$TMP/certs/tls.crt" --key="$TMP/certs/tls.key" >/dev/null
kubectl create secret generic -n "$NS" oidc --from-literal=client-secret="$(head -c 32 /dev/urandom | base64 | tr -d '\n/+=')" >/dev/null
kubectl create secret generic -n "$NS" auth-key --from-literal=auth-key="$(head -c 48 /dev/urandom | base64 | tr -d '\n')" >/dev/null
pod issuer '{"app.kubernetes.io/name":"mediavault-kind-issuer"}' "$DRIVER" \
	'[{"name":"tls","secret":{"secretName":"issuer-tls"}},{"name":"oidc","secret":{"secretName":"oidc"}}]' \
	'[{"name":"tls","mountPath":"/tls","readOnly":true},{"name":"oidc","mountPath":"/oidc","readOnly":true}]' \
	-- issuer -listen :8443 -url "https://issuer.$NS.svc:8443" -cert /tls/tls.crt -key /tls/tls.key -client-secret-file /oidc/client-secret |
	kubectl apply -n "$NS" -f - >/dev/null
kubectl apply -n "$NS" -f - >/dev/null <<EOF
apiVersion: v1
kind: Service
metadata: {name: issuer}
spec:
  selector: {app.kubernetes.io/name: mediavault-kind-issuer}
  ports: [{name: https, port: 8443, targetPort: 8443}]
EOF

# The fixture library on the node, mounted through the chart's hostPath
# media root (a static PV; the pods see only a PVC).
docker rm -f "$CLUSTER-fx" >/dev/null 2>&1 || true
docker run --name "$CLUSTER-fx" --user 65532:65532 -e HOME=/tmp --network none "$FXTOOLS" \
	fixtures -out /tmp/fixtures -only 'codecs/*,movies/Big Buck Bunny (2008)/*,movies/Surround Sound (2016)/*,movies/Corrupt Text (2001)/*' >/dev/null
docker cp "$CLUSTER-fx:/tmp/fixtures" - | docker cp - "$NODE:/"
docker rm "$CLUSTER-fx" >/dev/null
docker exec "$NODE" chmod -R a+rX /fixtures
echo "fixtures: $(docker exec "$NODE" find /fixtures -type f | wc -l) files on the node"

kubectl wait -n "$NS" pod/issuer --for=condition=Ready --timeout=120s >/dev/null

# The values are two files. values-base.yaml holds only what every chart
# since the previous release accepts (its schema refuses unknown keys), and
# is used for the install with the previous release's chart. When the
# previous release is a tag, keep this file to values that existed at that
# tag. values-current.yaml holds what the current chart added (phase 6:
# sign-in, watching, scheduled scans) and any key the current chart
# requires; it is applied only at the upgrade to the current chart, which is
# how an operator meets new settings. (No Ingress is enabled, so the
# trusted-proxy guard needs nothing here.)
cat >"$TMP/values-base.yaml" <<EOF
server:
  image: {pullPolicy: Never}
  publicURL: http://127.0.0.1:8080
  logFormat: json
  oidc:
    issuer: https://issuer.$NS.svc:8443
    clientID: mediavault
    clientSecret: {existingSecret: oidc, key: client-secret}
  caBundle: {configMap: issuer-ca, key: ca.crt}
worker:
  image: {pullPolicy: Never}
  resources:
    requests: {cpu: 100m, memory: 256Mi}
    limits: {cpu: "2", memory: 2Gi}
  scratch: {sizeLimit: 2Gi}
media:
  allowHostPath: true
  roots:
    - name: fx
      hostPath: {path: /fixtures}
persistence:
  data: {size: 1Gi}
backup:
  enabled: true
  keep: 2
  claim: {size: 1Gi}
networkPolicy:
  # The test driver stands in for the ingress controller.
  extraIngressFrom:
    - podSelector: {matchLabels: {app.kubernetes.io/name: mediavault-kind-driver}}
  # The in-cluster fake issuer (and the relay that is never contacted).
  extraEgress:
    - to:
        - podSelector: {matchLabels: {app.kubernetes.io/name: mediavault-kind-issuer}}
      ports: [{port: 8443, protocol: TCP}, {port: 587, protocol: TCP}]
EOF
cat >"$TMP/values-current.yaml" <<EOF
server:
  # The phase 6 settings. The auth key comes from a Secret. No relay
  # runs: nothing here sends mail, so the SMTP values prove only that the
  # server accepts them and their CA mount.
  authKey: {existingSecret: auth-key, key: auth-key}
  smtp:
    addr: relay.$NS.svc:587
    from: MediaVault <media@example.com>
    caBundle: {configMap: issuer-ca, key: ca.crt}
  # inotify on the node's hostPath root; a 2 s quiet period so step 4's
  # change starts its scan at once (nothing changes during the smokes);
  # the slow poll (10 x 30 s) cannot be what notices it. No scheduled
  # scans: one landing in a smoke would refuse its manual scan.
  watch: {mode: auto, pollInterval: 30s, quiet: 2s, maxDirs: 5000}
  scanInterval: "0"
EOF
images() {
	echo --set "server.image.repository=$(repo_of "$1")" --set "server.image.tag=$(tag_of "$1")" \
		--set "worker.image.repository=$(repo_of "$2")" --set "worker.image.tag=$(tag_of "$2")"
}
# Both value sets are checked against the chart that will get them before
# anything is installed, so a value one chart lacks fails here, naming the
# file to change, rather than as a failed install or upgrade.
# shellcheck disable=SC2046
if ! out=$(helm template "$REL" "$PREV_CHART" -n "$NS" -f "$TMP/values-base.yaml" $(images "$PREV_SERVER_IMAGE" "$PREV_WORKER_IMAGE") 2>&1 >/dev/null); then
	fail "the previous release's chart ($PREV_WHAT) refuses values-base.yaml: move the values it lacks from the values-base.yaml heredoc to the values-current.yaml heredoc in deploy/test/kind.sh: $out"
fi
# shellcheck disable=SC2046
if ! out=$(helm template "$REL" ../core/deploy/chart/mediavault -n "$NS" -f "$TMP/values-base.yaml" -f "$TMP/values-current.yaml" $(images "$SERVER_IMAGE" "$WORKER_IMAGE") 2>&1 >/dev/null); then
	fail "the current chart refuses values-base.yaml plus values-current.yaml (heredocs in deploy/test/kind.sh): $out"
fi
# shellcheck disable=SC2046
helm install "$REL" "$PREV_CHART" -n "$NS" -f "$TMP/values-base.yaml" $(images "$PREV_SERVER_IMAGE" "$PREV_WORKER_IMAGE") --timeout 5m
wait_rollout
kubectl get pods -n "$NS" -o wide

# ================================================================ 3
step "3. smoke (previous release)"
code=""
for _ in $(seq 30); do
	code=$(kubectl logs -n "$NS" "deploy/$FULL" | grep -o '"setup_code":"[^"]*"' | tail -n 1 | cut -d'"' -f4 || true)
	[ -n "$code" ] && break
	sleep 1
done
[ -n "$code" ] || fail "the server logged no setup code"
DRIVER_POD_LABELS='{"app.kubernetes.io/name":"mediavault-kind-driver"}'
CA_VOL='[{"name":"ca","configMap":{"name":"issuer-ca"}}]'
CA_MOUNT='[{"name":"ca","mountPath":"/ca","readOnly":true}]'
pod smoke-1 "$DRIVER_POD_LABELS" "$PREV_DRIVER" "$CA_VOL" "$CA_MOUNT" -- \
	cluster -server "$FULL.$NS.svc:8080" -ca /ca/ca.crt -setup-code "$code" | run_pod "$NS" smoke-1 900
STATE=$(grep -o 'kind-smoke-state: .*' "$TMP/smoke-1.log" | head -n 1 | cut -d' ' -f2-)
[ -n "$STATE" ] || fail "the first smoke printed no state"
SERVER_POD_1=$(server_pod)

# ================================================================ 4
if [ "$PREV_MODE" = release ]; then
	step "4. upgrade to the current chart and images"
else
	step "4. upgrade to the current images (the chart is unchanged: see the note in step 1)"
fi
prev_notes 2>&1
# shellcheck disable=SC2046
helm upgrade "$REL" ../core/deploy/chart/mediavault -n "$NS" -f "$TMP/values-base.yaml" -f "$TMP/values-current.yaml" $(images "$SERVER_IMAGE" "$WORKER_IMAGE") --timeout 5m
wait_rollout
SERVER_POD_2=$(server_pod)
[ "$SERVER_POD_1" != "$SERVER_POD_2" ] || fail "the server pod was not replaced"
img=$(kubectl get pod -n "$NS" "$SERVER_POD_2" -o jsonpath='{.spec.containers[0].image}')
[ "$img" = "$SERVER_IMAGE" ] || fail "server runs $img, want $SERVER_IMAGE"
img=$(kubectl get pod -n "$NS" "$(worker_pod)" -o jsonpath='{.spec.containers[0].image}')
[ "$img" = "$WORKER_IMAGE" ] || fail "worker runs $img, want $WORKER_IMAGE"
helm history -n "$NS" "$REL"
kubectl logs -n "$NS" "$SERVER_POD_2" | grep -iE 'migrat|schema' | head -n 5 || true

step "4. smoke (current release, after the upgrade)"
pod smoke-2 "$DRIVER_POD_LABELS" "$DRIVER" "$CA_VOL" "$CA_MOUNT" -- \
	cluster -server "$FULL.$NS.svc:8080" -ca /ca/ca.crt -expect "$STATE" | run_pod "$NS" smoke-2 900
# What the upgrade did to the database: the schema version each server
# reported.
schema_of() { grep -o 'kind-smoke-schema: [0-9]*' "$TMP/$1.log" | head -n 1 | cut -d' ' -f2; }
V1=$(schema_of smoke-1) V2=$(schema_of smoke-2)
[ -n "$V1" ] && [ -n "$V2" ] || fail "a smoke printed no schema version"
[ "$V2" -ge "$V1" ] || fail "schema version went from $V1 to $V2"
if [ "$V2" -gt "$V1" ]; then
	echo "the upgrade migrated the database from schema $V1 to $V2, with the first smoke's data intact"
else
	echo "NOTE: previous and current releases have the same schema ($V1): the upgrade ran no migration"
fi

step "4. watcher"
# The current server's watcher, as configured by the chart: inotify on
# both libraries, and a change on the node starting a scan by itself.
logs=$(kubectl logs -n "$NS" "$SERVER_POD_2")
grep '"msg":"watch: starting"' <<<"$logs" | grep '"mode":"auto"' | grep '"poll_interval":"30s"' | grep '"quiet":"2s"' |
	grep '"max_dirs":5000' | grep '"scan_interval":"0s"' | grep '"inotify":true' >/dev/null ||
	fail "the watcher did not start with the chart's settings: $(grep 'watch: ' <<<"$logs" | head -n 5)"
n=$(grep '"msg":"watch: watching library"' <<<"$logs" | grep '"mode":"inotify"' | grep -c '"complete":true' || true)
[ "$n" -ge 2 ] || fail "want both libraries watched with inotify, got $n: $(grep 'watch: ' <<<"$logs" | head -n 5)"
docker exec "$NODE" mkdir -p "/fixtures/movies/Watched (2026)"
start=$SECONDS
# (No grep -q in these pipelines: with pipefail an early exit fails them.)
until kubectl logs -n "$NS" "$SERVER_POD_2" | grep '"msg":"watch: scan started"' | grep '"trigger":"watch"' >/dev/null; do
	[ $((SECONDS - start)) -lt 60 ] || fail "no watch scan within 60 s of a change on the node"
	sleep 1
done
echo "watcher: inotify on both libraries; a new directory on the node started a scan after $((SECONDS - start))s"

# ================================================================ 5
step "5. isolation"
SRV_SVC=$(kubectl get svc -n "$NS" "$FULL" -o jsonpath='{.spec.clusterIP}')
SRV_POD=$(kubectl get pod -n "$NS" "$(server_pod)" -o jsonpath='{.status.podIP}')
WRK_SVC=$(kubectl get svc -n "$NS" "$FULL-media" -o jsonpath='{.spec.clusterIP}')
WRK_POD=$(kubectl get pod -n "$NS" "$(worker_pod)" -o jsonpath='{.status.podIP}')
echo "api $API_IP:443 ($API_EP), server $SRV_SVC:8080 ($SRV_POD), worker $WRK_SVC:8081 ($WRK_POD)"
sel() { echo "{\"app.kubernetes.io/name\":\"mediavault\",\"app.kubernetes.io/instance\":\"$REL\",\"app.kubernetes.io/component\":\"$1\"}"; }

echo "-- a pod with the worker's labels reaches nothing"
pod as-worker "$(sel media)" "$DRIVER" -- probe \
	"blocked:dns:$DNS" "blocked:tcp:$API_IP:443" "blocked:tcp:$API_EP" \
	"blocked:tcp:$SRV_SVC:8080" "blocked:tcp:$SRV_POD:8080" \
	"blocked:tcp:$WRK_POD:8081" "blocked:tcp:$NET" | run_pod "$NS" as-worker 120

echo "-- a pod without the release's labels reaches DNS, the API server and the internet, but not the worker or the server"
pod outsider '{"app":"outsider"}' "$DRIVER" -- probe \
	"ok:dns:$DNS" "ok:tcp:$API_IP:443" "ok:tcp:$NET" \
	"blocked:tcp:$WRK_SVC:8081" "blocked:tcp:$WRK_POD:8081" "blocked:tcp:$SRV_POD:8080" | run_pod "$NS" outsider 120
pod outsider-default '{"app":"outsider"}' "$DRIVER" -- probe \
	"blocked:tcp:$WRK_POD:8081" "blocked:tcp:$SRV_POD:8080" | run_pod default outsider-default 120

echo "-- the allowed peer (the driver's labels) reaches the server, not the worker"
pod as-peer "$DRIVER_POD_LABELS" "$DRIVER" -- probe \
	"ok:http:http://$FULL.$NS.svc:8080/api/v1/healthz" "ok:tcp:$SRV_POD:8080" \
	"blocked:tcp:$WRK_POD:8081" | run_pod "$NS" as-peer 120

echo "-- a pod with the server's labels reaches the worker and DNS, not the API server or the internet"
pod as-server "$(sel server)" "$DRIVER" -- probe \
	"ok:http:http://$FULL-media.$NS.svc:8081/healthz" "ok:tcp:$WRK_POD:8081" "ok:dns:$DNS" \
	"blocked:tcp:$API_IP:443" "blocked:tcp:$API_EP" "blocked:tcp:$NET" | run_pod "$NS" as-server 120

echo "-- the worker pod: no service-account token, read-only root"
kubectl get pod -n "$NS" "$(worker_pod)" -o json >"$TMP/worker.json"
jq -e '.spec.automountServiceAccountToken == false' "$TMP/worker.json" >/dev/null || fail "worker: automountServiceAccountToken is not false"
jq -e '[.spec.volumes[] | select(.projected != null or .secret != null)] | length == 0' "$TMP/worker.json" >/dev/null ||
	fail "worker: has a token or secret volume: $(jq -c '.spec.volumes' "$TMP/worker.json")"
jq -e '[.spec.containers[].volumeMounts[] | select(.mountPath | startswith("/var/run/secrets"))] | length == 0' "$TMP/worker.json" >/dev/null ||
	fail "worker: mounts something under /var/run/secrets"
jq -e '.spec.containers | all(.securityContext.readOnlyRootFilesystem == true and .securityContext.allowPrivilegeEscalation == false and .securityContext.capabilities.drop == ["ALL"])' "$TMP/worker.json" >/dev/null ||
	fail "worker: container security context: $(jq -c '[.spec.containers[].securityContext]' "$TMP/worker.json")"
sa=$(jq -r '.spec.serviceAccountName' "$TMP/worker.json")
bound=$(kubectl get rolebindings,clusterrolebindings -A -o json | jq --arg ns "$NS" --arg sa "$sa" '[.items[] | select(any(.subjects[]?; .kind == "ServiceAccount" and .name == $sa and .namespace == $ns))] | length')
[ "$bound" = 0 ] || fail "worker service account $sa has $bound bindings"
echo "worker $(worker_pod): service account $sa (no bindings), no token volume, read-only root, all capabilities dropped"

# ================================================================ 6
step "6. backup"
kubectl create job -n "$NS" --from="cronjob/$FULL-backup" backup-now >/dev/null
start=$SECONDS
while :; do
	st=$(kubectl get job -n "$NS" backup-now -o jsonpath='{.status.succeeded}/{.status.failed}')
	[ "$st" = "1/" ] && break
	case $st in */[1-9]*) fail "backup job failed: $st" ;; esac
	[ $((SECONDS - start)) -lt 180 ] || fail "backup job did not finish"
	sleep 2
done
kubectl logs -n "$NS" job/backup-now | tee "$TMP/backup.log"
grep -qE '^backup: /backup/mediavault-[0-9TZ-]+\.db \(.*integrity ok\)' "$TMP/backup.log" || fail "no verified backup line"
uid=$(kubectl get pod -n "$NS" -l job-name=backup-now -o jsonpath='{.items[0].spec.securityContext.runAsUser}')
[ "$uid" = 65532 ] || fail "backup pod runs as $uid"
pod ls-backup '{"app":"ls-backup"}' "$DRIVER" \
	"[{\"name\":\"b\",\"persistentVolumeClaim\":{\"claimName\":\"$FULL-backup\",\"readOnly\":true}}]" \
	'[{"name":"b","mountPath":"/backup","readOnly":true}]' -- ls /backup | run_pod "$NS" ls-backup 120
grep -qE '^-rw------- [1-9][0-9]* mediavault-[0-9TZ-]+\.db$' "$TMP/ls-backup.log" || fail "no backup file (0600, non-empty) on the backup claim"

step "done"
kubectl get pods -n "$NS" -o wide
restarts=$(kubectl get pods -n "$NS" -l "app.kubernetes.io/instance=$REL" -o jsonpath='{range .items[*]}{.status.containerStatuses[*].restartCount}{"\n"}{end}' | grep -cv '^0$' || true)
[ "$restarts" = 0 ] || fail "release pods restarted"
if kubectl logs -n "$NS" "deploy/$FULL" | grep -E '"level":"ERROR"'; then
	fail "the server logged errors"
fi
