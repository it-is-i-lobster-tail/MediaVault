#!/bin/bash
# Disposable cluster on a private tmpfs, reachable only within this container.
set -euo pipefail
umask 077
cd /tmp
d=$(mktemp -d)
cd "$d"
postgres --version
openssl version
openssl req -new -x509 -newkey ML-DSA-65 -nodes -keyout ca.key -out ca.crt -days 1 -subj /CN=review-ca -addext 'basicConstraints=critical,CA:TRUE' -addext 'keyUsage=critical,keyCertSign,cRLSign'
names=(localhost reviewer)
if [[ ${1:-} == app ]]; then names+=(replicator); fi
for name in "${names[@]}"; do
  purpose=clientAuth
  if [ "$name" = localhost ]; then purpose=serverAuth; fi
  openssl req -new -newkey ML-DSA-65 -nodes -keyout "$name.key" -out "$name.csr" -subj "/CN=$name"
  printf 'extendedKeyUsage=%s\nkeyUsage=critical,digitalSignature\nbasicConstraints=critical,CA:FALSE\n' "$purpose" >ext.cnf
  if [ "$name" = localhost ]; then echo subjectAltName=DNS:localhost,DNS:pgfixture >>ext.cnf; fi
  openssl x509 -req -in "$name.csr" -CA ca.crt -CAkey ca.key -CAcreateserial -days 1 -extfile ext.cnf -out "$name.crt"
  openssl x509 -in "$name.crt" -text -noout | grep -E 'Public Key Algorithm|Signature Algorithm' |head -2
done
initdb -D db --encoding=UTF8 --no-locale --auth-host=reject --auth-local=peer >/dev/null
cat > db/pg_hba.conf <<END
local all postgres peer
hostssl all reviewer 127.0.0.1/32 cert
END
cat >> db/postgresql.conf <<END
unix_socket_directories = '$d'
listen_addresses = '127.0.0.1'
ssl = on
ssl_min_protocol_version = 'TLSv1.3'
ssl_max_protocol_version = 'TLSv1.3'
ssl_groups = 'X25519MLKEM768'
ssl_key_file = '$d/localhost.key'
ssl_cert_file = '$d/localhost.crt'
ssl_ca_file = '$d/ca.crt'
END
cat > strict.cnf <<'END'
openssl_conf = openssl_init
[openssl_init]
ssl_conf = ssl_sect
[ssl_sect]
system_default = tls_policy
[tls_policy]
Groups = X25519MLKEM768
SignatureAlgorithms = mldsa65
MinProtocol = TLSv1.3
MaxProtocol = TLSv1.3
END
if [[ ${1:-} == app ]]; then
  echo "hostssl replication replicator 127.0.0.1/32 cert" >>db/pg_hba.conf
fi
if [[ ${1:-} == system ]]; then
  echo "listen_addresses = '*'" >>db/postgresql.conf
  echo "hostssl neptone reviewer all cert" >>db/pg_hba.conf
fi
export OPENSSL_CONF="$d/strict.cnf"
pg_ctl -D db -l db.log -w start || { cat db.log; exit 1; }
cleanup() {
  if pg_ctl -D "$d/db" status >/dev/null; then
    pg_ctl -D "$d/db" -m fast -w stop >/dev/null
  fi
}
trap cleanup EXIT
psql -v ON_ERROR_STOP=1 -h "$d" -U postgres -c 'show ssl_groups' -c 'create role reviewer login' postgres
if [[ ${1:-} == system ]]; then
  createdb -h "$d" -U postgres -O reviewer neptone
  ln -s "$d" /tmp/fixture
  touch /tmp/fixture-ready
  trap 'exit 0' TERM INT
  while pg_ctl -D db status >/dev/null; do sleep 1; done
  exit 1
fi
if [[ ${1:-} == app ]]; then
  for n in {1..5}; do createdb -h "$d" -U postgres -O reviewer "neptone$n"; done
  for n in 1 2; do createdb -h "$d" -U postgres -O reviewer "active$n"; done
  createdb -h "$d" -U postgres -O reviewer peers
  for n in 1 2; do createdb -h "$d" -U postgres -O reviewer "transfer$n"; done
  for n in 1 2 3; do createdb -h "$d" -U postgres -O reviewer "binary$n"; done
  export NEPTONE_TEST_PG_DIR="$d"
  cd /src/audio/contracttest
  /core.test -test.run '^(TestTransfer|TestClusterIsolation)' -test.v
  /contract.test -test.run '^(TestContract|TestRouteCoverage|TestPostgres.*)$' -test.v
  NEPTONE_TEST_ACTIVE_ACTIVE=1 /contract.test -test.run '^TestContract$' -test.v
  cd /src/audio/cmd/neptone-api
  /api.test -test.run '^TestPostgresBinary(Takeover|ActiveActive)$' -test.v
  bash /replication.sh
  exit 0
fi
export PGSSLMODE=verify-full PGSSLCERT="$d/reviewer.crt" PGSSLKEY="$d/reviewer.key" PGSSLROOTCERT="$d/ca.crt" PGGSSENCMODE=disable PGHOST=localhost PGHOSTADDR=127.0.0.1 PGUSER=reviewer PGDATABASE=postgres
/probe
reject() {
  local reason="$1"
  shift
  if env "$@" /probe >negative.log 2>&1 || ! grep -q '^connect:' negative.log; then
    echo "Expected connection refusal for $reason" >&2
    cat negative.log >&2
    exit 1
  fi
  echo "Rejected $reason"
}
reject "wrong server name" PGHOST=other.invalid
reject "missing client certificate" PGSSLCERT="$d/missing.crt"
sed 's/X25519MLKEM768/X25519/' strict.cnf >classical.cnf
reject "classical-only group" OPENSSL_CONF="$d/classical.cnf"
sed 's/mldsa65/ed25519/' strict.cnf >classical-signatures.cnf
reject "classical-only signature" OPENSSL_CONF="$d/classical-signatures.cnf"
/probe
