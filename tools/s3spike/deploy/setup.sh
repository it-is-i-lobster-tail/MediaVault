#!/usr/bin/env bash
# Sets up the MV-19 spike: Garage v2.6.0 (one node) behind the front door.
#   MV19_DIR   where config, data and keys go (default /srv/mv19)
#   MV19_HOST  the S3 host name in the certificate (default s3.test-machine.local)
#   MV19_BLOCK Garage block_size (default 1M; try 10M for large files)
# Writes $MV19_DIR/certs/ca.pem (give it to s3spike -ca) and
# $MV19_DIR/keys.env (0600). Re-running keeps data and keys.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
export MV19_DIR=${MV19_DIR:-/srv/mv19}
host=${MV19_HOST:-s3.test-machine.local}
block=${MV19_BLOCK:-1M}
mkdir -p "$MV19_DIR"/{certs,garage/meta,garage/data}
chmod 0700 "$MV19_DIR"

if [ ! -s "$MV19_DIR/certs/bundle.pem" ]; then
	image=$(sed -n 's/^FROM //p' "$here/../../../core/frontdoor/Dockerfile")
	docker run --rm --user "$(id -u):$(id -g)" -v "$MV19_DIR/certs:/w" --entrypoint sh "$image" -c "
		set -e; cd /w
		openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:P-256 -sha384 -nodes \
			-keyout key.pem -out ca.pem -days 30 -subj /CN=$host \
			-addext subjectAltName=DNS:$host 2>/dev/null
		cat ca.pem key.pem > bundle.pem"
	# HAProxy runs as uid 99 in its image.
	chmod 0644 "$MV19_DIR/certs/bundle.pem" "$MV19_DIR/certs/ca.pem"
	rm -f "$MV19_DIR/certs/key.pem"
fi

if [ ! -s "$MV19_DIR/garage.toml" ]; then
	cat > "$MV19_DIR/garage.toml" <<TOML
metadata_dir = "/var/lib/garage/meta"
data_dir = "/var/lib/garage/data"
db_engine = "lmdb"
replication_factor = 1
block_size = "$block"
rpc_bind_addr = "0.0.0.0:3901"
rpc_public_addr = "127.0.0.1:3901"
rpc_secret = "$(openssl rand -hex 32)"

[s3_api]
s3_region = "garage"
api_bind_addr = "0.0.0.0:3900"

[admin]
api_bind_addr = "127.0.0.1:3903"
TOML
	chmod 0644 "$MV19_DIR/garage.toml"
else
	sed -i "s/^block_size = .*/block_size = \"$block\"/" "$MV19_DIR/garage.toml"
fi

cd "$here"
docker compose up -d --build
docker compose restart garage >/dev/null
g() { docker compose exec -T garage /garage "$@"; }
for _ in $(seq 30); do g status >/dev/null 2>&1 && break; sleep 1; done
if ! g layout show 2>/dev/null | grep -q "Current cluster layout version: [1-9]"; then
	id=$(g node id -q | cut -d@ -f1)
	g layout assign -z dc1 -c 100G "$id" >/dev/null
	g layout apply --version 1 >/dev/null
fi
g bucket info inbox >/dev/null 2>&1 || g bucket create inbox >/dev/null
if [ ! -s "$MV19_DIR/keys.env" ]; then
	out=$(g key create mv19)
	umask 077
	{
		echo "S3_ACCESS_KEY=$(sed -n 's/^Key ID: *//p' <<<"$out" | tr -d ' ')"
		echo "S3_SECRET_KEY=$(sed -n 's/^Secret key: *//p' <<<"$out" | tr -d ' ')"
	} > "$MV19_DIR/keys.env"
	g bucket allow --read --write --owner inbox --key mv19 >/dev/null
fi
if [ -n "${MV19_SEAWEED:-}" ]; then
	mkdir -p "$MV19_DIR/seaweedfs/data"
	. "$MV19_DIR/keys.env"
	printf '{"identities":[{"name":"mv19","credentials":[{"accessKey":"%s","secretKey":"%s"}],"actions":["Admin","Read","Write","List","Tagging"]}]}\n' \
		"$S3_ACCESS_KEY" "$S3_SECRET_KEY" > "$MV19_DIR/seaweedfs/s3.json"
	chmod 0644 "$MV19_DIR/seaweedfs/s3.json"
	docker compose --profile seaweed up -d seaweedfs
	for _ in $(seq 60); do
		echo "s3.bucket.create -name inbox" | docker compose exec -T seaweedfs weed shell 2>/dev/null | grep -qiE "created|exist" && break
		docker compose exec -T seaweedfs sh -c 'echo "s3.bucket.list" | weed shell' 2>/dev/null | grep -q inbox && break
		sleep 2
	done
	# HAProxy resolves backends at start only.
	docker compose restart frontdoor >/dev/null
	echo "seaweedfs: https://$host:8444 (same keys)"
fi
echo "ready: https://$host:8443  ca=$MV19_DIR/certs/ca.pem  keys=$MV19_DIR/keys.env  block_size=$block"
