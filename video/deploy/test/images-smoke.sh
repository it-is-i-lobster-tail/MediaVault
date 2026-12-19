#!/usr/bin/env bash
# Smoke test of the two images together (make images-smoke; CI job images).
#
#   deploy/test/images-smoke.sh [SERVER_IMAGE] [WORKER_IMAGE]
#
# Both containers run as 65532 with a read-only root, every capability
# dropped and no-new-privileges. The worker sits alone on an internal
# network (no route out); MediaVault shares the network namespace of the
# test driver, which is on that network too, so the fake OIDC issuer,
# MediaVault and mediavaultctl's loopback callback meet on 127.0.0.1 and
# nothing has a way out. Checks: the image's ffmpeg has the NVIDIA parts,
# the worker passes its own start-up check, `mediavault user create` and
# `mediavault healthcheck` work in the image, and the driver
# (deploy/test/images-smoke) signs in through mediavaultctl, scans (probes,
# keyframes, artwork), browses, and plays direct, HLS copy and software
# transcodes of the fixture files (check playback).
set -euo pipefail

SERVER_IMAGE=${1:-mediavault:dev}
WORKER_IMAGE=${2:-mediavault-media:dev}
cd "$(dirname "$0")/../.."

P=cmsmoke-$$
TOOLS=mediavault-smoke-tools:$P
NET=$P-int
SECONDS=0

step() { printf '\n== %s (%ds)\n' "$*" "$SECONDS"; }

cleanup() {
	rc=$?
	if [ $rc -ne 0 ]; then
		for c in worker server driver; do
			echo "---- $c logs ----"
			docker logs --tail 200 "$P-$c" 2>&1 || true
		done
	fi
	docker rm -f "$P-server" "$P-worker" "$P-driver" "$P-ctl" >/dev/null 2>&1 || true
	docker network rm "$NET" >/dev/null 2>&1 || true
	docker volume rm "$P-media" "$P-data" "$P-shared" "$P-diskscratch" "$P-keys" "$P-store" >/dev/null 2>&1 || true
	docker rmi "$TOOLS" >/dev/null 2>&1 || true
	echo "images-smoke: exit $rc after ${SECONDS}s"
	exit $rc
}
trap cleanup EXIT

step "ffmpeg in $WORKER_IMAGE"
ff() { docker run --rm --network none --entrypoint /usr/local/bin/ffmpeg "$WORKER_IMAGE" -hide_banner "$@"; }
ff -version | head -1
ff -hwaccels | grep -qx cuda || { echo "no cuda hwaccel"; exit 1; }
ff -encoders | grep -qE '^ V\S* h264_nvenc ' || { echo "no h264_nvenc encoder"; exit 1; }
ff -encoders | grep -qE '^ V\S* libx264 ' || { echo "no libx264 encoder"; exit 1; }
ff -filters | grep -qE '^ \S+ scale_cuda ' || { echo "no scale_cuda filter"; exit 1; }
echo "cuda hwaccel, h264_nvenc, libx264 and scale_cuda present"
ff -hwaccels | grep -qx vaapi || { echo "no vaapi hwaccel"; exit 1; }
ff -encoders | grep -qE '^ V\S* h264_vaapi ' || { echo "no h264_vaapi encoder"; exit 1; }
for f in scale_vaapi hwupload; do
	ff -filters | grep -qE "^ \S+ $f " || { echo "no $f filter"; exit 1; }
done
echo "vaapi hwaccel, h264_vaapi, scale_vaapi and hwupload present"
ff -encoders | grep -qE '^ V\S* libx265 ' || { echo "no libx265 encoder"; exit 1; }
# One frame each of Main and Main 10: the static libx265 holds both depths.
for pf in yuv420p yuv420p10le; do
	ff -v error -filter_complex "color=c=gray:s=256x144:r=25:d=1,format=$pf[v]" -map "[v]" -frames:v 1 -c:v libx265 -f null - \
		|| { echo "libx265 cannot encode $pf"; exit 1; }
done
echo "libx265 encodes 8- and 10-bit"

step "tooling image"
docker build -q --load -f deploy/test/images-smoke.Dockerfile -t "$TOOLS" .. >/dev/null

step "network and volumes"
docker network create --internal "$NET" >/dev/null
for v in media data shared keys store; do docker volume create "$P-$v" >/dev/null; done
docker run --rm --user 0 --network none -v "$P-media:/m" -v "$P-data:/d" -v "$P-shared:/s" -v "$P-keys:/k" -v "$P-store:/o" "$TOOLS" \
	sh -c 'chown 65532:65532 /m /d /s /k /o && chmod 0700 /d /k /o'

