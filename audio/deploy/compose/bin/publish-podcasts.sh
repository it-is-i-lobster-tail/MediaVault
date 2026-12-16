#!/usr/bin/env bash
# Offline podcast bundle publisher (the operator role in audio/docs/podcast-ingest.md).
# Copies each bundle directory into staging under a temporary dot-name, flushes
# it, then renames it to its final batch ID. Published batches are immutable and
# never rewritten; re-running is a no-op for batches already present.
set -euo pipefail
src=${1:?bundles directory}
dst=${2:?staging directory}
shopt -s nullglob
published=0
for b in "$src"/*/; do
  id=$(basename "$b")
  [[ $id =~ ^[a-zA-Z0-9][a-zA-Z0-9_-]{0,95}$ && $id != online-* ]] || { echo "skip invalid batch name: $id" >&2; continue; }
  [[ -f $b/offline.json ]] || { echo "skip $id: no offline.json" >&2; continue; }
  if [[ -e $dst/$id ]]; then continue; fi
  tmp=$dst/.publish-$id
  rm -rf "$tmp"
  cp -R "$b" "$tmp"
  chmod -R a-w,u+rX "$tmp"
  chmod u+w "$tmp"
  sync -f "$tmp"
  mv -T "$tmp" "$dst/$id"
  chmod u-w "$dst/$id"
  sync -f "$dst"
  echo "published podcast batch $id"
  published=$((published + 1))
done
echo "podcast publisher: $published new batch(es)"
