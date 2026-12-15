#!/usr/bin/env bash
# Runs as root in the compose `prep` service (neptone-devtools image).
# Throwaway development PKI using neptone-pki and the strict ML-DSA-65 profile
# (audio/docs/enrollment.md). There is no weaker development profile.
#
#   server root    -> server leaf (DNS SAN = server name only)
#   listener root  -> online issuing intermediate (enrollment, renewal)
#                  -> test-a, test-b (urn:neptone:device:*, signed offline)
#   operator root  -> operator (urn:neptone:operator:operator)
#
# Keys never leave the stack volumes except the client bundles exported to
# /out/devices, which exist so host clients and the iOS simulator can talk to
# the local stack. Exit status 3 means the volumes hold an older layout: the
# caller tells the user to run `make dev-clean` (nothing is deleted here).
set -euo pipefail
umask 077

layout=neptone-dev-pki-v2
server_name=${NEPTONE_SERVER_NAME:-localhost}
listeners=(test-a test-b)
renew_after=$((96 * 3600))         # leaves are issued for 168 h; renew when older than 96 h
issuing_renew_after=$((60 * 86400)) # intermediate is issued for 180 days; rotate after 60
svc=65532:65532
now=$(date +%s)

log() { printf 'prep: %s\n' "$*"; }
stale() {
  printf 'prep: STALE: %s\n' "$*" >&2
  echo "prep: the dev volumes hold an older PKI/state layout; run 'make dev-clean' (disposable dev data) and retry" >&2
  exit 3
}

# --- stale/legacy detection (never deletes anything) -------------------------
if [[ -e /pki/layout ]]; then
  [[ "$(cat /pki/layout)" == "$layout" ]] || stale "PKI layout $(cat /pki/layout), want $layout"
else
  [[ -z "$(ls -A /pki)" ]] || stale "PKI volume predates the three-root layout (no /pki/layout)"
  [[ ! -e /tls/client-ca.pem && ! -e /tls/cert.pem ]] || stale "TLS volume holds a legacy bundle"
  [[ ! -e /vol/state/neptone.db ]] || stale "state volume initialised against another PKI"
fi
[[ ! -e /tls/client-ca.pem ]] || stale "TLS volume holds legacy client-ca.pem"

ca() { # role
  if [[ ! -f /pki/$1-ca/ca.pem ]]; then
    rm -rf "/pki/$1-ca"
    neptone-pki ca -role "$1" -dir "/pki/$1-ca"
    log "created $1 root (ML-DSA-65)"
  fi
}

key() { # role name dir
  local role=$1 name=$2 dir=$3
  if [[ ! -f $dir/key.pem || "$(cat "$dir/name" 2>/dev/null)" != "$name" ]]; then
    rm -rf "$dir"
    neptone-pki csr -role "$role" -name "$name" -dir "$dir" >"/pki/.fp.tmp"
    mv "/pki/.fp.tmp" "$dir/fingerprint"
    printf '%s\n' "$name" >"$dir/name"
    rm -f "$dir/issued"
    log "created $role key for $name"
  fi
}

leaf() { # role name dir
  local role=$1 name=$2 dir=$3 issued
  issued=$(cat "$dir/issued" 2>/dev/null || echo 0)
  if [[ -f $dir/cert.pem && $((now - issued)) -lt $renew_after ]]; then return; fi
  rm -f "$dir/cert.pem.new"
  neptone-pki sign -role "$role" -name "$name" -ca "/pki/$role-ca" -csr "$dir/request.pem" -out "$dir/cert.pem.new" -hours 168 >/dev/null
  mv "$dir/cert.pem.new" "$dir/cert.pem"
  printf '%s\n' "$now" >"$dir/issued"
  log "issued $role leaf for $name (valid 168 h)"
}