step "fixtures"
docker run --rm --user 65532:65532 --network none -v "$P-media:/m" "$TOOLS" \
	fixtures -out /m -only 'codecs/*,movies/Big Buck Bunny (2008)/*,movies/Surround Sound (2016)/*,movies/Corrupt Text (2001)/*' >/dev/null

# The internal network has no way out (what the worker and MediaVault get).
if docker run --rm --network "$NET" "$TOOLS" curl -m 5 -sS -o /dev/null https://proxy.golang.org/ 2>/dev/null; then
	echo "the internal network reaches the internet"; exit 1
fi

harden=(--read-only --cap-drop ALL --security-opt no-new-privileges --user 65532:65532 --pids-limit 512)

step "worker: refuses a scratch on a disk"
# A named volume lives on Docker's data root, a disk. Root in the
# container only so the empty volume is writable; the refusal does not
# depend on the user.
out=$(docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 0:0 \
	-v "$P-media:/media/fx:ro" -v "$P-diskscratch:/scratch" \
	-e MEDIAVAULT_MEDIA_ROOTS=fx=/media/fx -e MEDIAVAULT_MEDIA_SCRATCH=/scratch \
	"$WORKER_IMAGE" 2>&1) && { echo "worker started on a disk scratch: $out"; exit 1; }
docker volume rm "$P-diskscratch" >/dev/null 2>&1 || true
grep -qx 'mediavault-media: MEDIAVAULT_MEDIA_SCRATCH: not a tmpfs;.*MEDIAVAULT_MEDIA_SCRATCH_ON_DISK=allow.*' <<<"$out" && [ "$(wc -l <<<"$out")" -eq 1 ] ||
	{ echo "want one line naming MEDIAVAULT_MEDIA_SCRATCH, got: $out"; exit 1; }

# The scratch must hold the HLS total, the download cache and 512 MiB of
# segments being written. The smoke plays short fixtures one at a time, so
# a 1g tmpfs with the HLS total lowered to 512 MiB (no cache) is enough and
# keeps the test machine small; the default caps need 2.5 GiB.
scratch_caps=(-e MEDIAVAULT_MEDIA_HLS_TOTAL_SCRATCH_BYTES=536870912)

step "worker: refuses a scratch smaller than its caps"
out=$(docker run --rm --network none "${harden[@]}" --tmpfs /tmp:size=1g,mode=1777 \
	-v "$P-media:/media/fx:ro" \
	-e MEDIAVAULT_MEDIA_ROOTS=fx=/media/fx -e MEDIAVAULT_MEDIA_SCRATCH=/tmp \
	"$WORKER_IMAGE" 2>&1) && { echo "worker started on a scratch smaller than its caps: $out"; exit 1; }
grep -qx 'mediavault-media: MEDIAVAULT_MEDIA_SCRATCH: too small for .*' <<<"$out" && [ "$(wc -l <<<"$out")" -eq 1 ] ||
	{ echo "want one line naming MEDIAVAULT_MEDIA_SCRATCH, got: $out"; exit 1; }

step "worker: start-up check"
# The scratch is the container's /tmp, a tmpfs: the worker starts without
# the override.
docker run -d --name "$P-worker" --network "$NET" "${harden[@]}" \
	--tmpfs /tmp:size=1g,mode=1777 \
	-v "$P-media:/media/fx:ro" \
	-e MEDIAVAULT_MEDIA_ROOTS=fx=/media/fx -e MEDIAVAULT_MEDIA_SCRATCH=/tmp "${scratch_caps[@]}" \
	"$WORKER_IMAGE" >/dev/null
for _ in $(seq 60); do
	if docker logs "$P-worker" 2>&1 | grep -q '"mediavault-media starting"'; then break; fi
	if [ "$(docker inspect -f '{{.State.Running}}' "$P-worker")" != true ]; then
		echo "worker exited: start-up check failed"; exit 1
	fi
	sleep 0.5
done
docker logs "$P-worker" 2>&1 | grep '"mediavault-media starting"' || { echo "worker did not start"; exit 1; }
if docker logs "$P-worker" 2>&1 | grep '"level":"WARN"'; then
	echo "worker start-up warnings (missing demuxers or decoders)"; exit 1
