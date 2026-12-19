#!/usr/bin/env bash
# Proves the front door's crypto profile and header handling with real
# handshakes. Needs Docker; everything runs in throwaway containers on a
# private network.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
tag=mediavault-frontdoor:test
run=${MV_FRONTDOOR_TEST_PREFIX:-mvfd}-$$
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

# The log formats, read from the configuration itself. Every log variable
# and every sample expression in them must be on an allowlist, so nothing
# that can hold a request line, URL, header or cookie (%r, %HU, %HQ,
# %hr, %CC, req.hdr, path, query, capture.*) gets in by a later edit, and
# the prefix may only ever be set to a fixed string.
formats=$(grep -E '^\s*(error-)?log-format ' "$here/haproxy.cfg" | sed -E 's/^\s*(error-)?log-format "(.*)"$/\2/')
[ "$(grep -c . <<<"$formats")" -eq 2 ] && pass "two log formats" || bad "log formats: $formats"
# Field names (%(name)) dropped, the rest split into sample expressions
# and log variables.
formats=$(sed -E 's/%\([a-z_]+\)/%/g' <<<"$formats")
exprs=$(grep -o '%\[[^]]*\]' <<<"$formats" | sort -u)
vars=$(sed -E 's/%\[[^]]*\]//g' <<<"$formats" | grep -oE '%(\{[^}]*\})?[A-Za-z]+' | sed -E 's/%(\{[^}]*\})?//' | sort -u)
allowed_vars='B HM ST Ta Tc TR Tr Tw ci o sslc sslv ts'
allowed_exprs='%[date(0,ms),ms_utime(%Y-%m-%dT%H:%M:%S.%3NZ)]
%[fc_err,bool,iif(tls_refused,http_not_forwarded)]
%[fc_err_str,regsub(^Success\$,)]
%[ssl_fc_cipherlist_bin(1),hex]
%[ssl_fc_curve]
%[ssl_fc_eclist_bin(1),hex]
%[ssl_fc_err_str]
%[ssl_fc_sigalgs_bin,hex]
%[ssl_fc_sni]
%[ssl_fc_supported_versions_bin(1),hex]
%[str(frontdoor)]
%[str(http_request)]
%[var(txn.prefix)]
%[var(txn.request_id)]
%[var(sess.cipher)]
%[var(sess.group)]
%[var(sess.tls_version)]'
stray=$(comm -23 <(tr ' ' '\n' <<<"$vars") <(tr ' ' '\n' <<<"$allowed_vars" | sort -u))
[ -z "$stray" ] && pass "log formats use only allowed log variables" || bad "log variables not on the allowlist: $stray"
stray=$(comm -23 <(cat <<<"$exprs") <(sort -u <<<"$allowed_exprs"))
[ -z "$stray" ] && pass "log formats use only allowed sample expressions" || bad "sample expressions not on the allowlist: $stray"
grep -Eq '^\s*(http-request|http-response|tcp-request [a-z]+) capture|^\s*capture |^\s*(option (httplog|tcplog|httpslog)|log-format-sd)' "$here/haproxy.cfg" &&
	bad "the configuration captures headers or uses a stock log format" || pass "no header captures, no stock log format"
grep -E 'set-var\(txn\.prefix\)' "$here/haproxy.cfg" | grep -Ev 'set-var\(txn\.prefix\) str\(' && bad "txn.prefix set from something other than a constant" || pass "prefix only from constants"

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
    http-request return status 200 content-type text/plain lf-string "backend=%[env(NAME)] path=%[path] rid=%[req.fhdr(X-Request-Id)] rids=%[req.fhdr_cnt(X-Request-Id)] xff=%[req.hdr(X-Forwarded-For)] fwd=%[req.hdr(Forwarded)] proto=%[req.hdr(X-Forwarded-Proto)] via=%[req.fhdr(X-MediaVault-Via)] vias=%[req.fhdr_cnt(X-MediaVault-Via)]\n"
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
edge_client=$(sed -n 's/^self=//p' <<<"$out")
line=$(grep '^backend=' <<<"$out" || true)
grep -q 'Ciphersuite: TLS_AES_256_GCM_SHA384' <<<"$out" && grep -q 'Negotiated TLS1.3 group: X25519MLKEM768' <<<"$out" &&
	pass "edge bind: same TLS profile" || bad "edge bind TLS: $out"