intermediate() {
  local issued
  issued=$(cat /pki/issuing/issued 2>/dev/null || echo 0)
  if [[ -f /pki/issuing/issuing-ca.pem && $((now - issued)) -lt $issuing_renew_after ]]; then return; fi
  rm -rf /pki/issuing.new
  neptone-pki intermediate -ca /pki/listener-ca -dir /pki/issuing.new -days 180 >/dev/null
  printf '%s\n' "$now" >/pki/issuing.new/issued
  rm -rf /pki/issuing
  mv /pki/issuing.new /pki/issuing
  log "issued online issuing intermediate under the listener root (180 days)"
}

for r in server listener operator; do ca "$r"; done
printf '%s\n' "$layout" >/pki/layout
key server "$server_name" /pki/server
leaf server "$server_name" /pki/server
intermediate
key operator urn:neptone:operator:operator /pki/operator
leaf operator urn:neptone:operator:operator /pki/operator
for d in "${listeners[@]}"; do
  key listener "urn:neptone:device:$d" "/pki/device-$d"
  leaf listener "urn:neptone:device:$d" "/pki/device-$d"
done

# API TLS bundle (audio/docs/enrollment.md "TLS directory"); no legacy client-ca.pem.
# The API re-reads the directory every 10 s: write the issuing key before its
# certificate.
install -d -m 0500 -o 65532 -g 65532 /tls
put() { # mode src dst
  install -m "$1" -o 65532 -g 65532 "$2" "/tls/$3.tmp"
  mv "/tls/$3.tmp" "/tls/$3"
}
put 0400 /pki/server/key.pem key.pem
put 0444 /pki/server/cert.pem cert.pem
put 0444 /pki/server-ca/ca.pem server-ca.pem
put 0444 /pki/listener-ca/ca.pem listener-ca.pem
put 0444 /pki/operator-ca/ca.pem operator-ca.pem
put 0400 /pki/issuing/issuing-key.pem issuing-key.pem
put 0444 /pki/issuing/issuing-ca.pem issuing-ca.pem

# One-time operator enrollment for `neptone-api init`.
printf '{"uri":"urn:neptone:operator:operator","fingerprint":"%s","account_id":"operator","role":"operator"}\n' \
  "$(cat /pki/operator/fingerprint)" >/bootstrap/bootstrap.json
chown -R "$svc" /bootstrap
chmod 0500 /bootstrap
chmod 0400 /bootstrap/bootstrap.json

# Service volumes: owned by the image user, private.
for v in state backup exchange podcast-staging podcast-reports podcast-store transcode-cache; do
  chown "$svc" "/vol/$v"
  chmod 0700 "/vol/$v"
done

# Client bundles in the layout neptone-player -tls expects: cert.pem, key.pem,
# server-ca.pem (peer root) and client-ca.pem (the bundle's own root; this is
# the player's file name, not a TLS-directory file).
export_bundle() { # name src-dir own-root uri
  local o=/out/devices/$1
  rm -rf "$o"
  mkdir -p "$o"
  cp "$2/cert.pem" "$2/key.pem" "$2/fingerprint" "$o/"
  cp /pki/server-ca/ca.pem "$o/server-ca.pem"
  cp "/pki/$3-ca/ca.pem" "$o/client-ca.pem"
  printf '%s\n' "$4" >"$o/uri"
}
mkdir -p /out/devices
export_bundle operator /pki/operator operator urn:neptone:operator:operator
for d in "${listeners[@]}"; do export_bundle "$d" "/pki/device-$d" listener "urn:neptone:device:$d"; done
cp /pki/server-ca/ca.pem /out/server-ca.pem
cp /pki/listener-ca/ca.pem /out/listener-ca.pem
printf '%s\n' "$server_name" >/out/server-name
chmod -R go-rwx /out/devices
chown -R "${HOST_UID:-0}:${HOST_GID:-0}" /out 2>/dev/null || true
log "PKI ready: server name $server_name; roots server/listener/operator; issuing intermediate; operator + ${listeners[*]}"
