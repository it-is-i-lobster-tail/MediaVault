#!/usr/bin/env bash
# Runs as root in the compose `console-prep` service (neptone-devtools image),
# after `prep`. Throwaway credentials for the admin console:
#   - a classical ECDSA P-384 console CA and browser-facing server leaf
#     (browsers have no ML-DSA; the key exchange is still X25519MLKEM768 only)
#   - an ML-DSA-65 client leaf urn:neptone:console:console for console -> API,
#     under the operator root when the stack has one, else the legacy client root
#   - a random 256-bit bootstrap secret
# Installs them into the console volume (owned by 65532) and exports the
# console CA, the secret and the client fingerprint to /out/console for the
# host (browser trust, sign-in, provisioning). Idempotent.
set -euo pipefail
umask 077

name=${NEPTONE_CONSOLE_NAME:-localhost}
# NEPTONE_CONSOLE_RENEW=1 (make console-renew) re-signs both leaves now. The
# API leaf keeps its key, so the console's binding (fingerprint) stays valid;
# the running console picks the new files up within 30 s.
renew=${NEPTONE_CONSOLE_RENEW:-0}
uri=urn:neptone:console:console
svc=65532:65532
now=$(date +%s)
log() { printf 'console-prep: %s\n' "$*"; }

[[ -f /pki/server-ca/ca.pem ]] || { echo "console-prep: run prep first" >&2; exit 1; }
if [[ -f /pki/operator-ca/ca.pem ]]; then role=operator; else role=client; fi

# Browser-facing CA and leaf (90 days; renewed after 60 or on a name change).
if [[ ! -f /pki/console-ca/ca.pem ]]; then
  rm -rf /pki/console-ca
  neptone-pki console-ca -dir /pki/console-ca
  log "created console CA (ECDSA P-384)"
fi
issued=$(cat /pki/console-web/issued 2>/dev/null || echo 0)
if [[ $renew == 1 || ! -f /pki/console-web/cert.pem || "$(cat /pki/console-web/name 2>/dev/null)" != "$name" || $((now - issued)) -gt $((60 * 86400)) ]]; then
  rm -rf /pki/console-web
  neptone-pki console-cert -ca /pki/console-ca -dir /pki/console-web -name "$name"
  printf '%s\n' "$name" >/pki/console-web/name
  printf '%s\n' "$now" >/pki/console-web/issued
  log "issued console browser certificate for $name (P-384, 90 days)"
fi

# Console -> API client (ML-DSA-65, 168 h; renewed after 96 h).
d=/pki/console-api
if [[ ! -f $d/key.pem || "$(cat "$d/role" 2>/dev/null)" != "$role" ]]; then
  rm -rf "$d"
  neptone-pki csr -role "$role" -name "$uri" -dir "$d" >/pki/.console-fp.tmp
  mv /pki/.console-fp.tmp "$d/fingerprint"
  printf '%s\n' "$role" >"$d/role"
  log "created console client key ($uri, $role root)"
fi
issued=$(cat "$d/issued" 2>/dev/null || echo 0)
if [[ $renew == 1 || ! -f $d/cert.pem || $((now - issued)) -gt $((96 * 3600)) ]]; then
  neptone-pki sign -role "$role" -name "$uri" -ca "/pki/$role-ca" -csr "$d/request.pem" -out "$d/cert.pem.new" -hours 168 >/dev/null
  mv "$d/cert.pem.new" "$d/cert.pem"
  printf '%s\n' "$now" >"$d/issued"
  log "issued console client leaf (valid 168 h)"
fi

# Bootstrap secret: 32 random bytes, base64url (43 characters).
if [[ ! -s /pki/console-secret ]]; then
  head -c 32 /dev/urandom | base64 | tr '+/' '-_' | tr -d '=\n' >/pki/console-secret
  log "generated a new bootstrap secret"
fi

# Console volume: exactly the files neptone-console reads.
install -d -m 0500 -o 65532 -g 65532 /console
put() { install -m "$1" -o 65532 -g 65532 "$2" "/console/$3.tmp" && mv "/console/$3.tmp" "/console/$3"; }
# Served chain: leaf + console CA. Sending the CA lets a browser profile pin
# its SPKI (Chromium --ignore-certificate-errors-spki-list) instead of the
# short-lived leaf; it adds no trust by itself.
cat /pki/console-web/cert.pem /pki/console-ca/ca.pem >/pki/console-web/chain.pem
put 0444 /pki/console-web/chain.pem web-cert.pem
put 0400 /pki/console-web/key.pem web-key.pem
put 0444 /pki/console-ca/ca.pem web-ca.pem
put 0444 "$d/cert.pem" api-cert.pem
put 0400 "$d/key.pem" api-key.pem
put 0444 "/pki/$role-ca/ca.pem" operator-ca.pem
put 0444 /pki/server-ca/ca.pem server-ca.pem
put 0400 /pki/console-secret bootstrap-secret
chown "$svc" /console

# Host exports: CA for browser trust, the secret for sign-in, the client
# identity for provisioning. Never the keys.
mkdir -p /out/console
cp /pki/console-ca/ca.pem /out/console/ca.pem
cp /pki/console-secret /out/console/bootstrap-secret
cp "$d/fingerprint" /out/console/fingerprint
printf '%s\n' "$uri" >/out/console/uri
chmod 0700 /out/console
chmod 0600 /out/console/*
chown -R "${HOST_UID:-0}:${HOST_GID:-0}" /out/console 2>/dev/null || true
log "console credentials ready (browser name $name)"