[ -n "$edge_client" ] && grep -q "xff=$edge_client " <<<"$line" && pass "edge bind: X-Forwarded-For is the PROXY v2 client address" || bad "edge bind xff (client $edge_client): $line"
grep -q 'via=edge vias=1' <<<"$line" && pass "edge bind: one X-MediaVault-Via: edge" || bad "edge bind via: $line"
grep -q 'rids=1 ' <<<"$line" && pass "edge bind: a request id is made" || bad "edge bind request id: $line"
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

# Requests that carry credentials in every place a client can put them:
# a play URL's path, the sign-in callback's query, a cookie, the
# Authorization header and the User-Agent. None of it may reach the log.
secret_req() {
	printf 'GET %s HTTP/1.1\r\nHost: frontdoor.test\r\nCookie: s=cookieSECRET\r\nAuthorization: Bearer authSECRET\r\nUser-Agent: uaSECRET\r\n%sConnection: close\r\n\r\n' "$1" "${2:-}" |
		client s_client -connect frontdoor.test:8443 -servername frontdoor.test -ign_eof -quiet 2>/dev/null | grep '^backend=' || true
}
secret_req /api/v1/play/sessSECRET/tokSECRET/master.m3u8 >/dev/null
secret_req '/core/v1/auth/oidc/callback?code=codeSECRET&state=stateSECRET' >/dev/null
# Request ids: one is made when the client sent none, a client's id in
# the server's format (24 lower-case hex) is kept, anything else replaced.
# Request ids are always the front door's own: whatever X-Request-Id the
# client sent, well-formed or not, once or repeated, is replaced, the
# server sees exactly one, and the client's value is never logged.
own=0123456789abcdef01234567 own2=76543210fedcba9876543210
got_none=$(secret_req /api/v1/system)
got_own=$(secret_req /v1/libraries "X-Request-Id: $own"$'\r\n')
got_two=$(secret_req /o/v1/x "X-Request-Id: $own"$'\r\n'"X-Request-Id: $own2"$'\r\n')
got_bad=$(secret_req /admin/x "X-Request-Id: ridSECRET-0123456789abcdef"$'\r\n')
rid() { sed -n 's/.* rid=\([^ ]*\) rids=1 .*/\1/p' <<<"$1"; }
rid_none=$(rid "$got_none") rid_own=$(rid "$got_own") rid_two=$(rid "$got_two") rid_bad=$(rid "$got_bad")
grep -Eqx '[0-9a-f]{24}' <<<"$rid_none" && pass "a request id is made in the server's format" || bad "made request id: $got_none"
grep -Eqx '[0-9a-f]{24}' <<<"$rid_own" && [ "$rid_own" != "$own" ] && pass "a client's well-formed request id is replaced" || bad "well-formed request id: $got_own"
grep -Eqx '[0-9a-f]{24}' <<<"$rid_two" && [ "$rid_two" != "$own" ] && [ "$rid_two" != "$own2" ] && pass "repeated request ids are replaced by one" || bad "repeated request ids: $got_two"
grep -Eqx '[0-9a-f]{24}' <<<"$rid_bad" && pass "a malformed request id is replaced" || bad "malformed request id: $got_bad"

sleep 1
# Standard output holds the log; HAProxy's own notices go to standard error.
logs=$(docker logs "$run-fd" 2>/dev/null)
if jq -e -s 'length > 0' <<<"$logs" >/dev/null 2>&1; then pass "every log line is JSON"; else bad "log is not JSON lines: $(head -3 <<<"$logs")"; fi
if grep -Eqi 'secret|m3u8|callback|code=|state=|\?' <<<"$logs"; then
	bad "the log holds a path, query, header or cookie: $(grep -Ei 'secret|m3u8|callback|\?' <<<"$logs" | head -3)"
else
	pass "no path, query, token, cookie, Authorization or User-Agent in the log"
fi
reqs=$(jq -c 'select(.msg == "http_request")' <<<"$logs")
fields='["time","service","msg","request_id","client_ip","method","prefix","status","bytes","duration_ms","request_ms","queue_ms","connect_ms","response_ms","termination","tls_version","cipher","group","sni"]'
jq -e -s --argjson f "$fields" 'length > 0 and all(.[]; (keys_unsorted == $f))' <<<"$reqs" >/dev/null && pass "request lines have exactly the documented fields" || bad "request fields: $(head -1 <<<"$reqs")"
jq -e -s 'all(.[]; .tls_version == "TLSv1.3" and .cipher == "TLS_AES_256_GCM_SHA384" and .group == "X25519MLKEM768" and .sni == "frontdoor.test" and (.status | type) == "number")' <<<"$reqs" >/dev/null &&
	pass "request lines carry the agreed version, cipher and group" || bad "request TLS fields: $(head -1 <<<"$reqs")"
