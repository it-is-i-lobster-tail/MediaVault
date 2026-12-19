#!/usr/bin/env bash
# Passkeys end to end under a real host name (make passkey-test; CI job
# passkey).
#
#   deploy/test/passkey.sh [SERVER_IMAGE]
#
# WebAuthn refuses IP addresses as relying party ids, and the e2e suite can
# only use http://localhost. Here everything runs in Docker on one internal
# network (no way out): MediaVault (the image under test) answers as
# https://mediavault.test through a TLS-terminating proxy (passkey-tools, with
# a test CA made at run time), so the relying party id is mediavault.test and
# the origin https://mediavault.test. The proxy also answers as other.test,
# a name the server never configured. Email sign-in goes through a fake SMTP
# relay in the container whose network namespace MediaVault shares; the codes
# reach mediavaultctl through a pipe, never a terminal or this script's output.
# mediavaultctl (from the image under test) runs in two client containers that
# trust the test CA through SSL_CERT_FILE. Its authenticator is the software
# test authenticator (passkeytest), not a platform authenticator.
#
# Checks: server info and the sign-in options name mediavault.test; the
# apple-app-site-association file lists the configured app; the first admin
# (mediavault user create --admin --email) signs in by email code; passkey
# register, list, sign out, login --passkey, an authenticated call; from
# other.test a registration is refused, and so is a sign-in with the same
# key claiming the other origin; passkey remove, after which login --passkey
# fails; a server whose public URL has an IP address reports passkeys off,
# and plain http to a non-loopback address is refused at start-up.
set -euo pipefail

SERVER_IMAGE=${1:-mediavault:dev}
cd "$(dirname "$0")/../.."

P=cmpasskey-$$
TOOLS=mediavault-passkey-tools:$P
NET=$P-net
HOST=mediavault.test
OTHER=other.test
APP=ABCDE12345.app.mediavault.test
ADMIN=olive@example.test
SECONDS=0

step() { printf '\n== %s (%ds)\n' "$*" "$SECONDS"; }
fail() { echo "FAIL: $*"; exit 1; }
# logs C: a container's whole log. Read into a variable before grep -q,
# which stops reading early (a pipe would then fail under pipefail).
logs() { docker logs "$1" 2>&1; }

cleanup() {
	rc=$?
	if [ $rc -ne 0 ]; then
		for c in server proxy backend ipserver; do
			echo "---- $c logs ----"
			docker logs --tail 100 "$P-$c" 2>&1 || true
		done
	fi
	docker rm -f "$P-server" "$P-proxy" "$P-backend" "$P-client" "$P-client2" "$P-ipserver" "$P-ipholder" >/dev/null 2>&1 || true
	docker network rm "$NET" >/dev/null 2>&1 || true
	docker volume rm "$P-shared" "$P-data" "$P-data2" "$P-keys" "$P-store" "$P-store2" >/dev/null 2>&1 || true
	docker rmi "$TOOLS" >/dev/null 2>&1 || true
	echo "passkey: exit $rc after ${SECONDS}s"
	exit $rc
}
trap cleanup EXIT

step "tooling image"
docker build -q --load -f deploy/test/passkey/Dockerfile -t "$TOOLS" .. >/dev/null

step "network, volumes, test CA, key file"
docker network create --internal "$NET" >/dev/null
SUBNET=$(docker network inspect -f '{{(index .IPAM.Config 0).Subnet}}' "$NET")
for v in shared data data2 keys store store2; do docker volume create "$P-$v" >/dev/null; done
docker run --rm --user 0 --network none -v "$P-shared:/shared" -v "$P-data:/d" -v "$P-data2:/d2" -v "$P-keys:/k" -v "$P-store:/s" -v "$P-store2:/s2" "$TOOLS" \
	sh -c 'chown 65532:65532 /shared /d /d2 /k /s /s2 && chmod 0700 /d /d2 /k /s /s2'
