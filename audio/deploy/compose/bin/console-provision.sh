#!/usr/bin/env bash
# Binds the console's client certificate to the operator-role account
# "console" (compose `console-provision`, neptone-devtools image, on the stack
# network). Uses the operator test device; idempotent. Audit entries made via
# the console then name the account "console".
set -euo pipefail
name=${NEPTONE_SERVER_NAME:-localhost}
ip=$(getent hosts api | awk '{print $1; exit}')
[[ -n $ip ]] || { echo "cannot resolve api on the compose network" >&2; exit 1; }
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
body=$(printf '{"uri":"%s","fingerprint":"%s","account_id":"console","role":"operator"}' "$(cat /console/uri)" "$(cat /console/fingerprint)")
if printf '%s' "$body" | neptone-player -tls /devices/operator -name "$name" -endpoint "$ip:${NEPTONE_OPERATOR_PORT:-8443}" post /v1/admin/devices >"$work/out" 2>"$work/err"; then
  echo "console-provision: bound $(cat /console/uri) to operator account console"
elif grep -q device_already_registered "$work/out"; then
  echo "console-provision: $(cat /console/uri) already bound"
else
  cat "$work/out" "$work/err" >&2
  exit 1
fi
