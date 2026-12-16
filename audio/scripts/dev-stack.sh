#!/usr/bin/env bash
# Orchestrates the neptone-dev compose stack (audio/deploy/compose/compose.yaml).
#   dev-stack.sh up      prep PKI/volumes, init once, scan, start API, enroll
#                        test devices, prove strict mTLS (container + host)
#   dev-stack.sh scan    re-run indexer, podcast publish and inspection
#   dev-stack.sh smoke   strict-mTLS smoke checks against the running stack
#   dev-stack.sh enroll-code ACCOUNT DEVICE   print a neptone://enroll?... code
#   dev-stack.sh enroll-test redeem -> /v1/me -> renew -> revoke (in-network),
#                        then redeem + /v1/me from the host via 127.0.0.1
#   dev-stack.sh console (re)provision and start the admin console
#   dev-stack.sh console-renew re-sign the console's certificates now
#   dev-stack.sh down    stop and remove containers (volumes kept)
#   dev-stack.sh clean   down + remove neptone-dev_* volumes and .dev output
#   dev-stack.sh logs|ps|collect DIR (CI diagnostics, logs only)
# Only touches its compose project (NEPTONE_COMPOSE_PROJECT, default
# "neptone-dev"); never prunes anything.
set -euo pipefail
cd "$(dirname "$0")/../.."
root=$PWD
cd audio/deploy/compose

export NEPTONE_IMAGE_TAG=${NEPTONE_IMAGE_TAG:-dev}
export NEPTONE_API_PORT=${NEPTONE_API_PORT:-18443}
export NEPTONE_ENROLL_PORT=${NEPTONE_ENROLL_PORT:-18444}
export NEPTONE_CONSOLE_PORT=${NEPTONE_CONSOLE_PORT:-18445}
# A distinct project name runs a second stack beside the default one (own
# containers, network and volumes); pair it with other ports and NEPTONE_DEV_OUT.
export NEPTONE_COMPOSE_PROJECT=${NEPTONE_COMPOSE_PROJECT:-neptone-dev}
export NEPTONE_SERVER_NAME=${NEPTONE_SERVER_NAME:-localhost}
export NEPTONE_DEV_OUT=${NEPTONE_DEV_OUT:-$root/audio/deploy/compose/.dev}
export HOST_UID HOST_GID
HOST_UID=$(id -u)
HOST_GID=$(id -g)
set_name=${FIXTURE_SET:-synthetic}
case "$set_name" in
  real) fixtures=$root/audio/fixtures/cache/real ;;
  synthetic) fixtures=$root/audio/fixtures/cache/synthetic ;;
  *) echo "FIXTURE_SET must be real or synthetic" >&2; exit 2 ;;
esac
export NEPTONE_MEDIA_ROOT=${NEPTONE_MEDIA_ROOT:-$fixtures/libraries}
export NEPTONE_PODCAST_BUNDLES=${NEPTONE_PODCAST_BUNDLES:-$fixtures/podcasts/bundles}

# NEPTONE_COMPOSE_EXTRA: optional space-separated extra compose files (relative
# to audio/deploy/compose), e.g. the system-test overlay e2e.compose.yaml.
compose_files=(-f compose.yaml)
for f in ${NEPTONE_COMPOSE_EXTRA:-}; do compose_files+=(-f "$f"); done
compose() { docker compose --project-name "$NEPTONE_COMPOSE_PROJECT" "${compose_files[@]}" "$@"; }
log() { printf '\n==> %s\n' "$*"; }

need_media() {
  local r
  for r in music-main books-main mixed mixed-music; do
    if [[ ! -f $NEPTONE_MEDIA_ROOT/$r/.neptone-library ]]; then
      echo "missing $NEPTONE_MEDIA_ROOT/$r/.neptone-library; run 'make fixtures-synthetic' or 'make fixtures' first" >&2
      echo "(the mixed library now has two sibling roots, mixed/ and mixed-music/; older fixture trees need a re-run)" >&2
      exit 1
    fi
  done
  [[ -d $NEPTONE_PODCAST_BUNDLES ]] || { echo "missing podcast bundles $NEPTONE_PODCAST_BUNDLES" >&2; exit 1; }
  # The catalog refuses unexplained removals, and podcast generations are
  # monotonic, so one state volume must keep seeing the same media set.
  local marker=$NEPTONE_DEV_OUT/media-root
  mkdir -p "$NEPTONE_DEV_OUT"
  if [[ -f $marker && "$(cat "$marker")" != "$NEPTONE_MEDIA_ROOT" ]]; then
    echo "this stack's state was built from $(cat "$marker");" >&2
    echo "run 'make dev-clean' before switching to $NEPTONE_MEDIA_ROOT" >&2
    exit 1
  fi
  printf '%s\n' "$NEPTONE_MEDIA_ROOT" >"$marker"
}