# The key file from the image's own keys init, on a volume apart from the
# data (keys init refuses a place inside it), mounted read-only into every
# server container.
docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 65532:65532 \
	-v "$P-keys:/keys" "$SERVER_IMAGE" keys init --out /keys/key-file >/dev/null
docker run --rm --user 0 --network none -v "$P-keys:/k" "$TOOLS" chmod 0400 /k/key-file
docker run --rm --user 65532:65532 --network none -v "$P-shared:/shared" "$TOOLS" \
	passkey-tools certs -dir /shared -names "$HOST,$OTHER"

step "fake SMTP relay"
docker run -d --name "$P-backend" --network "$NET" --network-alias backend --user 65532:65532 \
	-v "$P-shared:/shared" "$TOOLS" passkey-tools mail -dir /shared >/dev/null
SMTP_ADDR=
for _ in $(seq 60); do
	SMTP_ADDR=$(docker exec "$P-backend" cat /shared/smtp-addr 2>/dev/null || true)
	[ -n "$SMTP_ADDR" ] && break
	sleep 0.5
done
[ -n "$SMTP_ADDR" ] || fail "the relay wrote no address"

harden=(--read-only --cap-drop ALL --security-opt no-new-privileges --user 65532:65532 --pids-limit 256 --tmpfs /tmp:size=16m,mode=1777)
keys=(-v "$P-keys:/keys:ro" -e MEDIAVAULT_KEY_FILE=/keys/key-file)
# The object store: an fs store on its own volume (0700, the server's),
# apart from the data directory; the IP-address servers have their own.
store=(-v "$P-store:/store" -e MEDIAVAULT_STORE=fs -e MEDIAVAULT_STORE_DIR=/store)
store2=(-v "$P-store2:/store" -e MEDIAVAULT_STORE=fs -e MEDIAVAULT_STORE_DIR=/store)
server_env=(
	-e MEDIAVAULT_DATA_DIR=/data
	-e MEDIAVAULT_LISTEN=0.0.0.0:8080
	-e MEDIAVAULT_PUBLIC_URL="https://$HOST"
	-e MEDIAVAULT_TRUSTED_PROXIES="$SUBNET"
	-e MEDIAVAULT_SMTP_ADDR="$SMTP_ADDR"
	-e "MEDIAVAULT_SMTP_FROM=MediaVault <mediavault@example.test>"
	-e MEDIAVAULT_SMTP_CA_FILE=/shared/smtp-ca.pem
	-e MEDIAVAULT_APPLE_APP_IDS="$APP"
	-e MEDIAVAULT_VIDEO_WATCH=off
	-e MEDIAVAULT_VIDEO_SCAN_INTERVAL=0
)

step "first admin (mediavault user create --admin --email) and the server"
docker run --rm --network "container:$P-backend" "${harden[@]}" "${keys[@]}" "${store[@]}" -v "$P-data:/data" -v "$P-shared:/shared:ro" \
	"${server_env[@]}" "$SERVER_IMAGE" user create --admin --email "$ADMIN" >/dev/null
docker run -d --name "$P-server" --network "container:$P-backend" "${harden[@]}" \
	"${keys[@]}" "${store[@]}" -v "$P-data:/data" -v "$P-shared:/shared:ro" "${server_env[@]}" "$SERVER_IMAGE" >/dev/null
for _ in $(seq 60); do
	docker exec "$P-server" /mediavault healthcheck >/dev/null 2>&1 && break
	[ "$(docker inspect -f '{{.State.Running}}' "$P-server")" = true ] || fail "the server exited"
	sleep 0.5
done
docker exec "$P-server" /mediavault healthcheck >/dev/null 2>&1 || fail "the server is not healthy"
grep -q '"passkeys enabled".*"rp_id":"mediavault.test"' <<<"$(logs "$P-server")" || fail "the server did not enable passkeys for $HOST"

step "TLS proxy as $HOST and $OTHER"
docker run -d --name "$P-proxy" --network "$NET" --network-alias "$HOST" --network-alias "$OTHER" \
	--user 65532:65532 --sysctl net.ipv4.ip_unprivileged_port_start=0 -v "$P-shared:/shared:ro" \
	"$TOOLS" passkey-tools proxy -listen :443 -dir /shared -backend http://backend:8080 >/dev/null

