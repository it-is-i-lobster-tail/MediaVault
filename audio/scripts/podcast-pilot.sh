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
mkdir "$d"/{bin,state,backup,scratch,tls,input,reports,podcast-media,restored-state,restored-media}
for app in api podcast-indexer pki player; do go build -o "$d/bin/$app" "./audio/cmd/neptone-$app"; done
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
for name in a b other; do issue listener "urn:neptone:device:$name" "$name"; done
printf '{"uri":"urn:neptone:operator:operator","fingerprint":"%s","account_id":"operator","role":"operator"}\n' "$(cat "$d/operator.fp")" >"$d/bootstrap.json"
cfg(){ python3 - "$d" "$port" <<'PY'
from pathlib import Path
import json,sys
d=Path(sys.argv[1]); config=dict(listen='127.0.0.1:'+sys.argv[2],server_name='localhost',state_dir=str(d/'state'),backup_dir=str(d/'backup'),tls_dir=str(d/'tls'),scratch_dir=str(d/'scratch'),libraries={'podcasts':''}, podcasts=dict(staging=str(d/'input'),reports=str(d/'reports'),store=str(d/'podcast-media'),maxBytes=1<<30,sources=[dict(id='local',library='podcasts',title='Demo')]))
(d/'config').write_text(json.dumps(config))
(d/'init-config').write_text(json.dumps(config|dict(bootstrap_file=str(d/'bootstrap.json'))))
(d/'restore-config').write_text(json.dumps(config|dict(state_dir=str(d/'restored-state'),podcasts=config['podcasts']|dict(store=str(d/'restored-media')))))
PY
}
cfg
NEPTONE_CONFIG="$d/init-config" "$d/bin/api" init
bundle(){
 local n=$1 gen=$2 key=$3
 local base="$d/input/$n"
 mkdir "$base"
 ffmpeg -nostdin -v error -f lavfi -i 'sine=frequency=440:duration=3' -c:a libmp3lame "$base/fixture.mp3"
 printf '<rss version="2.0"><channel><title>Neptone Pilot</title><item><guid>%s</guid><title>Fixture %s</title><enclosure url="https://offline.invalid/audio.mp3" type="audio/mpeg" length="32"/></item></channel></rss>' "$key" "$key" >"$base/feed.xml"
 printf '{"version":1,"source":"local","generation":%s,"feed":"feed.xml","audio":{"%s":"fixture.mp3"}}' "$gen" "$key" >"$base/offline.json"
 "$d/bin/podcast-indexer" -staging "$d/input" -reports "$d/reports" -ffprobe "${NEPTONE_FFPROBE:-$(command -v ffprobe)}"
}
start(){
 local config=$1
 NEPTONE_CONFIG="$config" "$d/bin/api" serve >"$d/server.log" 2>&1 &
 api_pid=$!
 for ((i=0;i<50;i++)); do
  if NEPTONE_CONFIG="$config" "$d/bin/api" probe readiness >/dev/null 2>&1; then return; fi
  if ! kill -0 "$api_pid" 2>/dev/null; then cat "$d/server.log" >&2; return 1; fi
  sleep .2
 done
 cat "$d/server.log" >&2
 return 1
}
stop(){ kill "$api_pid"; wait "$api_pid"; api_pid=; }
ctl(){ local who=$1; shift; "$d/bin/player" -tls "$d/$who" -name localhost -endpoint "127.0.0.1:$port" "$@"; }
bundle first 1 one
start "$d/config"
for name in a b other; do
 account=listener; [[ "$name" != other ]] || account=other
 printf '{"uri":"urn:neptone:device:%s","fingerprint":"%s","account_id":"%s","role":"listener"}' "$name" "$(cat "$d/$name.fp")" "$account" |
  ctl operator post /v1/admin/devices >"$d/enrolled-$name"
done
for account in listener other; do
 printf '{"libraries":["podcasts"]}' | ctl operator put "/v1/admin/accounts/$account/grants" >/dev/null
done
for ((i=0;i<50;i++)); do
 ctl a get '/v1/shows?q=Neptone' >"$d/show"
 grep -q 'Neptone Pilot' "$d/show" && break
 sleep .2
