#!/usr/bin/env bash
# make console-e2e: Playwright against an isolated, freshly built compose
# stack (default project neptone-console-e2e, loopback ports 28443-28445,
# output in webApp/client/.e2e/stack), so it never touches the developer's
# `make dev` stack.
#
# The same overrides as the stack (audio/scripts/dev-stack.sh) apply; the older
# CONSOLE_E2E_* names are aliases used when the NEPTONE_* one is unset:
#   NEPTONE_COMPOSE_PROJECT  (CONSOLE_E2E_PROJECT)       default neptone-console-e2e
#   NEPTONE_API_PORT         (CONSOLE_E2E_API_PORT)      default 28443
#   NEPTONE_ENROLL_PORT      (CONSOLE_E2E_ENROLL_PORT)   default 28444
#   NEPTONE_CONSOLE_PORT     (CONSOLE_E2E_CONSOLE_PORT)  default 28445
#   NEPTONE_IMAGE_TAG                                    default dev
#
#   CONSOLE_E2E_KEEP=1      leave the stack running afterwards
#   CONSOLE_E2E_REUSE=1     reuse the stack's volumes instead of starting clean
#   CONSOLE_E2E_NO_BUILD=1  skip rebuilding neptone-console:$NEPTONE_IMAGE_TAG
# The other images (make images) must exist for NEPTONE_IMAGE_TAG.
#
# It only ever cleans a compose project it created itself: a marker in the
# output directory records the project; a project that already has
# containers or volumes and no matching marker is refused.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
console=$(dirname "$here")
root=$(cd "$console/../.." && pwd)

export NEPTONE_IMAGE_TAG=${NEPTONE_IMAGE_TAG:-dev}
export NEPTONE_COMPOSE_PROJECT=${NEPTONE_COMPOSE_PROJECT:-${CONSOLE_E2E_PROJECT:-neptone-console-e2e}}
export NEPTONE_API_PORT=${NEPTONE_API_PORT:-${CONSOLE_E2E_API_PORT:-28443}}
export NEPTONE_ENROLL_PORT=${NEPTONE_ENROLL_PORT:-${CONSOLE_E2E_ENROLL_PORT:-28444}}
export NEPTONE_CONSOLE_PORT=${NEPTONE_CONSOLE_PORT:-${CONSOLE_E2E_CONSOLE_PORT:-28445}}
export NEPTONE_DEV_OUT=$console/.e2e/stack
marker=$console/.e2e/created-project
idle=20
stack() { "$root/audio/scripts/dev-stack.sh" "$@"; }
log() { printf '\n==> %s\n' "$*"; }

cd "$console"
npx playwright --version
if ! node -e 'const fs=require("fs");process.exit(fs.existsSync(require("@playwright/test").chromium.executablePath())?0:1)'; then
  log "Playwright Chromium missing: installing it"
  npx playwright install chromium
fi

if [[ -z ${CONSOLE_E2E_NO_BUILD:-} ]]; then
  log "build neptone-console:$NEPTONE_IMAGE_TAG"
  (cd "$root" && audio/scripts/build-images.sh console)
fi

# ours: the marker names this project (this script created it).
ours() { [[ -f $marker && "$(cat "$marker")" == "$NEPTONE_COMPOSE_PROJECT" ]]; }
# exists: the project has any container or volume.
exists() {
  [[ -n "$(docker ps -aq --filter "label=com.docker.compose.project=$NEPTONE_COMPOSE_PROJECT")" ||
    -n "$(docker volume ls -q --filter "label=com.docker.compose.project=$NEPTONE_COMPOSE_PROJECT")" ]]
}
clean_ours() {
  if ours; then
    stack clean >/dev/null 2>&1 || true
    rm -f "$marker"
  fi
}

if exists && ! ours; then
  echo "console-e2e: compose project $NEPTONE_COMPOSE_PROJECT exists and was not created by console-e2e; refusing to use or clean it." >&2
  echo "Pick another: NEPTONE_COMPOSE_PROJECT=... (and free NEPTONE_*_PORT values)." >&2
  exit 1
fi

teardown() {
  local rc=$?
  stack collect "$console/test-results/stack" >/dev/null 2>&1 || true
  docker logs "$NEPTONE_COMPOSE_PROJECT-console-1" >"$console/test-results/console.log" 2>&1 || true
  if [[ -z ${CONSOLE_E2E_KEEP:-} ]]; then clean_ours; fi
  exit "$rc"
}
trap teardown EXIT

[[ -n ${CONSOLE_E2E_REUSE:-} ]] || clean_ours
mkdir -p "$console/test-results" "$console/.e2e"
printf '%s\n' "$NEPTONE_COMPOSE_PROJECT" >"$marker"
log "stack up ($NEPTONE_COMPOSE_PROJECT)"
stack up

# The Node side (page.request, raw requests) trusts the console CA through
# Node's own store extension; Chromium pins its SPKI (playwright.config.ts).
export NODE_EXTRA_CA_CERTS=$NEPTONE_DEV_OUT/console/ca.pem

log "Playwright: flows, transport and guards"
npx playwright test --grep-invert @expiry --output test-results/main

log "Playwright: session expiry (console restarted with a ${idle} s idle timeout)"
NEPTONE_CONSOLE_IDLE_TIMEOUT=${idle}s stack console
CONSOLE_E2E_IDLE_SECONDS=$idle npx playwright test --grep @expiry --output test-results/expiry
stack console
