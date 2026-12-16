#!/bin/bash
# Disposable local replication drill. The cluster and both data directories
# are private to the integration container and disappear with its tmpfs.
set -euo pipefail
d=${NEPTONE_TEST_PG_DIR:?requires the isolated integration cluster}
[[ $d == /tmp/tmp.* && -f "$d/db/PG_VERSION" && -f "$d/replicator.key" ]]
cd "$d"
admin() { psql -XAtq -v ON_ERROR_STOP=1 -h "$d" -p 5432 -U postgres -d postgres "$@"; }
admin -c 'CREATE ROLE replicator LOGIN REPLICATION' -c "ALTER ROLE reviewer SET synchronous_commit='remote_apply'"
createdb -h "$d" -U postgres -O reviewer promotion1
# The hostname is verified even with a fixed loopback address. Both ends
# load the strict signature and key exchange policy inherited from run.sh.
conn="host=localhost hostaddr=127.0.0.1 port=5432 user=replicator application_name=neptone_replica"
conn+=" sslrootcert=$d/ca.crt sslcert=$d/replicator.crt sslkey=$d/replicator.key"
conn+=" sslmode=verify-full sslcertmode=require ssl_min_protocol_version=TLSv1.3 ssl_max_protocol_version=TLSv1.3"
conn+=" gssencmode=disable require_auth=none connect_timeout=5"
pg_basebackup -d "$conn" -D replica -X stream -c fast --no-password
pg_verifybackup replica
touch replica/standby.signal
cat >>replica/postgresql.conf <<END
port = 5433
primary_conninfo = '$conn'
END
pg_ctl -D replica -l replica.log -w start
trap 'pg_ctl -D "$d/replica" -m immediate -w stop >/dev/null' EXIT
admin -c "ALTER SYSTEM SET synchronous_standby_names='FIRST 1 (neptone_replica)'"
pg_ctl -D db reload
for _ in {1..100}; do
  active=$(admin -c "SELECT count(*) FROM pg_stat_replication r JOIN pg_stat_ssl s USING(pid)
    WHERE r.usename='replicator' AND r.application_name='neptone_replica'
    AND r.state='streaming' AND r.sync_state='sync' AND s.ssl
    AND s.version='TLSv1.3' AND s.client_dn='/CN=replicator'")
  if [[ $active == 1 ]]; then break; fi
  sleep .1
done
[[ $active == 1 ]] || { echo 'No authenticated synchronous standby' >&2; exit 1; }
echo 'Verified physical backup and synchronous TLS 1.3 streaming with the replication identity'
cd /src/audio/cmd/neptone-api
NEPTONE_TEST_PROMOTION=1 /api.test -test.run '^TestPostgresPromotion$' -test.v -test.timeout 120s
[[ -f "$d/promoted" ]] || { echo 'Promotion was not exercised' >&2; exit 1; }
