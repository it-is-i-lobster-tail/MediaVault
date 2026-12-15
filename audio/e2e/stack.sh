#!/usr/bin/env bash
# System-test driver (make e2e, e2e-up, e2e-run, e2e-down). One compose stack,
# project $NEPTONE_COMPOSE_PROJECT (default neptone-systest), loopback ports
# 48543-48545, images tagged $NEPTONE_IMAGE_TAG (default systest).
#
#   audio/e2e/stack.sh up        fresh stack: copy fixtures into audio/e2e/.work, build the
#                          linux test tools, dev-stack.sh up with the e2e
#                          overlay, start feedhost and the probes
#   audio/e2e/stack.sh run [SCENARIO]
#                          go test -tags neptone_system ./audio/e2e (SCENARIO: comma
#                          list of numbers, e.g. 02,08); JUnit + markdown report
#   audio/e2e/stack.sh collect   logs and state of the stack into the artifacts
#   audio/e2e/stack.sh down      remove this project's containers and volumes and
#                          audio/e2e/.work (nothing else is touched)
#   audio/e2e/stack.sh all       down (stale), up, run, collect, down; exit status
#                          of the run. E2E_KEEP=1 leaves the stack up.
#
#   FIXTURE_SET=synthetic|real  (real: E2E_FIXTURE_CACHE/real, default
#                          audio/fixtures/cache/real) E2E_FULL=1 long variants
#                          E2E_SOAK=10m soak length  E2E_PARALLEL=8
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
cd "$root"

export NEPTONE_IMAGE_TAG=${NEPTONE_IMAGE_TAG:-systest}
export NEPTONE_COMPOSE_PROJECT=${NEPTONE_COMPOSE_PROJECT:-neptone-systest}
export NEPTONE_API_PORT=${NEPTONE_API_PORT:-48543}
export NEPTONE_ENROLL_PORT=${NEPTONE_ENROLL_PORT:-48544}
export NEPTONE_CONSOLE_PORT=${NEPTONE_CONSOLE_PORT:-48545}
export NEPTONE_SERVER_NAME=${NEPTONE_SERVER_NAME:-localhost}
# The full set (E2E_FULL=1) runs on the real corpus unless FIXTURE_SET says otherwise.
if [[ -z ${FIXTURE_SET:-} ]]; then
  if [[ ${E2E_FULL:-0} == 1 ]]; then FIXTURE_SET=real; else FIXTURE_SET=synthetic; fi
fi
export FIXTURE_SET

work=${E2E_WORK:-$here/.work}
export E2E_ROOT=$root E2E_WORK=$work
export NEPTONE_DEV_OUT=$work/stack
export NEPTONE_MEDIA_ROOT=$work/media
export NEPTONE_PODCAST_BUNDLES=$work/bundles
export E2E_LAB=$work/lab E2E_FEEDS=$work/feeds E2E_COLLECTOR=$work/collector E2E_CONFIG=$here/config
export E2E_ARTIFACTS=${E2E_ARTIFACTS:-$here/artifacts}
export NEPTONE_COMPOSE_EXTRA=e2e.compose.yaml
overlays=(-f audio/deploy/compose/e2e.compose.yaml)
if [[ ${E2E_POSTGRES:-0} == 1 ]]; then
  export NEPTONE_COMPOSE_EXTRA="e2e.compose.yaml e2e-postgresql.compose.yaml"
  overlays+=(-f audio/deploy/compose/e2e-postgresql.compose.yaml)
fi
export NEPTONE_CONFIG_OVERLAY=$here/config/overlay.json
export NEPTONE_UP_CHECKS=0
export HOST_UID HOST_GID
HOST_UID=$(id -u)
HOST_GID=$(id -g)
cache=${E2E_FIXTURE_CACHE:-$root/audio/fixtures/cache}

log() { printf '\n==> e2e: %s\n' "$*"; }
compose() { docker compose --project-name "$NEPTONE_COMPOSE_PROJECT" -f audio/deploy/compose/compose.yaml "${overlays[@]}" "$@"; }

clone() { # src dst: copy-on-write where the filesystem allows it
  if cp -Rc "$1" "$2" 2>/dev/null; then return; fi
  cp -R --reflink=auto "$1" "$2" 2>/dev/null || cp -R "$1" "$2"
}