client() { # name server
	docker create --name "$P-$1" --network "$NET" --user 65532:65532 \
		-e HOME=/tmp -e XDG_CONFIG_HOME=/tmp/cfg -e SSL_CERT_FILE=/shared/ca.pem -e MEDIAVAULT_CTL_SERVER="$2" \
		-v "$P-shared:/shared" "$TOOLS" sleep infinity >/dev/null
	docker create --name "$P-ctl" "$SERVER_IMAGE" >/dev/null
	docker cp "$P-ctl:/mediavaultctl" - | docker cp - "$P-$1:/usr/local/bin/"
	docker rm "$P-ctl" >/dev/null
	docker start "$P-$1" >/dev/null
}
client client "https://$HOST"
client client2 "https://$OTHER"
ctl() { docker exec "$P-client" mediavaultctl "$@"; }
ctl2() { docker exec "$P-client2" mediavaultctl "$@"; }
jget() { docker exec -i "$P-client" passkey-tools jsonget -path "$1"; }
for _ in $(seq 60); do
	docker exec "$P-client" curl -fsS -o /dev/null --cacert /shared/ca.pem "https://$HOST/api/v1/healthz" 2>/dev/null && break
	sleep 0.5
done

# expect_fail EXIT PATTERN CMD...: the command must exit with EXIT and say PATTERN.
expect_fail() {
	local want=$1 pat=$2 out rc=0
	shift 2
	out=$("$@" 2>&1) || rc=$?
	[ "$rc" = "$want" ] || fail "$* exited $rc, want $want: $out"
	grep -q -- "$pat" <<<"$out" || fail "$*: no \"$pat\" in: $out"
	echo "refused as expected (exit $rc): $(grep -o -- "$pat" <<<"$out" | head -1)"
}

# login_email CONTAINER: the admin signs in with the code the relay got.
login_email() {
	docker exec "$1" sh -c "rm -f '/shared/codes/$ADMIN'; passkey-tools waitcode -file '/shared/codes/$ADMIN' | mediavaultctl login --email '$ADMIN' --device-name '$1'"
}

step "server info, sign-in options and apple-app-site-association"
[ "$(ctl --json server info | jget sign_in.passkey)" = true ] || fail "server info does not report passkeys on"
[ "$(ctl --json server info | jget sign_in.email)" = true ] || fail "server info does not report email on"
RP=$(docker exec "$P-client" curl -fsS --cacert /shared/ca.pem -X POST "https://$HOST/core/v1/auth/passkey/start" | jget options.rp_id)
[ "$RP" = "$HOST" ] || fail "sign-in options name rp id $RP"
echo "passkeys on, rp id $RP"
APPS=$(docker exec "$P-client" curl -fsS --cacert /shared/ca.pem "https://$HOST/.well-known/apple-app-site-association" | jget webcredentials.apps)
[ "$APPS" = "[\"$APP\"]" ] || fail "apple-app-site-association lists $APPS"
echo "apple-app-site-association: $APPS"

step "first admin signs in by email code"
out=$(login_email "$P-client" 2>&1) || fail "login --email: $out"
grep -q "Signed in to https://$HOST as .*(admin)" <<<"$out" || fail "login --email: $out"
echo "$out" | grep 'Signed in'

step "passkey register and list"
ctl passkey register --name "client one" >/dev/null
ID=$(ctl passkey list | awk 'NR==2 {print $1}')
[ -n "$ID" ] || fail "passkey list is empty"
[ "$(ctl passkey list | awk 'NR>1' | wc -l | tr -d ' ')" = 1 ] || fail "passkey list: want one passkey"
grep -q "client one" <<<"$(ctl passkey list)" || fail "passkey list lacks the name"
ctl passkey list

