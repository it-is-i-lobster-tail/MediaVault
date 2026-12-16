#!/usr/bin/env bash
# Read only committed objects. Never invoke a paired checkout's scripts.
set -euo pipefail
cd "$(dirname "$0")/../.."
client=${1:?usage: verify-pair.sh CLIENT_CHECKOUT CLIENT_COMMIT BACKEND_COMMIT}
app=${2:?expected full client commit}
server=${3:?expected full backend commit}
[[ $app =~ ^[a-f0-9]{40}([a-f0-9]{24})?$ && $server =~ ^[a-f0-9]{40}([a-f0-9]{24})?$ ]]
[[ $(git rev-parse HEAD) == "$server" && $(git -C "$client" rev-parse HEAD) == "$app" ]] ||
  { echo "unexpected checkout revision" >&2; exit 1; }

client_file() { git -C "$client" show "$app:$1"; }
record=$(client_file API/CONTRACT_SOURCE)
source_sha=$(awk '$1=="commit:" {print $2}' <<<"$record")
[[ $source_sha =~ ^[a-f0-9]{40}([a-f0-9]{24})?$ ]]
git merge-base --is-ancestor "$source_sha" "$server" ||
  { echo "client contract source is not an ancestor of this backend" >&2; exit 1; }
digest=$(git show "$server:audio/api/neptone.yaml" | shasum -a 256 | awk '{print $1}')
grep -Fxq 'repository: NeptoneD' <<<"$record"
grep -Fxq "sha256: $digest" <<<"$record"
[[ $(git show "$source_sha:audio/api/neptone.yaml" | shasum -a 256 | awk '{print $1}') == "$digest" ]]
[[ $(client_file API/neptone.yaml | shasum -a 256 | awk '{print $1}') == "$digest" ]]
generated=Neptone/Core/API/Generated
files=$(git -C "$client" ls-tree -r --name-only "$app" -- "$generated")
grep -Fxq "$generated/Client.swift" <<<"$files"
grep -Fxq "$generated/Types.swift" <<<"$files"
while IFS= read -r file; do
  [[ $file == *.swift ]] || continue
  first=$(client_file "$file" | sed -n '1p')
  [[ $first == "// Generated from API/neptone.yaml (sha256 $digest) by API/generate.sh. Do not edit." ]] ||
    { echo "stale Swift contract header" >&2; exit 1; }
done <<<"$files"
printf 'NeptoneD %s\nNeptone %s\nContract source %s\nAPI SHA-256 %s\n' "$server" "$app" "$source_sha" "$digest"
