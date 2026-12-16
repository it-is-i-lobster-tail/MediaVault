#!/usr/bin/env bash
# Disposable local integration. Never point this script at a real media library.
set -euo pipefail
cd "$(dirname "$0")/../.."
umask 077
export GOFLAGS="${GOFLAGS:--buildvcs=false}"
d=$(mktemp -d)
api_pid='' proxy_pid=''
cleanup() {
  if [[ -n "$api_pid" ]]; then kill "$api_pid" 2>/dev/null || true; wait "$api_pid" || true; fi
  if [[ -n "$proxy_pid" ]]; then kill "$proxy_pid" 2>/dev/null || true; wait "$proxy_pid" || true; fi
  rm -rf "$d"
}
trap cleanup EXIT
mkdir "$d"/{bin,state,backup,exchange,scratch,media,tls,restored-state}
for app in api indexer pki player; do go build -o "$d/bin/$app" "./audio/cmd/neptone-$app"; done
for p in ffmpeg ffprobe python3; do command -v "$p" >/dev/null; done
port=$(python3 - <<'PY'
import socket
with socket.socket() as s:
    s.bind(("127.0.0.1",0))
    print(s.getsockname()[1])
PY
)
"$d/bin/pki" ca -role server -dir "$d/server-ca"
"$d/bin/pki" ca -role listener -dir "$d/listener-ca"
"$d/bin/pki" ca -role operator -dir "$d/operator-ca"
"$d/bin/pki" csr -role server -name localhost -dir "$d/server"
"$d/bin/pki" sign -role server -name localhost -ca "$d/server-ca" -csr "$d/server/request.pem" -out "$d/tls/cert.pem"
cp "$d/server/key.pem" "$d/tls/key.pem"
cp "$d/server-ca/ca.pem" "$d/tls/server-ca.pem"
cp "$d/listener-ca/ca.pem" "$d/tls/listener-ca.pem"
cp "$d/operator-ca/ca.pem" "$d/tls/operator-ca.pem"
# Three roots: operators under the operator root, listener devices under the listener root.
issue(){ local role=$1 uri=$2 who=$3
  "$d/bin/pki" csr -role "$role" -name "$uri" -dir "$d/$who" >"$d/$who.fp"
  "$d/bin/pki" sign -role "$role" -name "$uri" -ca "$d/$role-ca" -csr "$d/$who/request.pem" -out "$d/$who/cert.pem"
  cp "$d/tls/server-ca.pem" "$d/$who/server-ca.pem"
  cp "$d/$role-ca/ca.pem" "$d/$who/client-ca.pem"
}
issue operator urn:neptone:operator:operator operator
for name in a b; do issue listener "urn:neptone:device:$name" "$name"; done
printf '{"uri":"urn:neptone:operator:operator","fingerprint":"%s","account_id":"operator","role":"operator"}\n' "$(cat "$d/operator.fp")" >"$d/bootstrap.json"
printf '{"listen":"127.0.0.1:%s","server_name":"localhost","state_dir":"%s/state","backup_dir":"%s/backup","exchange_dir":"%s/exchange","tls_dir":"%s/tls","scratch_dir":"%s/scratch","libraries":{"demo":"%s/media"},"backup_interval_seconds":60}\n' "$port" "$d" "$d" "$d" "$d" "$d" "$d" >"$d/config"
python3 - "$d" <<'PY'
import json,sys,pathlib
p=pathlib.Path(sys.argv[1])
cfg=json.loads((p/"config").read_text())
cfg["bootstrap_file"]=str(p/"bootstrap.json")
(p/"init-config").write_text(json.dumps(cfg))
PY
NEPTONE_CONFIG="$d/init-config" "$d/bin/api" init
if NEPTONE_CONFIG="$d/init-config" "$d/bin/api" init >/dev/null 2>&1; then echo "unexpected second bootstrap" >&2; exit 1; fi
printf 'demo\n' >"$d/media/.neptone-library"
mkdir "$d/media/Fixture Book"
ffmpeg -nostdin -v error -f lavfi -i 'sine=frequency=440:duration=3' -metadata title="Fixture Book" -metadata track=1 -c:a libmp3lame "$d/media/Fixture Book/01.mp3"
ffmpeg -nostdin -v error -f lavfi -i 'sine=frequency=220:duration=3' -metadata title="Fixture Book" -metadata track=2 -c:a aac "$d/media/Fixture Book/02.m4b"
ffmpeg -nostdin -v error -f lavfi -i 'color=c=green:s=120x90:d=1' -frames:v 1 "$d/media/Fixture Book/cover.jpg"
NEPTONE_CONFIG="$d/config" "$d/bin/indexer"
NEPTONE_CONFIG="$d/config" "$d/bin/api" serve >"$d/server.log" 2>&1 &
api_pid=$!
for ((i=0;i<30;i++)); do
  if NEPTONE_CONFIG="$d/config" "$d/bin/api" probe readiness >/dev/null 2>&1; then break; fi
  if ! kill -0 "$api_pid" 2>/dev/null; then cat "$d/server.log" >&2; exit 1; fi
  sleep .25