done
show=$(python3 -c 'import sys,json;print(json.load(sys.stdin)["shows"][0]["id"])' <"$d/show")
grep -q '"books":\[\]' < <(ctl a get /v1/books)
ctl a put "/v1/me/follows/$show" </dev/null
grep -q '"episodes":\[\]' < <(ctl a get /v1/me/inbox)
grep -q '"catch_up"' < <(ctl a get "/v1/shows/$show")
ctl a get "/v1/shows/$show/episodes" >"$d/eps"
read -r ep edition < <(python3 -c 'import sys,json;x=json.load(sys.stdin)["episodes"][0];print(x["id"],x["edition_id"])' <"$d/eps")
ctl a -decode-only -seek .75 play-episode "$ep"
pos(){ printf '{"edition_id":"%s","position_ms":%s,"completed":false}' "$edition" "$1"; }
route="/v1/me/episodes/$ep/progress"
pos 1500 | ctl a -create put "$route" >/dev/null 2>"$d/etag"
tag=$(sed -n 's/^ETag: //p' "$d/etag")
grep -q '"position_ms":800' < <(pos 800 | ctl b -if-match "$tag" put "$route")
if pos 1600 | ctl a -if-match "$tag" put "$route" >"$d/stale" 2>/dev/null; then echo "stale write accepted" >&2; exit 1; fi
grep -q 'stale_revision' "$d/stale"
if ctl other get "$route" >"$d/independent" 2>/dev/null; then echo "personal state leaked" >&2; exit 1; fi
grep -q 'not_found' "$d/independent"
printf '{"episode_ids":["%s"]}' "$ep" | ctl a -create put /v1/me/queue >/dev/null
grep -q '"next_playable_id"' < <(ctl a get /v1/me/queue)
printf '{"episode_id":"%s","edition_id":"%s","label":"Here","position_ms":800}' "$ep" "$edition" | ctl a post /v1/me/bookmarks >/dev/null
grep -q 'Here' < <(ctl a get /v1/me/bookmarks)
grep -q '"position_ms":800' < <(ctl a get /v1/me/continue)
stop
bundle second 2 two
start "$d/config"
for ((i=0;i<40;i++)); do
 ctl a get /v1/me/inbox >"$d/inbox"
 grep -q 'Fixture two' "$d/inbox" && break
 sleep .2
done
grep -q 'Fixture two' "$d/inbox"
grep -q '"episodes":\[\]' < <(ctl other get /v1/me/inbox)
# Show and episode images arrive in a staged batch (as a public collector
# stages them); the API verifies them and serves JPEG renditions. Sync,
# search and home carry the spoken-word catalog and the listener's state.
stop
third="$d/input/third"
mkdir "$third"
ffmpeg -nostdin -v error -f lavfi -i 'sine=frequency=440:duration=3' -c:a libmp3lame "$third/fixture.mp3"
ffmpeg -nostdin -v error -f lavfi -i 'color=c=red:s=64x64:d=1' -frames:v 1 -c:v png "$third/cover.png"
ffmpeg -nostdin -v error -f lavfi -i 'color=c=blue:s=64x64:d=1' -frames:v 1 -c:v png "$third/episode.png"
python3 - "$third" <<'PY'
import hashlib,json,pathlib,sys
d=pathlib.Path(sys.argv[1])
def obj(name, typ=None):
    b=(d/name).read_bytes()
    o=dict(file="third/"+name, digest=hashlib.sha256(b).hexdigest(), bytes=len(b))
    if typ: o["type"]=typ
    return o
ep=dict(key="three", title="Fixture three", status="available", in_feed=True, **obj("fixture.mp3"))
ep["artwork"]=obj("episode.png","image/png")
(d/"batch.json").write_text(json.dumps(dict(version=1, source="local", generation=3, id="third", title="Neptone Pilot", episodes=[ep], artwork=obj("cover.png","image/png"))))
print(obj("cover.png")["digest"], ep["artwork"]["digest"])
PY
read -r cover epart < <(python3 -c 'import hashlib,sys;print(*(hashlib.sha256(open(f,"rb").read()).hexdigest() for f in sys.argv[1:]))' "$third/cover.png" "$third/episode.png")
"$d/bin/podcast-indexer" -staging "$d/input" -reports "$d/reports" -ffprobe "${NEPTONE_FFPROBE:-$(command -v ffprobe)}"
start "$d/config"
for ((i=0;i<40;i++)); do
 ctl b get "/v1/shows/$show" >"$d/show-art"
 grep -q "\"artwork_hash\":\"$cover\"" "$d/show-art" && break
 sleep .2
