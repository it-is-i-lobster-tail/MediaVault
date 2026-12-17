#!/usr/bin/env bash
# Discover every Fuzz* target in the given packages and run each one briefly.
# Usage: fuzz-smoke.sh [fuzztime [packages...]]
#   fuzztime: default 10s; Go duration or Nx
#   packages: default ./... (the Makefile passes the audio side's)
# New fuzz targets in those packages (shared/audiocore, music, ...) are picked up
# automatically.
set -euo pipefail
cd "$(dirname "$0")/../.."
fuzztime=${1:-10s}
shift || true
pkgs=("$@")
((${#pkgs[@]})) || pkgs=(./...)
GO=${GO:-go}
found=0
failed=()
while IFS= read -r pkg; do
  while IFS= read -r name; do
    [[ $name == Fuzz* ]] || continue
    found=$((found + 1))
    echo "==> $pkg $name (-fuzztime $fuzztime)"
    if ! "$GO" test -run '^$' -fuzz "^${name}\$" -fuzztime "$fuzztime" "$pkg"; then
      failed+=("$pkg.$name")
    fi
  done < <("$GO" test -list '^Fuzz' "$pkg" 2>/dev/null | grep '^Fuzz' || true)
done < <("$GO" list "${pkgs[@]}")
echo "fuzz smoke: $found target(s), ${#failed[@]} failed"
if ((${#failed[@]})); then
  printf '  %s\n' "${failed[@]}" >&2
  echo "failing inputs are saved under testdata/fuzz/<target>/ in the package" >&2
  exit 1
fi