scan() {
  log "catalog scan (neptone-indexer, networkless)"
  compose run --rm --no-deps indexer
  log "podcast bundles -> staging (atomic publish), then inspection"
  compose run --rm --no-deps podcast-publish
  compose run --rm --no-deps podcast-indexer
}

# config/{api,init}.json are the source; the copies the stack mounts carry
# the published ports in the QR payload addresses. NEPTONE_CONFIG_OVERLAY
# optionally names a JSON file {"api": {...}, "init": {...}} deep-merged into
# the rendered copies (test-only: the system tests use it for limits and the
# online podcast source).
render_config() {
  mkdir -p "$NEPTONE_DEV_OUT/config"
  local f
  for f in api init; do
    python3 -I - "config/$f.json" "$NEPTONE_DEV_OUT/config/$f.json" "$NEPTONE_SERVER_NAME" "$NEPTONE_ENROLL_PORT" "$NEPTONE_API_PORT" "$f" "${NEPTONE_CONFIG_OVERLAY:-}" <<'PY'
import json, sys
src, dst, name, enroll, api, which, overlay = sys.argv[1:]
c = json.load(open(src))
def merge(a, b):
    for k, v in b.items():
        if isinstance(v, dict) and isinstance(a.get(k), dict):
            merge(a[k], v)
        else:
            a[k] = v
if overlay:
    merge(c, json.load(open(overlay)).get(which, {}))
c["server_name"] = name
c["enrollment"]["enroll_address"] = "localhost:" + enroll
c["enrollment"]["api_address"] = "localhost:" + api
json.dump(c, open(dst, "w"), indent=2)
PY
  done
}

# Refuse to start when someone else already listens on our loopback ports:
# colima/Docker Desktop would then silently route host clients elsewhere.
ports_free() {
  [[ -n "$(compose ps -q --status running api 2>/dev/null)" ]] && return 0
  local p
  for p in "$NEPTONE_API_PORT" "$NEPTONE_ENROLL_PORT" "$NEPTONE_CONSOLE_PORT"; do
    if ! python3 -I -c 'import socket,sys; s=socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind(("127.0.0.1", int(sys.argv[1])))' "$p" 2>/dev/null; then
      echo "127.0.0.1:$p is already in use by another process:" >&2
      { command -v lsof >/dev/null && lsof -nP -iTCP:"$p" -sTCP:LISTEN; } >&2 || true
      echo "Stop it, or pick free ports: NEPTONE_API_PORT=... NEPTONE_ENROLL_PORT=... NEPTONE_CONSOLE_PORT=... make dev" >&2
      exit 1
    fi
  done
}

prep() {
  log "prep: throwaway ML-DSA-65 PKI (server, listener, operator roots + issuing intermediate), API TLS bundle"
  local rc=0
  compose run --rm --no-deps prep || rc=$?
  if ((rc == 3)); then
    echo >&2
    echo "The neptone-dev_* volumes were created by an older version of this stack" >&2
    echo "(single client CA or pre-enrollment state). Nothing was changed. Run" >&2
    echo "    make dev-clean" >&2
    echo "to delete this project's disposable dev volumes and test credentials, then retry." >&2
    exit 3
  fi
  ((rc == 0)) || exit "$rc"
}

# Static linux test binary for the transport refusal suite
# (audio/deploy/compose/e2e, build tag neptone_e2e), run by smoke.sh in-network.
build_refusal() {
  local vol=neptone-dev-gocache toolbox=neptone-toolbox:$NEPTONE_IMAGE_TAG
  docker volume inspect "$vol" >/dev/null 2>&1 || { echo "missing $vol volume; run via make (go-cache-volume)" >&2; exit 1; }
  log "build refusal suite (toolbox, static)"
  mkdir -p "$NEPTONE_DEV_OUT/bin"
  docker run --rm --init --name "$NEPTONE_COMPOSE_PROJECT-refusal-$$" --user "$HOST_UID:$HOST_GID" \
    -e HOME=/tmp -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/mod -e GOFLAGS=-buildvcs=false \
    -e GOTOOLCHAIN=local -e CGO_ENABLED=0 -v "$vol:/cache" -v "$root:/src" -w /src "$toolbox" \
    go test -c -tags neptone_e2e -o "/src/${NEPTONE_DEV_OUT#"$root"/}/bin/refusal.test" ./audio/deploy/compose/e2e
}

