#!/usr/bin/env bash
# Prints what each failed scenario wrote around its failures, from the
# go test -json log: the summary keeps one line per failure, and a long
# message (a docker error, say) only survives here.
# Usage: audio/e2e/failed-output.sh [go-test.json]
set -euo pipefail
log=${1:-audio/e2e/artifacts/go-test.json}
[[ -f $log ]] || exit 0
jq -r 'select(.Action == "output" and .Test != null) | "\(.Test)\t\(.Output | rtrimstr("\n"))"' "$log" |
  grep -A10 -E $'\t +[a-z0-9_]+_test\\.go:[0-9]+: ' | head -300
