#!/usr/bin/env bash
# Pinned, checksum-verified chart test tools (audio/deploy/tests/tools.lock) and
# Kubernetes JSON schemas (audio/deploy/tests/schemas.lock), downloaded once into
# audio/deploy/tests/.tools. Prints the bin directory. Never uses tools from PATH.
#   tools.sh [helm kubeconform conftest kind kubectl schemas ...]
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
os=$(uname -s | tr '[:upper:]' '[:lower:]')
case "$(uname -m)" in
  x86_64 | amd64) arch=amd64 ;;
  arm64 | aarch64) arch=arm64 ;;
  *) echo "tools.sh: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
root=$here/.tools
bin=$root/$os-$arch/bin
mkdir -p "$bin" "$root/downloads"

sha256() { if command -v sha256sum >/dev/null; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi; }

download() { # url sha256 dest
  local url=$1 want=$2 dest=$3 tmp
  if [[ -f $dest && "$(sha256 "$dest")" == "$want" ]]; then return; fi
  tmp=$dest.part
  curl -fsSL --retry 3 --proto '=https' --tlsv1.2 -o "$tmp" "$url"
  local got
  got=$(sha256 "$tmp")
  if [[ $got != "$want" ]]; then
    rm -f "$tmp"
    echo "tools.sh: checksum mismatch for $url: got $got, want $want" >&2
    exit 1
  fi
  mv "$tmp" "$dest"
}

tool() { # name
  local name=$1 line version sha url file
  line=$(awk -v n="$name" -v o="$os" -v a="$arch" '$1 == n && $3 == o && $4 == a' "$here/tools.lock")
  [[ -n $line ]] || { echo "tools.sh: no $name entry for $os/$arch in tools.lock" >&2; exit 1; }
  read -r _ version _ _ sha url <<<"$line"
  if [[ -x $bin/$name && -f $bin/.$name.version && "$(cat "$bin/.$name.version")" == "$version $sha" ]]; then return; fi
  file=$root/downloads/$(basename "$url")
  download "$url" "$sha" "$file"
  case "$file" in
    *.tar.gz)
      local x
      x=$(mktemp -d)
      tar -xzf "$file" -C "$x"
      install -m 0755 "$(find "$x" -type f -name "$name" | head -n 1)" "$bin/$name"
      rm -rf "$x"
      ;;
    *) install -m 0755 "$file" "$bin/$name" ;;
  esac
  printf '%s %s\n' "$version" "$sha" >"$bin/.$name.version"
}

schemas() {
  local path sha url
  while read -r path sha url; do
    [[ -z $path || $path == \#* ]] && continue
    mkdir -p "$root/schemas/$(dirname "$path")"
    download "$url" "$sha" "$root/schemas/$path"
  done <"$here/schemas.lock"
}

want=("$@")
((${#want[@]})) || want=(helm kubeconform conftest schemas)
for t in "${want[@]}"; do
  case "$t" in
    schemas) schemas ;;
    helm | kubeconform | conftest | kind | kubectl) tool "$t" ;;
    *) echo "tools.sh: unknown tool $t" >&2; exit 2 ;;
  esac
done
echo "$bin"
