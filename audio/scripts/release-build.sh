#!/usr/bin/env bash
# Linux runner with Docker BuildKit and skopeo. Build only production stages.
set -euo pipefail
cd "$(dirname "$0")/../.."
out=${1:?usage: release-build.sh NEW_DIRECTORY}
revision=${NEPTONE_SOURCE_REVISION:?expected backend commit}
builder=${NEPTONE_RELEASE_BUILDER:?digest-pinned production builder required}
[[ $revision == "$(git rev-parse HEAD)" ]]
[[ $builder =~ ^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._/-]+@sha256:[a-f0-9]{64}$ ]] ||
  { echo "expected registry/repository@sha256:<digest>" >&2; exit 1; }
[[ -z $(git status --porcelain --untracked-files=normal) ]] ||
  { echo "use a clean, isolated release checkout" >&2; exit 1; }
mkdir "$out"
audio/scripts/fetch-ffmpeg-source.sh
cp audio/api/neptone.yaml "$out/"
git archive --format=tar.gz --prefix=neptone/ -o "$out/neptone.tgz" "$revision:audio/deploy/helm/neptone"
# Build the local media stage from the same pinned production builder used
# for the static API. The cgo API uses its own pinned Go and libpq base images.
media=neptone-ffmpeg:$revision
docker buildx build --load --platform linux/amd64 --file audio/deploy/images/Dockerfile --target ffmpeg \
  --build-arg "BUILDER_IMAGE=$builder" --tag "$media" .
for component in api api-postgres indexer podcast-indexer podcast-collector console; do
  file=audio/deploy/images/Dockerfile
  target=$component
  buildarg=BUILDER_IMAGE=$builder
  case $component in
    console) file+=.console ;;
    api-postgres) file+=.postgres18; target=api; buildarg=FFMPEG_IMAGE=$media ;;
  esac
  image=neptone-$component:$revision
  docker buildx build --load --platform linux/amd64 --file "$file" --target "$target" \
    --build-arg "$buildarg" --build-arg "NEPTONE_REVISION=$revision" --tag "$image" .
  archive="oci-archive:$out/neptone-$component.oci.tar"
  skopeo copy --format oci "docker-daemon:$image" "$archive"
  skopeo inspect --raw "$archive" | sha256sum
done
