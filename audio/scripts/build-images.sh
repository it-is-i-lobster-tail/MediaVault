#!/usr/bin/env bash
# Build the local dev/CI images, one at a time (the dev VM is small).
#   neptone-builder:dev   Dockerfile.dev builder (golang pinned digest + xz)
#   neptone-ffmpeg:dev    production ./Dockerfile ffmpeg target (the static
#                         ffmpeg/ffprobe of the api and indexer images)
#   neptone-toolbox:dev   Dockerfile.dev toolbox (tests, pilots; carries
#                         neptone-ffmpeg at /usr/bin/ffmpeg and /usr/bin/ffprobe)
#   neptone-devtools:dev  Dockerfile.dev devtools (pki, publisher, smoke)
#   neptone-{api,indexer,podcast-indexer,podcast-collector}:dev
#                         production ./Dockerfile targets, unchanged
#   neptone-console:dev   audio/deploy/images/Dockerfile.console (admin console)
# Usage: build-images.sh [all|toolbox|stack|console]
set -euo pipefail
cd "$(dirname "$0")/../.."

GO_IMAGE=${GO_IMAGE:?set GO_IMAGE to a digest-pinned golang:1.27.5 image}
case "$GO_IMAGE" in *@sha256:*) ;; *) echo "GO_IMAGE must be pinned by @sha256 digest" >&2; exit 1 ;; esac
TAG=${NEPTONE_IMAGE_TAG:-dev}
# Reported by GET /v1/admin/system; only [0-9A-Za-z.+_-] reaches -ldflags.
if [[ -n ${NEPTONE_SOURCE_REVISION:-} ]]; then
  REVISION=$NEPTONE_SOURCE_REVISION
elif REVISION=$(git rev-parse --short=12 HEAD 2>/dev/null); then
  git diff --quiet HEAD 2>/dev/null || REVISION="$REVISION-dirty"
else
  REVISION=unknown
fi
REVISION=$(printf %s "$REVISION" | tr -cd '0-9A-Za-z.+_-')
what=${1:-all}

dev() {
  local target=$1
  echo "==> neptone-$target:$TAG (Dockerfile.dev)"
  docker buildx build --load --progress "${BUILD_PROGRESS:-plain}" \
    --build-arg GO_IMAGE="$GO_IMAGE" --build-arg FFMPEG_IMAGE="neptone-ffmpeg:$TAG" \
    --file audio/deploy/images/Dockerfile.dev --target "$target" \
    --tag "neptone-$target:$TAG" .
}
prod() {
  local target=$1
  echo "==> neptone-$target:$TAG (production Dockerfile)"
  docker buildx build --load --progress "${BUILD_PROGRESS:-plain}" \
    --build-arg BUILDER_IMAGE="neptone-builder:$TAG" --build-arg NEPTONE_REVISION="$REVISION" \
    --file audio/deploy/images/Dockerfile --target "$target" \
    --tag "neptone-$target:$TAG" .
}

console() {
  echo "==> neptone-console:$TAG (Dockerfile.console)"
  docker buildx build --load --progress "${BUILD_PROGRESS:-plain}" \
    --build-arg BUILDER_IMAGE="neptone-builder:$TAG" \
    --file audio/deploy/images/Dockerfile.console --target console \
    --tag "neptone-console:$TAG" .
}

case "$what" in
  toolbox) audio/scripts/fetch-ffmpeg-source.sh; dev builder; prod ffmpeg; dev toolbox ;;
  stack|all)
    audio/scripts/fetch-ffmpeg-source.sh
    dev builder
    prod ffmpeg
    dev toolbox
    dev devtools
    for t in api indexer podcast-indexer podcast-collector; do prod "$t"; done
    console
    ;;
  console) console ;;
  *) echo "usage: $0 [all|toolbox|stack|console]" >&2; exit 2 ;;
esac