smoke_run() { compose run --rm --no-deps -T smoke bash /opt/neptone/smoke.sh "$@"; }

host_tools() {
  (cd "$root" && GOFLAGS=-buildvcs=false go build -o "$NEPTONE_DEV_OUT/neptone-player" ./audio/cmd/neptone-player &&
    GOFLAGS=-buildvcs=false go build -o "$NEPTONE_DEV_OUT/neptone-pki" ./audio/cmd/neptone-pki)
}

# The path the iOS simulator takes: the payload's own addresses
# (localhost:18444 for redeem, then 127.0.0.1:18443), no -connect override.
host_enroll() {
  if ! command -v go >/dev/null; then
    echo "host: go not installed; skipped host-side enrollment (in-network test passed)"
    return
  fi
  host_tools
  local qr d=$NEPTONE_DEV_OUT/host-enrolled
  qr=$(smoke_run enroll-code e2e-host "host-$(date +%s)" 2>/dev/null)
  rm -rf "$d"
  "$NEPTONE_DEV_OUT/neptone-pki" redeem -qr "$qr" -dir "$d" -client-ca "$NEPTONE_DEV_OUT/listener-ca.pem" >/dev/null
  "$NEPTONE_DEV_OUT/neptone-player" -tls "$d" -name "$NEPTONE_SERVER_NAME" -endpoint "127.0.0.1:$NEPTONE_API_PORT" get /v1/me >"$d/me.json"
  python3 -I -c 'import json,sys; m=json.load(open(sys.argv[1])); assert m["device"]["source"]=="enrollment"; print("host: redeemed via localhost:%s, GET /v1/me on 127.0.0.1:%s -> %s (%s)" % (sys.argv[2], sys.argv[3], m["device"]["uri"], m["role"]))' \
    "$d/me.json" "$NEPTONE_ENROLL_PORT" "$NEPTONE_API_PORT"
}

host_proof() {
  local dev=$NEPTONE_DEV_OUT/devices/test-a
  if ! command -v go >/dev/null; then
    echo "host: go not installed; skipped host-side check (container smoke passed)"
    return
  fi
  log "host -> 127.0.0.1:$NEPTONE_API_PORT (the path the iOS simulator uses)"
  host_tools
  local player=("$NEPTONE_DEV_OUT/neptone-player" -tls "$dev" -name "$NEPTONE_SERVER_NAME" -endpoint "127.0.0.1:$NEPTONE_API_PORT")
  local i out=$NEPTONE_DEV_OUT/host-proof
  # Docker Desktop/colima publish the loopback port asynchronously.
  for ((i = 0; i < 15; i++)); do
    if "${player[@]}" get /v1/libraries >"$out" 2>"$out.err"; then break; fi
    sleep 2
  done
  if [[ ! -s $out ]]; then
    cat "$out.err" >&2
    echo "host: strict mTLS request to 127.0.0.1:$NEPTONE_API_PORT failed. If the error names a" >&2
    echo "different CA, another process owns that port; set NEPTONE_API_PORT." >&2
    return 1
  fi
  echo "host: GET /v1/libraries -> $(cat "$out")"
  if command -v ffmpeg >/dev/null; then
    "${player[@]}" get /v1/books >"$out"
    local book track
    book=$(python3 -I -c 'import json,sys; print(json.load(open(sys.argv[1]))["books"][0]["id"])' "$out")
    "${player[@]}" get "/v1/books/$book" >"$out"
    track=$(python3 -I -c 'import json,sys; print(json.load(open(sys.argv[1]))["tracks"][0]["id"])' "$out")
    "${player[@]}" -decode-only -seek 0.5 play "$track"
    echo "host: ranged fetch + ETag digest + decode of track $track OK"
  fi
  rm -f "$out" "$out.err"
}

