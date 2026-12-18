#!/usr/bin/env bash
# Proves the front door's crypto profile and header handling with real
# handshakes. Needs Docker; everything runs in throwaway containers on a
# private network.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
tag=mediavault-frontdoor:test
run=mvfd-$$
net=$run-net
work=$(mktemp -d)
chmod 0755 "$work"
image=$(sed -n 's/^FROM //p' "$here/Dockerfile")

cleanup() {
	docker rm -f "$run-fd" "$run-server" "$run-edge" >/dev/null 2>&1 || true
	docker network rm "$net" >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT
[ -n "${KEEP:-}" ] && trap - EXIT

fail=0
pass() { printf 'ok   %s\n' "$1"; }
bad() { printf 'FAIL %s\n' "$1"; fail=1; }

docker build -q -t "$tag" "$here" >/dev/null
docker network create --internal "$net" >/dev/null

# An ECDSA P-256 certificate, made with the image's own OpenSSL 3.5.
docker run --rm --user "$(id -u):$(id -g)" -v "$work:/w" --entrypoint sh "$image" -c '
	set -e
	cd /w
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha384 -nodes \
		-keyout key.pem -out cert.pem -days 1 -subj /CN=frontdoor.test \
		-addext subjectAltName=DNS:frontdoor.test 2>/dev/null
	cat cert.pem key.pem > bundle.pem
	chmod 0644 bundle.pem'

# The stub backend answers with the forwarding headers it received, so the
# test sees exactly what a service behind the front door would.
cat > "$work/backend.cfg" <<'CFG'
defaults
    mode http
    timeout connect 5s
    timeout client 10s
    timeout server 10s
frontend be
    bind :8080
    http-request return status 200 content-type text/plain lf-string "backend=%[env(NAME)] path=%[path] xff=%[req.hdr(X-Forwarded-For)] fwd=%[req.hdr(Forwarded)] proto=%[req.hdr(X-Forwarded-Proto)] via=%[req.fhdr(X-MediaVault-Via)] vias=%[req.fhdr_cnt(X-MediaVault-Via)]\n"
CFG
# A stand-in for the edge's front door: it forwards the TCP stream for the
# core's name unopened, with the client's address in PROXY v2.
cat > "$work/edge.cfg" <<'CFG'
defaults
    mode tcp
    timeout connect 5s
    timeout client 10s
    timeout server 10s
frontend sni
    bind :8443
    default_backend core
backend core
    server frontdoor frontdoor.test:8444 send-proxy-v2
CFG
for be in server; do
	docker run -d --name "$run-$be" --network "$net" --network-alias "$be" \
		-e NAME=$be -v "$work/backend.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro" "$image" >/dev/null
done

docker run -d --name "$run-fd" --network "$net" --network-alias frontdoor.test \
	-e MV_FRONTDOOR_CERT=/certs/bundle.pem -e MV_SERVER_ADDR=server:8080 -e MV_FRONTDOOR_EDGE_ADDR=:8444 \
	-v "$work:/certs:ro" "$tag" >/dev/null
# After the front door, whose name the edge's config resolves at start.
docker run -d --name "$run-edge" --network "$net" --network-alias edge.test \
	-v "$work/edge.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro" "$image" >/dev/null

client() {
	docker run --rm -i --network "$net" --entrypoint openssl "$image" "$@"
}

for _ in $(seq 1 50); do
	if client s_client -connect frontdoor.test:8443 -servername frontdoor.test </dev/null >/dev/null 2>&1; then
		break
	fi
	sleep 0.2
done

# Accepted: OpenSSL's default offer (AES-128, AES-256 and ChaCha20; hybrid and
# classical groups), as Apple's stack and current browsers send it: the
# front door must pick the strict choice out of a mixed offer.
out=$(printf 'GET /api/v1/system HTTP/1.1\r\nHost: frontdoor.test\r\nX-Forwarded-For: 6.6.6.6\r\nForwarded: for=6.6.6.6\r\nX-MediaVault-Via: edge\r\nConnection: close\r\n\r\n' |
	client s_client -connect frontdoor.test:8443 -servername frontdoor.test -ign_eof -brief 2>&1 || true)
grep -q 'Protocol version: TLSv1.3' <<<"$out" && pass "TLS 1.3" || bad "TLS 1.3: $out"
grep -q 'Ciphersuite: TLS_AES_256_GCM_SHA384' <<<"$out" && pass "AES-256-GCM chosen" || bad "AES-256-GCM: $out"
grep -q 'Negotiated TLS1.3 group: X25519MLKEM768' <<<"$out" && pass "X25519MLKEM768 agreed" || bad "X25519MLKEM768: $out"
grep -q 'Signature type: ecdsa_secp256r1_sha256' <<<"$out" && pass "ECDSA P-256 server signature" || bad "ECDSA P-256: $out"
line=$(grep '^backend=' <<<"$out" || true)
grep -q 'backend=server path=/api/v1/system' <<<"$line" && pass "video API reaches the server" || bad "routing: $line"
if grep -q '6\.6\.6\.6' <<<"$line"; then bad "forged forwarding header reached the backend: $line"; else pass "forged X-Forwarded-For and Forwarded dropped"; fi
grep -Eq 'xff=[0-9a-f.:]+ ' <<<"$line" && pass "X-Forwarded-For set from the connection" || bad "X-Forwarded-For: $line"
grep -q 'proto=https' <<<"$line" && pass "X-Forwarded-Proto https" || bad "proto: $line"
grep -q 'via= vias=0' <<<"$line" && pass "main bind strips X-MediaVault-Via" || bad "via on the main bind: $line"

# Through the edge: the client's own address (not the edge's) arrives in
# X-Forwarded-For, and one X-MediaVault-Via: edge replaces the client's.
out=$(docker run --rm -i --network "$net" --entrypoint sh "$image" -c '
	echo "self=$(hostname -i)"
	printf "GET /api/v1/system HTTP/1.1\r\nHost: frontdoor.test\r\nX-Forwarded-For: 6.6.6.6\r\nX-MediaVault-Via: core\r\nX-MediaVault-Via: edge\r\nConnection: close\r\n\r\n" |
		openssl s_client -connect edge.test:8443 -servername frontdoor.test -ign_eof -brief 2>&1' || true)
self=$(sed -n 's/^self=//p' <<<"$out")
line=$(grep '^backend=' <<<"$out" || true)
grep -q 'Ciphersuite: TLS_AES_256_GCM_SHA384' <<<"$out" && grep -q 'Negotiated TLS1.3 group: X25519MLKEM768' <<<"$out" &&
	pass "edge bind: same TLS profile" || bad "edge bind TLS: $out"
[ -n "$self" ] && grep -q "xff=$self " <<<"$line" && pass "edge bind: X-Forwarded-For is the PROXY v2 client address" || bad "edge bind xff (client $self): $line"
grep -q 'via=edge vias=1' <<<"$line" && pass "edge bind: one X-MediaVault-Via: edge" || bad "edge bind via: $line"
if grep -q '6\.6\.6\.6' <<<"$line"; then bad "edge bind passed a forged X-Forwarded-For: $line"; else pass "edge bind drops forged X-Forwarded-For"; fi
if client s_client -connect frontdoor.test:8444 -servername frontdoor.test </dev/null >/dev/null 2>&1; then
	bad "edge bind accepted a connection without PROXY v2"
else
	pass "edge bind refuses a connection without PROXY v2"
fi
route() {
	local path=$1 want=$2 got
	got=$(printf 'GET %s HTTP/1.1\r\nHost: frontdoor.test\r\nConnection: close\r\n\r\n' "$path" |
		client s_client -connect frontdoor.test:8443 -servername frontdoor.test -ign_eof -quiet 2>/dev/null | grep '^backend=' || true)
	grep -q "backend=$want path=$path " <<<"$got" && pass "$path goes to $want" || bad "$path: $got"
}
route /v1/libraries server
route /v1 server
route /core/v1/auth/oidc/start server
route /core/v1 server
route /.well-known/apple-app-site-association server
route /admin server
route / server
if [ $fail -ne 0 ]; then
	docker logs "$run-fd" 2>&1 | tail -20
	exit 1
fi

# Refused: each weaker offer must fail the handshake outright.
refused() {
	local name=$1
	shift
	if client s_client -connect frontdoor.test:8443 -servername frontdoor.test "$@" </dev/null >/dev/null 2>&1; then
		bad "$name was accepted"
	else
		pass "$name refused"
	fi
}
refused "AES-128-GCM only" -tls1_3 -ciphersuites TLS_AES_128_GCM_SHA256
refused "ChaCha20-Poly1305 only" -tls1_3 -ciphersuites TLS_CHACHA20_POLY1305_SHA256
refused "classical X25519 only" -tls1_3 -groups X25519
refused "classical P-256 only" -tls1_3 -groups P-256
refused "TLS 1.2" -tls1_2

# Each refusal is logged with what the client offered: the X25519-only
# client's groups are exactly 001d, the AES-128-only client's ciphers 1301.
sleep 1
logs=$(docker logs "$run-fd" 2>&1)
n=$(grep -c 'tls_refused' <<<"$logs" || true)
[ "$n" -ge 5 ] && pass "refusals logged ($n tls_refused lines)" || bad "refusal log lines: $n"
grep -q 'tls_refused.* groups=001D ' <<<"$logs" && pass "refusal log names the offered groups" || bad "groups not logged: $(grep tls_refused <<<"$logs" | head -3)"
grep -Eq 'ua="[^"]*" tls=TLSv1.3/TLS_AES_256_GCM_SHA384 group=X25519MLKEM768' <<<"$logs" && pass "requests logged with User-Agent and agreed group" || bad "request log: $(grep -v tls_refused <<<"$logs" | tail -2)"
if grep -q '/api/v1/system' <<<"$logs"; then bad "a request line was logged"; else pass "no request line logged"; fi
grep -q " edge~ server/" <<<"$logs" && pass "edge bind requests logged" || bad "no edge bind request in the log"
grep -q 'tls_refused.* ciphers=1301 ' <<<"$logs" && pass "refusal log names the offered ciphers" || bad "ciphers not logged: $(grep tls_refused <<<"$logs" | head -3)"

exit $fail