prepare_work() {
  local src=$cache/$FIXTURE_SET
  # The lab libraries are seeded from the synthetic set whatever FIXTURE_SET is.
  if [[ ! -f $root/audio/fixtures/cache/synthetic/libraries/music-main/.neptone-library ]]; then
    log "generating the synthetic fixture set"
    make --no-print-directory fixtures-synthetic
  fi
  [[ $FIXTURE_SET != synthetic || -f $src/libraries/music-main/.neptone-library ]] || src=$root/audio/fixtures/cache/synthetic
  if [[ ! -d $src/libraries/music-main ]]; then
    echo "e2e: no $FIXTURE_SET corpus at $src (set E2E_FIXTURE_CACHE to an audio/fixtures/cache directory, or run make fixtures)" >&2
    exit 1
  fi
  log "work tree $work (fixtures: $src)"
  rm -rf "$work"
  mkdir -p "$work" "$E2E_FEEDS/files" "$E2E_COLLECTOR/creds" "$E2E_ARTIFACTS"
  clone "$src/libraries" "$NEPTONE_MEDIA_ROOT"
  # Podcasts run in online mode here (the API refuses to mix online and
  # offline sources): feedhost publishes the fixture episodes and the tests
  # drive the collector, so the offline bundle directory stays empty. The
  # fixture bundles are kept as feed material.
  mkdir -p "$NEPTONE_PODCAST_BUNDLES"
  # Feed material: always the synthetic bundles (stable names the seed uses).
  clone "$root/audio/fixtures/cache/synthetic/podcasts/bundles" "$work/podcast-fixtures"
  chmod -R u+w "$NEPTONE_MEDIA_ROOT" "$work/podcast-fixtures"
  # Lab libraries: lab-music starts with a copy of the format-matrix album;
  # lab-hostile with one valid book and one valid track.
  local lab=$E2E_LAB synth=$root/audio/fixtures/cache/synthetic/libraries
  [[ -d $synth ]] || synth=$src/libraries
  mkdir -p "$lab/lab-music/music/Lab Artist/Lab Album" "$lab/lab-hostile/books/Lab Author/Lab Book" "$lab/lab-hostile/music/Lab Artist/Lab Single"
  echo lab-music >"$lab/lab-music/music/.neptone-library"
  echo lab-hostile >"$lab/lab-hostile/books/.neptone-library"
  echo lab-hostile >"$lab/lab-hostile/music/.neptone-library"
  cp "$synth/music-main/Synthetic Artist/Format Matrix/"*.flac "$synth/music-main/Synthetic Artist/Format Matrix/"*.mp3 \
    "$synth/music-main/Synthetic Artist/Format Matrix/"*.m4a "$lab/lab-music/music/Lab Artist/Lab Album/"
  cp "$synth/music-main/Synthetic Artist/Duet/01 Duet.mp3" "$synth/music-main/Synthetic Artist/Gapless/"*.mp3 "$lab/lab-music/music/Lab Artist/Lab Album/" 2>/dev/null || true
  cp "$synth/books-main/Synthetic Author/Two Part Book/01.mp3" "$lab/lab-hostile/books/Lab Author/Lab Book/01.mp3"
  cp "$synth/mixed-music/Synthetic Artist/Mixed Single/01 Mixed Single.mp3" "$lab/lab-hostile/music/Lab Artist/Lab Single/01 Lab Single.mp3"
  # lab-dl (S09): two tracks whose source S09 replaces to make downloads stale.
  mkdir -p "$lab/lab-music/dl/DL Artist/DL Album"
  echo lab-dl >"$lab/lab-music/dl/.neptone-library"
  cp "$synth/music-main/Synthetic Artist/Format Matrix/01 Tone FLAC.flac" "$synth/music-main/Synthetic Artist/Format Matrix/02 Tone MP3.mp3" "$lab/lab-music/dl/DL Artist/DL Album/"
  # lab-long (S17, S22, S24): long tones so encodes and streams take time.
  mkdir -p "$lab/lab-music/long/Long Artist/Long Album"
  echo lab-long >"$lab/lab-music/long/.neptone-library"
  find "$lab" -type d -exec chmod 0755 {} +
  find "$lab" -type f -exec chmod 0644 {} +
}

