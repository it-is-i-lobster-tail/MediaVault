#!/bin/bash
# Test-only handoff. Stop and verify the old primary before promotion.
set -euo pipefail
d=${NEPTONE_TEST_PG_DIR:?missing test directory}
[[ ${NEPTONE_TEST_PROMOTION:-} == 1 && $d == /tmp/tmp.* && -f "$d/replica/standby.signal" ]]
cd "$d"
pg_ctl -D db -m immediate -w stop
if pg_ctl -D db status >/dev/null || pg_isready -q -h 127.0.0.1 -p 5432; then
  echo 'Former primary has not stopped' >&2
  exit 1
fi
pg_ctl -D replica -w promote
[[ $(psql -XAtq -v ON_ERROR_STOP=1 -h "$d" -p 5433 -U postgres -d postgres -c 'SELECT pg_is_in_recovery()') == f ]]
touch promoted
