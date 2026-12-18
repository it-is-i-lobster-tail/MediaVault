#!/usr/bin/env bash
# Independent checks of the front door's logs and request ids, written apart
# from test.sh: it starts its own HAProxy (built from this directory) and its
# own tiny backend, drives them with the Python client next to it
# (independent_test.py, standard library only, run in test-client.Dockerfile's
# image so its default ClientHello offers the hybrid group), and reads the
# proxy's standard output and standard error back. test.sh runs it.
#
# Needs Docker only. Containers are named $MV_FRONTDOOR_TEST_PREFIX-ind-*
# (default mvfd); only those are stopped. Port: MV_FD_TEST_PORT (default
# 18710) on 127.0.0.1.
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
port=${MV_FD_TEST_PORT:-18710}
run=${MV_FRONTDOOR_TEST_PREFIX:-mvfd}-ind-$$
tag=$run-image
net=$run-net
work=$(mktemp -d)
chmod 0755 "$work"
image=$(sed -n 's/^FROM //p' "$here/Dockerfile")

cleanup() {
	docker rm -f "$run-fd" "$run-server" >/dev/null 2>&1 || true
	docker network rm "$net" >/dev/null 2>&1 || true
	docker rmi "$tag" "$tag-client" >/dev/null 2>&1 || true
	[ -n "${KEEP:-}" ] || rm -rf "$work"
}
trap cleanup EXIT

docker build -q -t "$tag" "$here" >/dev/null
docker build -q -t "$tag-client" - <"$here/test-client.Dockerfile" >/dev/null
docker network create "$net" >/dev/null

docker run --rm --user "$(id -u):$(id -g)" -v "$work:/w" --entrypoint sh "$image" -c '
	set -e
	cd /w
	openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha384 -nodes \
		-keyout key.pem -out cert.pem -days 1 -subj /CN=frontdoor.test \
		-addext subjectAltName=DNS:frontdoor.test 2>/dev/null
	cat cert.pem key.pem > bundle.pem
	chmod 0644 bundle.pem'

# The backend echoes what it received: the request id (first and count), and
# the forwarding headers (first and count), plus the status the path asks for.
body='backend path=%[path] rid=%[req.fhdr(X-Request-Id)] ridn=%[req.fhdr_cnt(X-Request-Id)] xff=%[req.fhdr(X-Forwarded-For)] xffn=%[req.fhdr_cnt(X-Forwarded-For)] fwd=%[req.fhdr(Forwarded)] fwdn=%[req.fhdr_cnt(Forwarded)] real=%[req.fhdr(X-Real-IP)] realn=%[req.fhdr_cnt(X-Real-IP)] conn=%[req.fhdr(Connection)] \n'
cat > "$work/backend.cfg" <<CFG
defaults
    mode http
    timeout connect 5s
    timeout client 30s
    timeout server 30s
frontend be
    bind :8080
    http-request return status 404 content-type text/plain lf-string "$body" if { path_beg /s404 }
    http-request return status 500 content-type text/plain lf-string "$body" if { path_beg /s500 }
    http-request return status 200 content-type text/plain lf-string "$body"
CFG
docker run -d --name "$run-server" --network "$net" --network-alias server \
	-v "$work/backend.cfg:/usr/local/etc/haproxy/haproxy.cfg:ro" "$image" >/dev/null
docker run -d --name "$run-fd" --network "$net" --network-alias frontdoor.test \
	-p "127.0.0.1:$port:8443" \
	-e MV_FRONTDOOR_CERT=/certs/bundle.pem -e MV_SERVER_ADDR=server:8080 \
	-v "$work:/certs:ro" "$tag" >/dev/null

# The client runs on the host's network (the published port) and talks to
# the host's Docker for the proxy's log and for OpenSSL's command line.
pyrun() {
	docker run --rm -i --network host -v /var/run/docker.sock:/var/run/docker.sock \
		-v "$here:/t:ro" -e FD_CONTAINER="$run-fd" -e FD_PORT="$port" -e FD_NET="$net" -e FD_OPENSSL_IMAGE="$image" \
		"$tag-client" python3 "$@"
}
for _ in $(seq 1 100); do
	pyrun - "$port" <<'PY' && break || sleep 0.3
import socket, sys
socket.create_connection(("127.0.0.1", int(sys.argv[1])), 2).close()
PY
done

pyrun /t/independent_test.py