# Long synthetic tones (generated, so no media is committed or downloaded).
make_long_tones() {
  local d="Long Artist/Long Album" i
  for i in 1 2 3; do
    docker run --rm --network none --user "$HOST_UID:$HOST_GID" -v "$E2E_LAB:/lab" "neptone-toolbox:$NEPTONE_IMAGE_TAG" \
      ffmpeg -nostdin -v error -y -f lavfi -i "sine=frequency=$((300 + 110 * i)):duration=${E2E_LONG_SECONDS:-480}:sample_rate=44100" \
      -ac 2 -c:a flac -metadata artist="Long Artist" -metadata album_artist="Long Artist" -metadata album="Long Album" \
      -metadata title="Long Tone $i" -metadata track="$i" "/lab/lab-music/long/$d/0$i Long Tone $i.flac"
  done
  # One large uncompressed track (S22, S24): big enough that an unread
  # stream stays open instead of draining into socket and proxy buffers.
  docker run --rm --network none --user "$HOST_UID:$HOST_GID" -v "$E2E_LAB:/lab" "neptone-toolbox:$NEPTONE_IMAGE_TAG" \
    ffmpeg -nostdin -v error -y -f lavfi -i "sine=frequency=880:duration=${E2E_LONG_SECONDS:-480}:sample_rate=44100" \
    -ac 2 -c:a pcm_s16le -metadata artist="Long Artist" -metadata album_artist="Long Artist" -metadata album="Long Album" \
    -metadata title="Long Tone 4" -metadata track=4 "/lab/lab-music/long/$d/04 Long Tone 4.wav"
  chmod 0644 "$E2E_LAB/lab-music/long/$d/"*
}

build_tools() {
  local arch
  case "$(docker info --format '{{.Architecture}}')" in
    aarch64|arm64) arch=arm64 ;;
    x86_64|amd64) arch=amd64 ;;
    *) echo "e2e: unsupported docker architecture" >&2; exit 1 ;;
  esac
  log "build linux/$arch test tools (feedhost, systool)"
  mkdir -p "$NEPTONE_DEV_OUT/bin"
  local t
  for t in feedhost systool; do
    GOOS=linux GOARCH=$arch CGO_ENABLED=0 GOFLAGS=-buildvcs=false go build -tags neptone_system -o "$NEPTONE_DEV_OUT/bin/$t" "./audio/e2e/cmd/$t"
  done
  GOFLAGS=-buildvcs=false go run -tags neptone_system ./audio/e2e/cmd/systool feed-pki -feeds "$E2E_FEEDS" -collector "$E2E_COLLECTOR"
  printf '{"routes":{}}\n' >"$E2E_FEEDS/routes.json"
  printf '{"version":1,"origins":[],"sources":[{"id":"librivox-community","mode":"bundle"}]}\n' >"$E2E_COLLECTOR/registry.json"
}

write_env() {
  local f=$work/stack.env v
  : >"$f"
  for v in E2E_ROOT E2E_WORK E2E_ARTIFACTS E2E_LAB E2E_FEEDS E2E_COLLECTOR E2E_CONFIG NEPTONE_DEV_OUT NEPTONE_MEDIA_ROOT \
    NEPTONE_PODCAST_BUNDLES NEPTONE_COMPOSE_PROJECT NEPTONE_IMAGE_TAG NEPTONE_API_PORT NEPTONE_ENROLL_PORT NEPTONE_CONSOLE_PORT \
    NEPTONE_SERVER_NAME NEPTONE_COMPOSE_EXTRA FIXTURE_SET HOST_UID HOST_GID; do
    printf '%s=%s\n' "$v" "${!v}" >>"$f"
  done
  printf 'E2E_FULL=%s\n' "${E2E_FULL:-0}" >>"$f"
  [[ -z ${E2E_SOAK:-} ]] || printf 'E2E_SOAK=%s\n' "$E2E_SOAK" >>"$f"
}

