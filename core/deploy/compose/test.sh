#!/usr/bin/env bash
# Starts the Compose stack twice (SQLite, then a PostgreSQL 18 the test
# runs beside it, as an outside database) from the images named below and checks it through the front door. Needs Docker with
# Compose. The media worker is left out: its image takes a long ffmpeg
# build, and the video workflow's image smoke test covers it.
#
#   core/deploy/compose/test.sh [mediavault-image] [frontdoor-image]
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
export MEDIAVAULT_IMAGE=${1:-mediavault:dev}
export MEDIAVAULT_FRONTDOOR_IMAGE=${2:-mediavault-frontdoor:dev}
work=$(mktemp -d)
mkdir -p "$work/media" "$work/tls" "$work/backups" "$work/secrets" "$work/fast"
chmod 0755 "$work" "$work/media"
export MEDIAVAULT_PUBLIC_URL=https://mediavault.test:8443
export MEDIAVAULT_MEDIA_DIR=$work/media MEDIAVAULT_TLS_DIR=$work/tls
export MEDIAVAULT_BACKUP_DIR=$work/backups MEDIAVAULT_SECRETS_DIR=$work/secrets
export MEDIAVAULT_BIND=127.0.0.1 MEDIAVAULT_PORT=${MEDIAVAULT_TEST_PORT:-18443}
pgimage=${MEDIAVAULT_TEST_POSTGRES_IMAGE:-postgres:18}
export COMPOSE_PROJECT_NAME=mvtest-$$

fail=0
pass() { printf 'ok   %s\n' "$1"; }
bad() { printf 'FAIL %s\n' "$1"; fail=1; }
dc() { docker compose --project-directory "$here" "$@"; }
cleanup() {
	dc down -v --remove-orphans >/dev/null 2>&1 || true
	docker rm -f "$COMPOSE_PROJECT_NAME-pg" >/dev/null 2>&1 || true
	# The set-up container gave these to other users.
	docker run --rm --user 0 --network none -v "$work:/w" --entrypoint sh "$MEDIAVAULT_FRONTDOOR_IMAGE" -c 'rm -rf /w/*' >/dev/null 2>&1 || true
	rm -rf "$work"
}
trap cleanup EXIT

# One request through the front door with the image's OpenSSL 3.5, from a
# container on the edge network; prints the handshake summary and the reply.
get() {
	printf 'GET %s HTTP/1.1\r\nHost: mediavault.test:8443\r\nConnection: close\r\n\r\n' "$1" |
		docker run --rm -i --network "${COMPOSE_PROJECT_NAME}_edge" -v "$work/tls/cert.pem:/cert.pem:ro" \
			--entrypoint openssl "$MEDIAVAULT_FRONTDOOR_IMAGE" \
			s_client -connect frontdoor:8443 -servername mediavault.test -verify_hostname mediavault.test \
			-CAfile /cert.pem -verify_return_error -ign_eof -brief 2>&1 || true
}

round() {
	local name=$1
	shift
	export COMPOSE_FILE=$1
	dc up -d --wait setup server frontdoor >"$work/up.log" 2>&1 || { tail -5 "$work/up.log"; dc logs 2>&1 | tail -40; bad "$name: stack did not start"; return; }
	pass "$name: stack is up"

	out=$(get /api/v1/healthz)
	grep -q 'Verification: OK' <<<"$out" && pass "$name: the generated certificate verifies for the public host" || bad "$name: certificate: $out"
	grep -q 'Negotiated TLS1.3 group: X25519MLKEM768' <<<"$out" && grep -q 'Ciphersuite: TLS_AES_256_GCM_SHA384' <<<"$out" &&
		pass "$name: strict TLS profile" || bad "$name: TLS: $out"
	grep -q '{"status":"ok"}' <<<"$out" && pass "$name: API answers through the front door" || bad "$name: healthz: $out"
	out=$(get /admin)
	grep -q '<title>MediaVault admin</title>' <<<"$out" && pass "$name: admin console served" || bad "$name: /admin: $(tail -5 <<<"$out")"
	grep -qi "content-security-policy: default-src 'none'" <<<"$out" && pass "$name: strict content security policy" || bad "$name: CSP missing"
	out=$(get /core/v1/me)
	grep -q '"code":"unauthenticated"' <<<"$out" && pass "$name: sign-in API refuses an anonymous caller" || bad "$name: /core/v1/me: $(tail -3 <<<"$out")"

	id=$(dc run --rm -T server user create --admin --email admin@mediavault.test 2>/dev/null | tail -1)
	dc run --rm -T server user list 2>/dev/null | grep -q "^$id .*admin@mediavault.test .*true" &&
		pass "$name: admin created from the command line" || bad "$name: user create/list: $id"
	out=$(dc run --rm -T backup 2>&1 || true)
	grep -q 'integrity ok' <<<"$out" && pass "$name: backup written and verified" || bad "$name: backup: $out"

	if [ "$name" = postgres ]; then
		[ "$(docker exec "$COMPOSE_PROJECT_NAME-pg" psql -U postgres -Atc "select count(*) from users where email = 'admin@mediavault.test'")" = 1 ] &&
			pass "postgres: the account is in the outside database" || bad "postgres: account not found in the database"
	fi
	# Nothing but the front door is published.
	published=$(docker ps --filter "label=com.docker.compose.project=$COMPOSE_PROJECT_NAME" --format '{{.Label "com.docker.compose.service"}} {{.Ports}}' | grep -- '->' | cut -d' ' -f1 | sort -u | tr '\n' ' ')
	[ "$published" = "frontdoor " ] && pass "$name: only the front door has a published port" || bad "$name: published: $published"
	dc down -v >/dev/null 2>&1
}

round sqlite "$here/compose.yaml"

# Data on a folder named in the environment instead of the Docker volume.
export MEDIAVAULT_DATA_DIR=$work/fast
round sqlite-data-folder "$here/compose.yaml"
# The folder is private to the service user now, so look as root.
docker run --rm --user 0 --network none -v "$work/fast:/d:ro" --entrypoint test "$MEDIAVAULT_FRONTDOOR_IMAGE" -s /d/mediavault.db && pass "sqlite-data-folder: the database is in the named folder" || bad "sqlite-data-folder: no database in the named folder"
unset MEDIAVAULT_DATA_DIR

# An outside database: a throwaway PostgreSQL published on this machine's
# own address, which the server reaches the way it would any database on
# the network.
hostip=$(hostname -I | cut -d' ' -f1)
docker run -d --name "$COMPOSE_PROJECT_NAME-pg" -e POSTGRES_PASSWORD=test -p "$hostip::5432" "$pgimage" >/dev/null
pgport=$(docker port "$COMPOSE_PROJECT_NAME-pg" 5432/tcp | sed -n '1s/.*://p')
for _ in $(seq 1 60); do
	docker exec "$COMPOSE_PROJECT_NAME-pg" pg_isready -q -h "$hostip" -p "$pgport" -U postgres && break
	sleep 0.5
done
printf 'postgres://postgres:test@%s:%s/postgres?sslmode=disable\n' "$hostip" "$pgport" > "$work/secrets/postgres-url"
chmod 0644 "$work/secrets/postgres-url"
round postgres "$here/compose.yaml:$here/postgres.yaml"
exit $fail
