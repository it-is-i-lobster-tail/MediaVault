#!/usr/bin/env bash
# Fetch the source archives that audio/deploy/images/build-ffprobe.sh compiles into
# the API and indexer images (FFmpeg, libopus, zlib), and verify each against
# the digest pinned there. The build itself runs with --network=none; this is
# the only download step.
set -euo pipefail
cd "$(dirname "$0")/../.."

sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi
}

# name|build-ffprobe.sh variable|url
sources=(
  "ffmpeg-9.1.tar.xz|archive|https://ffmpeg.org/releases/ffmpeg-9.1.tar.xz"
  "opus-1.6.1.tar.gz|opus|https://downloads.xiph.org/releases/opus/opus-1.6.1.tar.gz"
  "zlib-1.4.tar.gz|zlib|https://github.com/madler/zlib/releases/download/v1.4/zlib-1.4.tar.gz"
)
for row in "${sources[@]}"; do
  IFS='|' read -r name var url <<<"$row"
  dest="audio/deploy/images/source/$name"
  # Single source of truth: the digest enforced inside the image build.
  want=$(sed -n "s/^echo \"\([0-9a-f]\{64\}\)  \\\$$var\".*/\1/p" audio/deploy/images/build-ffprobe.sh)
  [[ ${#want} -eq 64 ]] || { echo "could not read the pinned digest for $name from build-ffprobe.sh" >&2; exit 1; }
  if [[ -f "$dest" ]] && [[ "$(sha256 "$dest")" == "$want" ]]; then
    echo "source present and verified: $dest"
    continue
  fi
  if [[ "${1:-}" == "--offline" ]]; then
    echo "source missing or wrong digest and --offline given: $dest" >&2
    exit 1
  fi
  mkdir -p "$(dirname "$dest")"
  tmp=$(mktemp "${dest}.XXXXXX")
  trap 'rm -f "$tmp"' EXIT
  curl -fsSL --retry 3 --proto '=https' --tlsv1.2 -o "$tmp" "$url"
  got=$(sha256 "$tmp")
  if [[ "$got" != "$want" ]]; then
    echo "SHA-256 mismatch for $url: got $got want $want" >&2
    exit 1
  fi
  mv "$tmp" "$dest"
  trap - EXIT
  echo "fetched and verified $dest"
done