summary() {
  cat <<EOF

NeptoneD dev stack is up (compose project $NEPTONE_COMPOSE_PROJECT, fixtures: $NEPTONE_MEDIA_ROOT)

  API endpoint     127.0.0.1:$NEPTONE_API_PORT  (loopback only; strict mTLS, no other profile)
  Enrollment       127.0.0.1:$NEPTONE_ENROLL_PORT  (redeem only; strict TLS, no client certificate)
  TLS server name  $NEPTONE_SERVER_NAME  (server leaf SAN: DNS:$NEPTONE_SERVER_NAME only, ML-DSA-65)
  Server CA        $NEPTONE_DEV_OUT/server-ca.pem
  Test devices     $NEPTONE_DEV_OUT/devices/{test-a,test-b}/{cert.pem,key.pem,server-ca.pem,client-ca.pem}
                   listener root, bound to account "listener" with all libraries granted
  Operator         $NEPTONE_DEV_OUT/devices/operator  (urn:neptone:operator:operator, admin API)
  Phone/simulator  make enroll-code ACCOUNT=me DEVICE=sim  -> paste the neptone://enroll?... text
  Admin console    https://localhost:$NEPTONE_CONSOLE_PORT/  (audio/docs/console.md)
    sign-in secret $NEPTONE_DEV_OUT/console/bootstrap-secret
    console CA     $NEPTONE_DEV_OUT/console/ca.pem  (private P-384 CA; trust it in a
                   throwaway browser profile only)

  Try:  $NEPTONE_DEV_OUT/neptone-player -tls $NEPTONE_DEV_OUT/devices/test-a \\
          -name $NEPTONE_SERVER_NAME -endpoint 127.0.0.1:$NEPTONE_API_PORT get /v1/books

  make scan | make smoke | make enroll-test | make dev-logs | make dev-down | make dev-clean
EOF
}

# Admin console: P-384 browser certificate, operator-root console identity,
# bootstrap secret (console-prep); bind the identity to the operator-role
# account "console" (console-provision); start it.
console_up() {
  log "admin console: credentials, operator binding, start"
  compose run --rm --no-deps console-prep
  compose run --rm --no-deps -T console-provision
  compose up -d --wait --wait-timeout 60 console
}

case "${1:-up}" in
  up)
    need_media
    ports_free
    render_config
    prep
    if compose run --rm --no-deps --entrypoint test prep -f /vol/state/neptone.db; then
      log "state volume already initialized; skipping neptone-api init"
    else
      log "neptone-api init (bootstrap operator enrollment, first run only)"
      compose run --rm --no-deps api-init
    fi
    scan
    log "start API"
    compose up -d --wait --wait-timeout 120 api
    log "bind test devices, grant libraries (operator via strict mTLS)"
    smoke_run provision
    # NEPTONE_UP_CHECKS=0 skips the smoke checks (the system tests cover
    # them and bring the stack up without them).
    if [[ ${NEPTONE_UP_CHECKS:-1} != 0 ]]; then
      build_refusal
      log "strict mTLS smoke (inside the compose network)"
      smoke_run check
      host_proof
      host_enroll
    fi
    console_up
    summary
    ;;
  console) console_up ;;
  console-renew)
    # Re-sign the console's browser and API leaves now (same keys, so the
    # API binding stays); the running console reloads them by itself.
    NEPTONE_CONSOLE_RENEW=1 compose run --rm --no-deps console-prep
    compose up -d --wait --wait-timeout 90 console
    ;;
  scan) need_media; scan ;;
  smoke)
    need_media
    build_refusal
    smoke_run check
    host_proof
    host_enroll
    ;;
  enroll-code)
    [[ -n ${2:-} && -n ${3:-} ]] || { echo "usage: $0 enroll-code ACCOUNT DEVICE" >&2; exit 2; }
    smoke_run enroll-code "$2" "$3"
    ;;
  enroll-test)
    smoke_run enroll-test
    host_enroll
    ;;
  down) compose --profile tools down --remove-orphans ;;
  clean)
    compose --profile tools down --remove-orphans --volumes
    rm -rf "$NEPTONE_DEV_OUT"
    ;;
  logs) compose logs -f api ;;
  ps) compose ps -a ;;
  collect)
    # Diagnostics for CI artifacts. Logs only: never copies keys from .dev.
    out=${2:?usage: dev-stack.sh collect DIR}
    mkdir -p "$out"
    compose --profile tools ps -a >"$out/compose-ps.txt" 2>&1 || true
    compose --profile tools logs --no-color --timestamps >"$out/compose-logs.txt" 2>&1 || true
    docker inspect "$NEPTONE_COMPOSE_PROJECT-api-1" --format '{{json .State}}' >"$out/api-state.json" 2>&1 || true
    docker inspect "$NEPTONE_COMPOSE_PROJECT-console-1" --format '{{json .State}}' >"$out/console-state.json" 2>&1 || true
    ;;
  *) echo "usage: $0 up|scan|smoke|console|console-renew|enroll-code ACCOUNT DEVICE|enroll-test|down|clean|logs|ps|collect DIR" >&2; exit 2 ;;
esac