if grep -Eq "$own|$own2" <<<"$logs"; then bad "a client's request id was logged"; else pass "client request ids never logged"; fi
for id in "$rid_none" "$rid_own" "$rid_two" "$rid_bad"; do
	jq -e -s --arg id "$id" 'any(.[]; .request_id == $id)' <<<"$reqs" >/dev/null && pass "request id $id logged" || bad "request id $id not in the log"
done
for p in /api/v1 /core/v1 /v1 /o/v1 /admin other; do
	jq -e -s --arg p "$p" 'any(.[]; .prefix == $p)' <<<"$reqs" >/dev/null && pass "prefix $p logged" || bad "prefix $p never logged"
done
jq -e -s --arg ip "$edge_client" 'any(.[]; .client_ip == $ip)' <<<"$reqs" >/dev/null && pass "edge bind requests logged with the client's address" || bad "no request line for the edge client $edge_client"
jq -e -s 'all(.[]; .prefix | IN("/api/v1", "/core/v1", "/v1", "/o/v1", "/admin", "other"))' <<<"$reqs" >/dev/null && pass "prefixes from the fixed list only" || bad "prefixes: $(jq -r .prefix <<<"$reqs" | sort -u)"

# Each refusal is logged with what the client offered: the X25519-only
# client's groups are exactly 001D, the AES-128-only client's ciphers 1301.
refusals=$(jq -c 'select(.msg == "tls_refused")' <<<"$logs")
n=$(grep -c . <<<"$refusals" || true)
[ "$n" -ge 5 ] && pass "refusals logged ($n tls_refused lines)" || bad "refusal log lines: $n"
jq -e -s 'any(.[]; .groups == "001D")' <<<"$refusals" >/dev/null && pass "refusal log names the offered groups" || bad "groups not logged: $(head -3 <<<"$refusals")"
jq -e -s 'any(.[]; .ciphers == "1301")' <<<"$refusals" >/dev/null && pass "refusal log names the offered ciphers" || bad "ciphers not logged: $(head -3 <<<"$refusals")"
# OpenSSL reads the SNI only after the cipher suites, so a client refused
# for its ciphers or version has none on record.
jq -e -s 'all(.[]; (.client_ip | length) > 0 and (.err | length) > 0 and .err != "Success" and .tls_version == "" and .cipher == "" and .group == "") and any(.[]; .sni == "frontdoor.test")' <<<"$refusals" >/dev/null && pass "refusal lines name the client, SNI and reason" || bad "refusal fields: $(head -1 <<<"$refusals")"

# One connection at a time, so its line is the only new one: a handshake
# that completes and closes without a request is http_not_forwarded with the
# agreed parameters and no error; a classical-only offer is tls_refused.
new_line() {
	local before
	before=$(docker logs "$run-fd" 2>/dev/null | grep -c . || true)
	client s_client -connect frontdoor.test:8443 -servername frontdoor.test "$@" </dev/null >/dev/null 2>&1 || true
	sleep 0.5
	docker logs "$run-fd" 2>/dev/null | tail -n +"$((before + 1))"
}
line=$(new_line)
jq -e -s 'length == 1 and .[0].msg == "http_not_forwarded" and .[0].status == 400 and .[0].termination == "CR" and .[0].err == "" and .[0].ssl_err == "" and .[0].tls_version == "TLSv1.3" and .[0].cipher == "TLS_AES_256_GCM_SHA384" and .[0].group == "X25519MLKEM768"' <<<"$line" >/dev/null &&
	pass "handshake then close is http_not_forwarded (400 CR) with the agreed parameters" || bad "handshake then close: $line"
line=$(new_line -tls1_3 -groups X25519)
jq -e -s 'length == 1 and .[0].msg == "tls_refused" and .[0].status == 0 and .[0].termination == "PR" and .[0].groups == "001D" and (.[0].ssl_err | length) > 0 and .[0].group == ""' <<<"$line" >/dev/null &&
	pass "an X25519-only offer is tls_refused" || bad "X25519-only offer: $line"

# The rest: canaries in every place a client can put text (HTTP/1.1 and
# HTTP/2, rejected requests included), thousands of request ids, each kind
# of connection that ends without a request, odd SNIs, and hammering with
# failed handshakes, against a front door of its own.
"$here/independent_test.sh" || fail=1

exit $fail