done
NEPTONE_CONFIG="$d/config" "$d/bin/api" probe readiness
python3 - "$port" "$d/proxy-port" <<'PY' &
import asyncio, pathlib, sys
async def main():
    async def relay(a,b):
        try:
            while data:=await a.read(65536):
                b.write(data)
                await b.drain()
        except (ConnectionError,OSError):
            pass
        finally:
            b.close()
    async def accept(r,w):
        rr,ww=await asyncio.open_connection("127.0.0.1",int(sys.argv[1]))
        await asyncio.gather(relay(r,ww),relay(rr,w))
    s=await asyncio.start_server(accept,"127.0.0.1",0)
    pathlib.Path(sys.argv[2]).write_text(str(s.sockets[0].getsockname()[1]))
    async with s: await s.serve_forever()
asyncio.run(main())
PY
proxy_pid=$!
for ((i=0;i<30;i++)); do [[ -s "$d/proxy-port" ]] && break; sleep .1; done
proxy_port=$(cat "$d/proxy-port")
ctl(){ local who=$1; shift; "$d/bin/player" -tls "$d/$who" -name localhost -endpoint "127.0.0.1:$proxy_port" "$@"; }
if ctl a get /v1/libraries >"$d/denied" 2>/dev/null; then echo "unregistered device accepted" >&2; exit 1; fi
grep -q '"device_denied"' "$d/denied"
for name in a b; do
  printf '{"uri":"urn:neptone:device:%s","fingerprint":"%s","account_id":"listener","role":"listener"}\n' "$name" "$(cat "$d/$name.fp")" |
    ctl operator post /v1/admin/devices >"$d/enrolled-$name"
done
ctl a get /v1/books | grep -F '"books":[]'
printf '{"libraries":["demo"]}\n' | ctl operator put /v1/admin/accounts/listener/grants
for ((i=0;i<20;i++)); do
 ctl a get '/v1/books?q=Fixture' >"$d/books"
 grep -q 'Fixture' "$d/books" && break
 sleep .25