step "sign out, sign in with the passkey"
ctl logout >/dev/null
expect_fail 3 "not signed in" ctl whoami
out=$(ctl login --passkey --device-name "client one again" 2>&1) || fail "login --passkey: $out"
echo "$out" | grep 'Signed in'
[ "$(ctl --json whoami | jget email)" = "$ADMIN" ] || fail "whoami after login --passkey"
ctl admin status >/dev/null || fail "an admin call after login --passkey"
echo "whoami and admin status work"

step "the other origin ($OTHER) is refused"
out=$(login_email "$P-client2" 2>&1) || fail "login --email at $OTHER: $out"
expect_fail 1 passkey_failed ctl2 passkey register
docker exec "$P-client" cat /tmp/cfg/mediavaultctl/default.passkey.json |
	docker exec -i "$P-client2" sh -c 'umask 077; cat > /tmp/cfg/mediavaultctl/default.passkey.json'
docker exec "$P-client2" passkey-tools reorigin -file /tmp/cfg/mediavaultctl/default.passkey.json -server "https://$OTHER" -origin "https://$OTHER"
expect_fail 3 passkey_failed ctl2 login --passkey

step "passkey remove, then login --passkey fails"
ctl passkey remove "$ID" >/dev/null
[ "$(ctl passkey list | awk 'NR>1' | wc -l | tr -d ' ')" = 0 ] || fail "the passkey is still listed"
expect_fail 3 passkey_failed ctl login --passkey

step "a public URL with an IP address: passkeys off"
docker run -d --name "$P-ipholder" --network "$NET" --user 65532:65532 "$TOOLS" sleep infinity >/dev/null
IP=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "$P-ipholder")
ip_env=(-e MEDIAVAULT_DATA_DIR=/data -e MEDIAVAULT_LISTEN=0.0.0.0:8080 -e MEDIAVAULT_VIDEO_WATCH=off -e MEDIAVAULT_VIDEO_SCAN_INTERVAL=0)
rc=0
out=$(docker run --rm --network "container:$P-ipholder" "${harden[@]}" "${keys[@]}" "${store2[@]}" -v "$P-data2:/data" "${ip_env[@]}" \
	-e MEDIAVAULT_PUBLIC_URL="http://$IP:8080" "$SERVER_IMAGE" 2>&1) || rc=$?
[ "$rc" != 0 ] && grep -q MEDIAVAULT_PUBLIC_URL <<<"$out" || fail "plain http to $IP was accepted (exit $rc)"
echo "MEDIAVAULT_PUBLIC_URL=http://$IP:8080 refused at start-up (exit $rc)"
docker run -d --name "$P-ipserver" --network "container:$P-ipholder" "${harden[@]}" "${keys[@]}" "${store2[@]}" -v "$P-data2:/data" "${ip_env[@]}" \
	-e MEDIAVAULT_PUBLIC_URL="https://$IP" "$SERVER_IMAGE" >/dev/null
for _ in $(seq 60); do
	docker exec "$P-ipserver" /mediavault healthcheck >/dev/null 2>&1 && break
	sleep 0.5
done
[ "$(ctl --server "http://$IP:8080" --json server info | jget sign_in.passkey)" = false ] || fail "https://$IP reports passkeys on"
grep -q '"passkeys are off".*IP address' <<<"$(logs "$P-ipserver")" || fail "no log line saying why passkeys are off"
echo "MEDIAVAULT_PUBLIC_URL=https://$IP: passkeys off (the host is an IP address)"

# Nothing above printed a code or a token; make sure the logs did not
# either. The codes the relay received are in /shared/seen-codes, which only
# the containers read.
step "logs hold no codes or tokens"
docker exec "$P-client" test -s /shared/seen-codes || fail "the relay recorded no codes"
for c in server proxy backend ipserver; do
	l=$(logs "$P-$c")
	if grep -Eq 'access_token|refresh_token|Bearer ' <<<"$l"; then
		fail "$c log holds a token"
	fi
	if docker exec -i "$P-client" grep -qFf /shared/seen-codes <<<"$l"; then
		fail "$c log holds an email code"
	fi
done
echo "no token or code in the server, proxy, relay or IP-server logs"

echo
echo PASS