done
grep -q "\"artwork_hash\":\"$cover\"" "$d/show-art"
ctl b get "/v1/artwork/$epart?size=96" >"$d/epart"
python3 -c 'import sys;b=open(sys.argv[1],"rb").read();assert b[:3]==b"\xff\xd8\xff",b[:8]' "$d/epart"
ctl b get '/v1/sync?kinds=show,episode,episode_progress,episode_bookmark,episode_queue&limit=200' >"$d/sync"
python3 - "$d/sync" "$show" "$ep" "$edition" "$cover" "$epart" <<'PY'
import json,sys
page=json.load(open(sys.argv[1])); show,ep,edition,cover,epart=sys.argv[2:]
c={(x["kind"],x["id"]):x for x in page["changes"]}
assert c[("show",show)]["item"]["show"]["artwork_hash"]==cover and c[("show",show)]["item"]["show"]["followed"], c[("show",show)]
eps={x["item"]["episode"]["title"]:x["item"]["episode"] for x in page["changes"] if x["kind"]=="episode"}
assert eps["Fixture three"]["artwork_hash"]==epart and eps["Fixture one"]["artwork_hash"]==cover, eps
p=c[("episode_progress",ep)]["item"]["episode_progress"]
assert p["edition_id"]==edition and p["position_ms"]==800, p
assert c[("episode_queue","queue")]["item"]["episode_queue"]["episode_ids"]==[ep]
assert any(k[0]=="episode_bookmark" for k in c), c.keys()
assert not page["has_more"]
PY
ctl b get '/v1/search?q=fixture&kinds=episode,show' >"$d/search"
python3 -c 'import json,sys;r=json.load(open(sys.argv[1]))["results"];assert {"episode"} <= {x["kind"] for x in r} and any(x["kind"]=="episode" and x["episode"]["title"]=="Fixture three" for x in r),r' "$d/search"
ctl b get /v1/me/home >"$d/home"
python3 -c 'import json,sys;h=json.load(open(sys.argv[1]));c=h["continue_listening"];assert any(x["item"]["kind"]=="episode" and x.get("edition_id")==sys.argv[2] for x in c),c' "$d/home" "$edition"
grep -q "\"edition_id\":\"$edition\"" < <(ctl b get "/v1/episodes/$ep/representations")
ctl b -decode-only resume-episode "$ep"
did=$(python3 -c 'import json,sys;print(json.load(sys.stdin)["device_id"])' <"$d/enrolled-a")
ctl operator delete "/v1/admin/devices/$did" >/dev/null
if ctl a head "/v1/episodes/$ep/audio" 2>/dev/null; then echo "revoked device still authorized" >&2; exit 1; fi
stop
start "$d/config"
python3 - "$d" <<'PY'
import hashlib,json,pathlib,sys,time,sqlite3,shutil
p=pathlib.Path(sys.argv[1])
for i in range(50):
    snaps=sorted((p/"backup").glob("snapshot-*"))
    if len(snaps)>=3: break
    time.sleep(.2)
assert len(snaps)>=3,"fresh recovery snapshot absent"
snap=snaps[-1]
meta=json.loads((snap/"manifest.json").read_text())
assert hashlib.sha256((snap/"neptone.db").read_bytes()).hexdigest()==meta["sha256"]
# Identical fixture bytes from both episodes are stored and backed up once.
assert len(meta["podcast_blobs"])==1
for b in meta["podcast_blobs"]:
    a=snap/"podcast-media"/b["library"]/b["digest"]
    assert hashlib.sha256(a.read_bytes()).hexdigest()==b["digest"]
shutil.copyfile(snap/"neptone.db",p/"restored-state"/"neptone.db")
shutil.copytree(snap/"podcast-media",p/"restored-media",dirs_exist_ok=True)
with sqlite3.connect(p/"restored-state"/"neptone.db") as db:
    assert db.execute("PRAGMA integrity_check").fetchone()==("ok",)
    assert db.execute("SELECT position FROM podcast_progress").fetchone()==(800,)
    assert db.execute("SELECT count(*) FROM devices WHERE active=0").fetchone()==(1,)
PY
stop
rm -r "$d/input/first" "$d/input/second" "$d/input/third" "$d/reports/"*.json
issue operator urn:neptone:operator:recovery recovery
printf '{"uri":"urn:neptone:operator:recovery","fingerprint":"%s","account_id":"operator","role":"operator"}\n' "$(cat "$d/recovery.fp")" >"$d/recover.json"
NEPTONE_CONFIG="$d/restore-config" "$d/bin/api" recover-operator -enrollment "$d/recover.json" -disable-existing
start "$d/restore-config"
if ctl b get /v1/me 2>/dev/null; then echo "restored old device still authorized" >&2; exit 1; fi
issue listener urn:neptone:device:fresh fresh
printf '{"uri":"urn:neptone:device:fresh","fingerprint":"%s","account_id":"listener","role":"listener"}' "$(cat "$d/fresh.fp")" |
  ctl recovery post /v1/admin/devices >/dev/null
printf '{"libraries":["podcasts"]}' | ctl recovery put /v1/admin/accounts/listener/grants >/dev/null
ctl fresh -decode-only resume-episode "$ep"
if ctl a head "/v1/episodes/$ep/audio" 2>/dev/null; then echo "restored revoked device still authorized" >&2; exit 1; fi
printf 'PASS: real podcast-only API, offline MP3 inspection and playback, catch-up and inbox, show/episode images, sync, search and home, two-device rewind/conflict, listener privacy, queue/bookmark, revoked device and restored publisher-dropped audio. No cluster or physical audio tested.\n'