up() {
  local t0=$SECONDS
  for img in api indexer podcast-indexer podcast-collector devtools toolbox console; do
    docker image inspect "neptone-$img:$NEPTONE_IMAGE_TAG" >/dev/null 2>&1 || {
      log "images neptone-*:$NEPTONE_IMAGE_TAG missing: building"
      GO_IMAGE=${GO_IMAGE:?set GO_IMAGE (make sets it)} audio/scripts/build-images.sh all
      break
    }
  done
  prepare_work
  make_long_tones
  build_tools
  if [[ ${E2E_POSTGRES:-0} == 1 ]]; then
    log "start isolated PostgreSQL 18 with disposable client identity"
    compose up -d --wait --wait-timeout 70 pgfixture
    # Only client credentials are shared with the API, never the CA key.
    compose exec -T pgfixture tar -C /tmp/fixture -cf - ca.crt reviewer.crt reviewer.key |
      compose run --rm -T --no-deps --user 0 --entrypoint bash pgfixture -ec '
        tar --no-same-owner -C /client -xf -
        chmod 0400 /client/*
        chown 65532:65532 /client/*
      '
    python3 -I - "$NEPTONE_CONFIG_OVERLAY" "$work/pg-config.json" <<'PYCONFIG'
import json, sys
with open(sys.argv[1]) as f:
    config = json.load(f)
for section in ("api", "init"):
    config.setdefault(section, {})["storage"] = dict(
        engine="postgresql", host="pgfixture", port=5432, database="neptone", user="reviewer",
        root_ca="/db-certs/ca.crt", certificate="/db-certs/reviewer.crt", key="/db-certs/reviewer.key")
with open(sys.argv[2], "w") as f:
    json.dump(config, f)
PYCONFIG
    export NEPTONE_CONFIG_OVERLAY=$work/pg-config.json
  fi
  write_env
  log "stack up ($NEPTONE_COMPOSE_PROJECT, api 127.0.0.1:$NEPTONE_API_PORT, enroll :$NEPTONE_ENROLL_PORT, console :$NEPTONE_CONSOLE_PORT)"
  audio/scripts/dev-stack.sh up
  compose up -d feedhost probe-a probe-b
  seed_podcasts
  log "stack ready in $((SECONDS - t0)) s"
}

# Baseline podcast show (source systest-base): feedhost publishes the two
# fixture episodes on its strict listener, the online collector fetches them
# with its collector certificate, the podcast indexer inspects the batch and
# an API restart imports it at once (instead of waiting for the 1-minute
# import tick). Scenarios that need "an episode" use this show; S04 drives
# its own source (systest-show).
seed_podcasts() {
  log "seed the baseline podcast show (strict collector -> indexer -> API import)"
  local ip fx=$work/podcast-fixtures base=$E2E_FEEDS/files/systest-base
  ip=$(docker inspect -f '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$NEPTONE_COMPOSE_PROJECT-feedhost-1")
  mkdir -p "$base"
  cp "$fx/synthetic-gen1/audio/episode-1.mp3" "$base/episode-1.mp3"
  cp "$fx/synthetic-gen2/audio/episode-2.mp3" "$base/episode-2.mp3"
  local u=https://feeds.systest.test:8443/systest-base
  cat >"$base/feed.xml" <<XML
<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:itunes="http://www.itunes.com/dtds/podcast-1.0.dtd"><channel><title>System Test Base Show</title><itunes:author>Neptone System Tests</itunes:author>
<item><guid isPermaLink="false">systest-base-1</guid><title>Base episode 1</title><description>First synthetic episode.</description><pubDate>Thu, 10 Dec 2026 12:00:00 +0000</pubDate><itunes:duration>3</itunes:duration><enclosure url="$u/episode-1.mp3" type="audio/mpeg" length="1"/></item>
<item><guid isPermaLink="false">systest-base-2</guid><title>Base episode 2</title><description>Second synthetic episode.</description><pubDate>Fri, 11 Dec 2026 12:00:00 +0000</pubDate><itunes:duration>3</itunes:duration><enclosure url="$u/episode-2.mp3" type="audio/mpeg" length="1"/></item>
</channel></rss>
XML
  cat >"$E2E_FEEDS/routes.json" <<JSON
{"routes":{
 "/systest-base/feed.xml":{"file":"systest-base/feed.xml","type":"application/rss+xml"},
 "/systest-base/episode-1.mp3":{"file":"systest-base/episode-1.mp3","type":"audio/mpeg"},
 "/systest-base/episode-2.mp3":{"file":"systest-base/episode-2.mp3","type":"audio/mpeg"}}}
JSON
  local qa
  qa=$(date -u -v-1H +%Y-%m-%dT%H:%M:%SZ 2>/dev/null || date -u -d '-1 hour' +%Y-%m-%dT%H:%M:%SZ)
  cat >"$E2E_COLLECTOR/registry.json" <<JSON
{"version":1,
 "origins":[{"id":"feedhost-base","host":"feeds.systest.test","port":8443,"ips":["$ip"],"prefixes":["/systest-base/"],
   "cert":"/config/creds/collector-cert.pem","key":"/config/creds/collector-key.pem","own_ca":"/config/creds/collector-ca.pem","peer_ca":"/config/creds/publisher-ca.pem",
   "qualified_at":"$qa","allow_private":true}],
 "sources":[{"id":"systest-base","feed":"$u/feed.xml","feed_origin":"feedhost-base","media_origins":["feedhost-base"]}]}
JSON
  # The API writes the source's first audio reservation on its first import
  # pass; wait for it so the collector may fetch audio.

  for _ in $(seq 1 60); do
    docker run --rm --network none -v "${NEPTONE_COMPOSE_PROJECT}_podcast-requests:/r:ro" "neptone-devtools:$NEPTONE_IMAGE_TAG" test -f /r/systest-base.json && break
    sleep 1
  done
  compose --profile tools run --rm --no-deps -T podcast-collector
  compose run --rm --no-deps -T podcast-indexer
  compose restart api >/dev/null
  for _ in $(seq 1 60); do
    [[ $(docker inspect -f '{{.State.Health.Status}}' "$NEPTONE_COMPOSE_PROJECT-api-1") == healthy ]] && break
    sleep 1
  done
}

run() {
  [[ -f $work/stack.env ]] || { echo "e2e: no stack (make e2e-up)" >&2; exit 1; }
  local sel=${1:-${SCENARIO:-}} runarg=() out=$E2E_ARTIFACTS rc=0
  mkdir -p "$out"
  # Fresh results: drop the previous run's per-scenario directories and reports.
  rm -rf "$out"/S[0-9][0-9] "$out"/go-test.* "$out"/junit.xml "$out"/summary.md "$out"/known-failures.tsv "$out"/contract-coverage.txt
  if [[ -n $sel ]]; then
    local re="" n
    for n in ${sel//,/ }; do re+="${re:+|}S$(printf '%02d' "$((10#$n))")"; done
    runarg=(-run "^TestSystem$/^(parallel|serial)$/^($re)_")
  fi
  log "run ${sel:-all scenarios} (artifacts: $out)"
  local t0=$SECONDS
  set +e
  E2E_STACK_ENV=$work/stack.env go test -tags neptone_system -count=1 -timeout "${E2E_TIMEOUT:-60m}" -parallel "${E2E_PARALLEL:-8}" \
    -json ${runarg[@]+"${runarg[@]}"} ./audio/e2e >"$out/go-test.json" 2>"$out/go-test.stderr"
  rc=$?
  set -e
  go run -tags neptone_system ./audio/e2e/cmd/report -in "$out/go-test.json" -junit "$out/junit.xml" -md "$out/summary.md" -scenarios "$here/scenarios" -elapsed "$((SECONDS - t0))" || rc=1
  cat "$out/summary.md"
  return "$rc"
}

collect() {
  local out=$E2E_ARTIFACTS/stack
  mkdir -p "$out"
  compose --profile tools ps -a >"$out/compose-ps.txt" 2>&1 || true
  local s
  for s in api console feedhost; do
    docker logs --timestamps "$NEPTONE_COMPOSE_PROJECT-$s-1" >"$out/$s.log" 2>&1 || true
    docker inspect "$NEPTONE_COMPOSE_PROJECT-$s-1" --format '{{json .State}}' >"$out/$s-state.json" 2>&1 || true
  done
  cp "$E2E_FEEDS/requests.jsonl" "$out/feedhost-requests.jsonl" 2>/dev/null || true
}

down() {
  log "remove $NEPTONE_COMPOSE_PROJECT containers and volumes"
  compose --profile tools down --remove-orphans --volumes >/dev/null 2>&1 || true
  # one-shot tool containers the harness started (named $project-tool-*)
  docker ps -aq --filter "name=^$NEPTONE_COMPOSE_PROJECT-tool-" | xargs -r docker rm -f >/dev/null 2>&1 || true
  if [[ -d $work ]]; then
    # systool runs as root (it reads the pki volume) and leaves root-owned
    # certificates under the stack output: hand them back before removing.
    if [[ -n $(find "$work" ! -user "$HOST_UID" -print -quit 2>/dev/null) ]]; then
      docker run --rm --network none --user 0:0 -v "$work:/w" "neptone-toolbox:$NEPTONE_IMAGE_TAG" \
        chown -R "$HOST_UID:$HOST_GID" /w >/dev/null 2>&1 || true
    fi
    chmod -R u+w "$work" 2>/dev/null || true
  fi
  rm -rf "$work"
}

case "${1:-all}" in
  up) down; up ;;
  run) shift; run "${1:-}" ;;
  collect) collect ;;
  seed-podcasts) seed_podcasts ;;
  down) down ;;
  all)
    down
    [[ -n ${E2E_KEEP:-} ]] || trap 'collect; down' EXIT
    up
    rc=0
    run "${SCENARIO:-}" || rc=$?
    [[ -n ${E2E_KEEP:-} ]] || exit "$rc" # the EXIT trap collects and tears down
    collect
    exit "$rc"
    ;;
  *) echo "usage: $0 up|run [SCENARIO]|collect|down|all" >&2; exit 2 ;;
esac