fi
WORKER_IP=$(docker inspect -f "{{(index .NetworkSettings.Networks \"$NET\").IPAddress}}" "$P-worker")

step "driver: fake issuer"
docker create --name "$P-driver" --network "$NET" --user 65532:65532 -e HOME=/tmp \
	-v "$P-shared:/shared" "$TOOLS" images-smoke -shared /shared >/dev/null
# The mediavaultctl shipped in the server image drives the smoke.
docker create --name "$P-ctl" "$SERVER_IMAGE" >/dev/null
docker cp "$P-ctl:/mediavaultctl" - | docker cp - "$P-driver:/usr/local/bin/"
docker rm "$P-ctl" >/dev/null
docker start "$P-driver" >/dev/null
for _ in $(seq 60); do
	ISSUER=$(docker exec "$P-driver" cat /shared/issuer-url 2>/dev/null || true)
	[ -n "$ISSUER" ] && break
	sleep 0.5
done
[ -n "$ISSUER" ] || { echo "driver wrote no issuer URL"; exit 1; }

step "server: mediavault keys init"
# On a volume apart from the data (keys init refuses a place inside it),
# mounted read-only into every server container.
docker run --rm --network none --read-only --cap-drop ALL --security-opt no-new-privileges --user 65532:65532 \
	-v "$P-keys:/keys" "$SERVER_IMAGE" keys init --out /keys/key-file >/dev/null
docker run --rm --user 0 --network none -v "$P-keys:/k" "$TOOLS" chmod 0400 /k/key-file

server_env=(
	-e MEDIAVAULT_KEY_FILE=/keys/key-file
	-e MEDIAVAULT_STORE=fs
	-e MEDIAVAULT_STORE_DIR=/store
	-e MEDIAVAULT_DATA_DIR=/data
	-e MEDIAVAULT_LISTEN=127.0.0.1:8080
	-e MEDIAVAULT_PUBLIC_URL=http://127.0.0.1:8080
	-e MEDIAVAULT_MEDIA_URL="http://$WORKER_IP:8081"
	-e MEDIAVAULT_MEDIA_ROOTS=fx=/media/fx
	-e MEDIAVAULT_OIDC_ISSUER="$ISSUER"
	-e MEDIAVAULT_OIDC_CLIENT_ID=mediavault
	-e MEDIAVAULT_OIDC_CLIENT_SECRET_FILE=/shared/oidc-secret
)
server_mounts=(--tmpfs /tmp:size=64m,mode=1777 -v "$P-data:/data" -v "$P-media:/media/fx:ro" -v "$P-shared:/shared:ro" -v "$P-keys:/keys:ro" -v "$P-store:/store")

step "server: mediavault user create (admin)"
docker run --rm --network "container:$P-driver" "${harden[@]}" "${server_mounts[@]}" "${server_env[@]}" \
	"$SERVER_IMAGE" user create --display-name "Smoke Admin" --admin --all-libraries --oidc-subject smoke-admin

step "server: serve"
docker run -d --name "$P-server" --network "container:$P-driver" "${harden[@]}" "${server_mounts[@]}" "${server_env[@]}" \
	--health-interval 2s --health-start-period 0s \
	"$SERVER_IMAGE" >/dev/null

step "server: healthcheck (mediavault healthcheck, the image's HEALTHCHECK)"
for _ in $(seq 60); do
	health=$(docker inspect -f '{{.State.Health.Status}}' "$P-server")
	[ "$health" = healthy ] && break
	[ "$(docker inspect -f '{{.State.Running}}' "$P-server")" = true ] || { echo "server exited"; exit 1; }
	sleep 1
done
echo "health: $health"
[ "$health" = healthy ] || { docker inspect -f '{{json .State.Health}}' "$P-server"; exit 1; }

step "driver: sign in, scan, browse, play"
docker logs -f "$P-driver" &
logs=$!
rc=$(docker wait "$P-driver")
kill $logs 2>/dev/null || true
wait $logs 2>/dev/null || true
[ "$rc" = 0 ] || { echo "driver failed (exit $rc)"; exit 1; }

step "after the run"
for c in server worker; do
	[ "$(docker inspect -f '{{.State.Running}}' "$P-$c")" = true ] || { echo "$c stopped"; exit 1; }
done
if docker logs "$P-server" 2>&1 | grep -E '"level":"ERROR"|level=ERROR'; then
	echo "server logged errors"; exit 1
fi
echo "images-smoke: PASS"