done
book=$(python3 -c 'import json,sys;print(json.load(sys.stdin)["books"][0]["id"])' <"$d/books")
ctl a get "/v1/books/$book" >"$d/book"
mapfile -t tracks < <(python3 -c 'import json,sys;print(*(t["id"] for t in json.load(sys.stdin)["tracks"]),sep="\n")' <"$d/book")
for track in "${tracks[@]}"; do ctl a -decode-only -seek 0.5 play "$track"; done
# The book carries its folder cover, total duration and play-ordered tracks
# with book offsets; the cover is served as a JPEG rendition.
art=$(python3 - "$d/book" <<'PY'
import json,sys
b=json.load(open(sys.argv[1]))
assert b["artwork_hash"] and b["track_count"]==2 and b["duration_ms"]>=5000, b
t=b["tracks"]
assert [x["index"] for x in t]==[0,1] and t[0]["start_ms"]==0 and t[1]["start_ms"]==t[0]["duration_ms"], t
print(b["artwork_hash"])
PY
)
ctl a get "/v1/artwork/$art?size=96" >"$d/cover"
python3 -c 'import sys;b=open(sys.argv[1],"rb").read();assert b[:3]==b"\xff\xd8\xff",b[:8]' "$d/cover"
ctl a get '/v1/search?q=fixt&kinds=book' >"$d/search"
python3 -c 'import json,sys;r=json.load(open(sys.argv[1]));assert any(h["kind"]=="book" and h["book"]["id"]==sys.argv[2] for h in r["results"]),r' "$d/search" "$book"
pos(){ python3 -c 'import json,sys;t=json.load(open(sys.argv[1]))["tracks"][0];print(json.dumps(dict(track_id=t["id"], position_ms=int(sys.argv[2]), media_revision=t["media_revision"],completed=False)))' "$d/book" "$1"; }
route="/v1/me/progress/$book"
pos 1500 | ctl a -create put "$route" >"$d/progress" 2>"$d/etag"
tag=$(sed -n 's/^ETag: //p' "$d/etag")
grep -q '"position_ms":1500' < <(ctl b get "$route")
pos 800 | ctl b -if-match "$tag" put "$route"
if pos 1600 | ctl a -if-match "$tag" put "$route" >"$d/stale" 2>/dev/null; then echo "stale progress accepted" >&2; exit 1; fi
grep -q '"stale_revision"' "$d/stale"
grep -q '"position_ms":800' < <(ctl b get "$route")
ctl b -decode-only resume "$book"
# A second device converges through the change feed: the book (with its
# cover) and the listener's latest position.
ctl b get '/v1/sync?kinds=book,book_progress,book_bookmark&limit=100' >"$d/sync"
python3 - "$d/sync" "$book" "$art" <<'PY'
import json,sys
page=json.load(open(sys.argv[1]))
c={(x["kind"],x["id"]):x for x in page["changes"]}
b=c[("book",sys.argv[2])]
assert b["op"]=="upsert" and b["item"]["book"]["artwork_hash"]==sys.argv[3] and len(b["item"]["book"]["tracks"])==2, b
p=c[("book_progress",sys.argv[2])]
assert p["item"]["kind"]=="book_progress" and p["item"]["book_progress"]["position_ms"]==800, p
PY
printf '{"book_id":"%s","track_id":"%s","position_ms":10,"media_revision":"%s","label":"pilot"}\n' "$book" "${tracks[0]}" \
  "$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["tracks"][0]["media_revision"])' "$d/book")" |
  ctl a -idempotency-key 0b0e8b6c-3d5e-4c3a-9f61-5a1f0c2d7e90 post /v1/me/bookmarks >"$d/bookmark"
cursor=$(python3 -c 'import json,sys;print(json.load(open(sys.argv[1]))["next_cursor"])' "$d/sync")
grep -q '"kind":"book_bookmark"' < <(ctl b get "/v1/sync?kinds=book,book_progress,book_bookmark&cursor=$cursor")
grep -q '"continue_listening":\[{' < <(ctl a get /v1/me/home)
did=$(python3 -c 'import json,sys;print(json.load(sys.stdin)["device_id"])' <"$d/enrolled-a")
ctl operator delete "/v1/admin/devices/$did"
if ctl a get "/v1/tracks/${tracks[0]}/audio" >"$d/revoked" 2>/dev/null; then echo "revoked device accepted" >&2; exit 1; fi
grep -q '"device_denied"' "$d/revoked"
ctl operator get /v1/admin/scans
# Restart to verify SQLite persistence and create a fresh snapshot of the persisted revision.
kill "$api_pid";wait "$api_pid";api_pid=
NEPTONE_CONFIG="$d/config" "$d/bin/api" serve >"$d/server.log" 2>&1 &
api_pid=$!
for ((i=0;i<30;i++)); do
  if NEPTONE_CONFIG="$d/config" "$d/bin/api" probe readiness >/dev/null 2>&1; then break; fi
  sleep .25
done
grep -q '"position_ms":800' < <(ctl b get "$route")
python3 - "$d" <<'PY'
import hashlib,json,pathlib,sys,time,sqlite3,shutil
p=pathlib.Path(sys.argv[1])
for i in range(25):
    backups=sorted((p/"backup").glob("snapshot-*"))
    if len(backups)>=2: break
    time.sleep(.2)
assert len(backups)>=2,"second snapshot absent"
snap=backups[-1]
meta=json.loads((snap/"manifest.json").read_text())
data=(snap/"neptone.db").read_bytes()
assert hashlib.sha256(data).hexdigest()==meta["sha256"]
shutil.copyfile(snap/"neptone.db",p/"restored-state"/"neptone.db")
with sqlite3.connect(p/"restored-state"/"neptone.db") as db:
    assert db.execute("PRAGMA integrity_check").fetchone()==("ok",)
    assert db.execute("SELECT position_ms FROM progress").fetchone()==(800,)
    assert db.execute("SELECT count(*) FROM devices WHERE active=0").fetchone()==(1,)
PY
printf 'PASS: actual API and client over local TCP pass-through; MP3/AAC decode and seek, two-device stale-write refusal, book cover, search, sync and home, revocation, restart and snapshot recovery. No physical audio or Kubernetes tested.\n'
