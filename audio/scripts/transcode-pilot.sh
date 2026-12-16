#!/usr/bin/env bash
# Disposable local integration of transcoding and downloads. Never point this
# script at a real media library.
set -euo pipefail
cd "$(dirname "$0")/../.."
umask 077
export GOFLAGS="${GOFLAGS:--buildvcs=false}"
d=$(mktemp -d)
api_pid=
cleanup() {
  if [[ -n "$api_pid" ]]; then kill "$api_pid" 2>/dev/null || true; wait "$api_pid" || true; fi
  rm -rf "$d"
}
trap cleanup EXIT
mkdir "$d"/{bin,state,backup,exchange,scratch,tls,media,music,cache}
for app in api indexer pki; do go build -o "$d/bin/$app" "./audio/cmd/neptone-$app"; done
go build -o "$d/bin/pilot" ./media/audiotranscode/pilot
# PATH ffmpeg/ffprobe make and analyse the media; the server and indexer run
# NEPTONE_FFMPEG/NEPTONE_FFPROBE (in the Linux toolbox: the production static
# build at /usr/bin), else the PATH tools.
for p in ffmpeg ffprobe python3; do command -v "$p" >/dev/null; done
ffmpeg_bin=${NEPTONE_FFMPEG:-$(python3 -c 'import os,shutil;print(os.path.realpath(shutil.which("ffmpeg")))')}
ffprobe_bin=${NEPTONE_FFPROBE:-$(python3 -c 'import os,shutil;print(os.path.realpath(shutil.which("ffprobe")))')}
encoders=$("$ffmpeg_bin" -hide_banner -encoders 2>/dev/null)
[[ "$encoders" == *libopus* ]] || { echo "$ffmpeg_bin without libopus" >&2; exit 1; }
echo "server ffmpeg: $ffmpeg_bin ($("$ffmpeg_bin" -hide_banner -version | head -1))"
port=$(python3 - <<'PY'
import socket
with socket.socket() as s:
    s.bind(("127.0.0.1",0))
    print(s.getsockname()[1])
PY
)
"$d/bin/pki" ca -role server -dir "$d/server-ca"
"$d/bin/pki" ca -role client -dir "$d/client-ca"
"$d/bin/pki" csr -role server -name localhost -dir "$d/server"
"$d/bin/pki" sign -role server -name localhost -ca "$d/server-ca" -csr "$d/server/request.pem" -out "$d/tls/cert.pem"
cp "$d/server/key.pem" "$d/tls/key.pem"
cp "$d/server-ca/ca.pem" "$d/tls/server-ca.pem"
cp "$d/client-ca/ca.pem" "$d/tls/client-ca.pem"
for name in operator a other; do
  "$d/bin/pki" csr -role client -name "urn:neptone:device:$name" -dir "$d/$name" >"$d/$name.fp"
  "$d/bin/pki" sign -role client -name "urn:neptone:device:$name" -ca "$d/client-ca" -csr "$d/$name/request.pem" -out "$d/$name/cert.pem"
  cp "$d/tls/"*-ca.pem "$d/$name/"
done
printf '{"uri":"urn:neptone:device:operator","fingerprint":"%s","account_id":"operator","role":"operator"}\n' "$(cat "$d/operator.fp")" >"$d/bootstrap.json"
python3 - "$d" "$port" "$ffmpeg_bin" "$ffprobe_bin" <<'PY'
import json,sys,pathlib
d=pathlib.Path(sys.argv[1])
cfg=dict(listen="127.0.0.1:"+sys.argv[2],server_name="localhost",state_dir=str(d/"state"),backup_dir=str(d/"backup"),exchange_dir=str(d/"exchange"),
         tls_dir=str(d/"tls"),scratch_dir=str(d/"scratch"),libraries={"demo":str(d/"media")},library_roots={"demo":{"music":str(d/"music")}},
         ffmpeg=sys.argv[3],backup_interval_seconds=60,
         transcode=dict(cache_dir=str(d/"cache"),cache_max_bytes=256<<20,ffmpeg=sys.argv[3],ffprobe=sys.argv[4],workers=2,live_streams=4))
(d/"config").write_text(json.dumps(cfg))
(d/"init-config").write_text(json.dumps(cfg|dict(bootstrap_file=str(d/"bootstrap.json"))))
PY
NEPTONE_CONFIG="$d/init-config" "$d/bin/api" init
printf 'demo\n' >"$d/media/.neptone-library"
printf 'demo\n' >"$d/music/.neptone-library"
mkdir "$d/media/Pilot Book"
# Track 1: 30 s M4B with chapters, tags and cover; 200 ms tone marks at 5 s and 20 s over faint noise.
cat >"$d/meta.txt" <<'EOF'
;FFMETADATA1
title=Pilot Book
artist=Pilot Narrator
[CHAPTER]
TIMEBASE=1/1000
START=0
END=10000
title=One
[CHAPTER]
TIMEBASE=1/1000
START=10000
END=20000
title=Two
[CHAPTER]
TIMEBASE=1/1000
START=20000
END=30000
title=Three
EOF
tone="aevalsrc='0.5*sin(2*PI*1000*t)*(between(t,5,5.2)+between(t,20,20.2))+0.02*(2*random(0)-1)':s=44100:d=30"
ffmpeg -nostdin -v error -f lavfi -i color=c=blue:s=64x64 -frames:v 1 "$d/cover.png"
ffmpeg -nostdin -v error -f lavfi -i "$tone" -f ffmetadata -i "$d/meta.txt" -i "$d/cover.png" -map 0:a -map 2:v -c:v copy -disposition:v:0 attached_pic \
  -map_metadata 1 -map_chapters 1 -metadata track=1 -c:a aac -b:a 128k -ac 2 -f ipod "$d/media/Pilot Book/01.m4b"
# Track 2: a 20-minute MP3 (one minute repeated) for uncached streaming from deep offsets.
ffmpeg -nostdin -v error -f lavfi -i "aevalsrc='0.02*(2*random(0)-1)':s=44100:d=60" -c:a libmp3lame -b:a 128k -ac 1 -write_xing 0 -id3v2_version 0 "$d/minute.mp3"
for ((i=0;i<20;i++)); do cat "$d/minute.mp3"; done >"$d/media/Pilot Book/02.mp3"
# Music: a 10 s 16-bit FLAC (marks at 2 s and 7 s) and a 10 s 128 kbps MP3 on one album.
mkdir -p "$d/music/Pilot Artist/Pilot Album"
mtone="aevalsrc='0.5*sin(2*PI*1000*t)*(between(t,2,2.2)+between(t,7,7.2))+0.02*(2*random(0)-1)|0.5*sin(2*PI*1000*t)*(between(t,2,2.2)+between(t,7,7.2))+0.02*(2*random(0)-1)':s=44100:d=10"
ffmpeg -nostdin -v error -f lavfi -i "$mtone" -metadata title="Lossless Tone" -metadata artist="Pilot Artist" -metadata album="Pilot Album" -metadata track=1 \
  -c:a flac -sample_fmt s16 "$d/music/Pilot Artist/Pilot Album/01 Lossless Tone.flac"
ffmpeg -nostdin -v error -f lavfi -i "$mtone" -metadata title="Lossy Tone" -metadata artist="Pilot Artist" -metadata album="Pilot Album" -metadata track=2 \
  -c:a libmp3lame -b:a 128k "$d/music/Pilot Artist/Pilot Album/02 Lossy Tone.mp3"
NEPTONE_CONFIG="$d/config" "$d/bin/indexer" -ffprobe "$ffprobe_bin" -ffmpeg "$ffmpeg_bin"
start(){
  NEPTONE_CONFIG="$d/config" "$d/bin/api" serve >"$d/server.log" 2>&1 &
  api_pid=$!
  for ((i=0;i<50;i++)); do
    if NEPTONE_CONFIG="$d/config" "$d/bin/api" probe readiness >/dev/null 2>&1; then return; fi
    if ! kill -0 "$api_pid" 2>/dev/null; then cat "$d/server.log" >&2; return 1; fi
    sleep .2
  done
  cat "$d/server.log" >&2
  return 1
}
stop(){ kill "$api_pid"; wait "$api_pid" || true; api_pid=; }
# req WHO METHOD PATH [pilot flags...]: body on stdout, status and headers in $d/h
req(){ local who=$1 method=$2 path=$3; shift 3; "$d/bin/pilot" -tls "$d/$who" -name localhost -endpoint "127.0.0.1:$port" "$@" "$method" "$path" 2>"$d/h"; }
status(){ sed -n 's/^HTTP //p' "$d/h"; }
hdr(){ sed -n "s/^$1: //p" "$d/h"; }
expect(){ local want=$1 what=$2; if [[ "$(status)" != "$want" ]]; then echo "$what: HTTP $(status), want $want" >&2; cat "$d/h" >&2; exit 1; fi; }
json(){ python3 -c "import json,sys;d=json.load(sys.stdin);print($1)"; }
start
for name in a other; do
  account=listener; [[ "$name" != other ]] || account=other
  printf '{"uri":"urn:neptone:device:%s","fingerprint":"%s","account_id":"%s","role":"listener"}' "$name" "$(cat "$d/$name.fp")" "$account" |
    req operator POST /v1/admin/devices >"$d/enrolled-$name"
  expect 201 "enroll $name"
  printf '{"libraries":["demo"]}' | req operator PUT "/v1/admin/accounts/$account/grants" >/dev/null
done
for ((i=0;i<25;i++)); do
  req a GET '/v1/books?q=Pilot' >"$d/books"
  grep -q 'Pilot' "$d/books" && break
  sleep .2
done
book=$(json 'd["books"][0]["id"]' <"$d/books")
req a GET "/v1/books/$book" >"$d/book"
mapfile -t tracks < <(json '"\n".join(t["id"] for t in d["tracks"])' <"$d/book")
t1=${tracks[0]} t2=${tracks[1]}

# Representations: spoken ladder, Opus in faststart MP4 by default.
req a GET "/v1/books/$book/representations" >"$d/reps"
expect 200 representations
python3 - "$d/reps" <<'PY'
import json,sys
r=json.load(open(sys.argv[1]))
t=r["tracks"][0]["representations"]
assert [x["profile"] for x in t]==["original","64","32","24"],t
assert t[0]["ready"] and t[0]["bytes"] and t[0]["sha256"]==r["tracks"][0]["media_revision"]
for x in t[1:]:
    assert x["codec"]=="opus" and x["container"]=="m4a" and x["mime_type"]=="audio/mp4; codecs=opus" and not x["ready"] and x["bytes"] is None, x
    assert x["url"].endswith("?profile="+x["profile"])
assert {x["profile"] for x in r["totals"]}=={"original","64","32","24"}
PY

# Uncached live stream from 15 s: starts at once, lands on the 20 s mark 5 s in.
req a GET "/v1/tracks/$t1/audio?profile=32&t=15" -o "$d/live.m4a"
expect 200 "live stream"
[[ "$(hdr X-Neptone-Representation-State)" == streaming && "$(hdr X-Neptone-Start-Time)" == 15.000 && "$(hdr Accept-Ranges)" == none ]] || { cat "$d/h" >&2; exit 1; }
[[ -z "$(hdr Content-Length)" && -z "$(hdr Etag)" && "$(hdr X-Neptone-Profile)" == 32 ]] || { cat "$d/h" >&2; exit 1; }
live_ms=$(hdr X-Pilot-First-Byte-Ms)
# Twenty minutes into the long MP3, uncached.
req a GET "/v1/tracks/$t2/audio?profile=24&t=1100" -max 65536 -o "$d/deep.m4a"
expect 200 "deep live stream"
deep_ms=$(hdr X-Pilot-First-Byte-Ms)
(( live_ms < 5000 && deep_ms < 5000 )) || { echo "slow first bytes: $live_ms ms, $deep_ms ms" >&2; exit 1; }
onsets(){ python3 - "$1" <<'PY'
import array,subprocess,sys
pcm=subprocess.run(["ffmpeg","-v","error","-i",sys.argv[1],"-ac","1","-ar","48000","-f","s16le","-"],capture_output=True,check=True).stdout
a=array.array("h");a.frombytes(pcm[:len(pcm)//2*2])
out=[];quiet=0
for i,x in enumerate(a):
    if abs(x)>3276:
        if quiet>=14400: out.append(i/48000)
        quiet=0
    else: quiet+=1
print(" ".join("%.3f"%x for x in out))
PY
}
read -r -a got < <(onsets "$d/live.m4a")
python3 -c 'import sys;g=[float(x) for x in sys.argv[1:]];assert len(g)==1 and abs(g[0]-5)<0.03,g' "${got[@]}"
# A later byte range of an uncached profile is refused until it is cached.
req a GET "/v1/tracks/$t1/audio?profile=64" -H 'Range: bytes=1000-' >"$d/notready"
expect 409 "uncached range"
grep -q representation_not_ready "$d/notready"
[[ -n "$(hdr Retry-After)" ]]

# Download the book at 32 kbps with an Idempotency-Key, replay it, long-poll to ready.
key=$(python3 -c 'import uuid;print(uuid.uuid4())')
printf '{"items":[{"kind":"book","id":"%s","profile":"32"}]}' "$book" | req a POST /v1/me/downloads -H "Idempotency-Key: $key" >"$d/created"
expect 201 "create download"
printf '{"items":[{"kind":"book","id":"%s","profile":"32"}]}' "$book" | req a POST /v1/me/downloads -H "Idempotency-Key: $key" >"$d/replayed"
[[ "$(hdr Idempotent-Replayed)" == true ]] && cmp -s "$d/created" "$d/replayed"
dl=$(json 'd["downloads"][0]["id"]' <"$d/created")
etag=
for ((i=0;i<30;i++)); do
  req a GET "/v1/me/downloads/$dl?wait=10" -H "If-None-Match: ${etag:-\"none\"}" >"$d/dl.new"
  [[ "$(status)" == 304 ]] && continue
  expect 200 "poll download"
  mv "$d/dl.new" "$d/dl"; etag=$(hdr Etag)
  [[ "$(json 'd["state"]' <"$d/dl")" == ready ]] && break
done
[[ "$(json 'd["state"]' <"$d/dl")" == ready ]] || { cat "$d/dl" >&2; exit 1; }
read -r f1 sha1 size1 f2 sha2 < <(json '" ".join([d["files"][0]["file_id"],d["files"][0]["sha256"],str(d["files"][0]["bytes"]),d["files"][1]["file_id"],d["files"][1]["sha256"]])' <"$d/dl")
# Resumable fetch: first part, then the rest with If-Range; the bytes match sha256 and the ETag.
req a GET "/v1/me/downloads/$dl/files/$f1" -H 'Range: bytes=0-19999' -o "$d/part1"
expect 206 "first part"
[[ "$(hdr Etag)" == "\"$sha1\"" ]]
req a GET "/v1/me/downloads/$dl/files/$f1" -H 'Range: bytes=20000-' -H "If-Range: \"$sha1\"" -o "$d/part2"
expect 206 "resumed part"
cat "$d/part1" "$d/part2" >"$d/track1.m4a"
python3 - "$d/track1.m4a" "$sha1" "$size1" <<'PY'
import hashlib,struct,sys
b=open(sys.argv[1],"rb").read()
assert hashlib.sha256(b).hexdigest()==sys.argv[2] and len(b)==int(sys.argv[3])
o=0;order=[]
while o<len(b):
    sz,t=struct.unpack(">I4s",b[o:o+8]);order.append(t.decode());o+=sz
assert order.index("moov")<order.index("mdat"),order
PY
ffprobe -v error -print_format json -show_streams -show_chapters -show_format "$d/track1.m4a" >"$d/probe"
python3 - "$d/probe" <<'PY'
import json,sys
p=json.load(open(sys.argv[1]))
a=[s for s in p["streams"] if s["codec_type"]=="audio"]
assert len(a)==1 and a[0]["codec_name"]=="opus" and a[0]["channels"]==1,a
assert not [s for s in p["streams"] if s["codec_type"]=="video"],"cover art kept"
assert [c["tags"]["title"] for c in p["chapters"]]==["One","Two","Three"],p["chapters"]
assert abs(float(p["format"]["duration"])-30)<0.05,p["format"]["duration"]
assert p["format"]["tags"].get("title")=="Pilot Book",p["format"]["tags"]
PY
read -r -a got < <(onsets "$d/track1.m4a")
python3 -c 'import sys;g=[float(x) for x in sys.argv[1:]];assert len(g)==2 and abs(g[0]-5)<0.01 and abs(g[1]-20)<0.01,g' "${got[@]}"
printf '{"files":[{"file_id":"%s","sha256":"%s"},{"file_id":"%s","sha256":"%s"}]}' "$f1" "$sha1" "$f2" "$sha2" | req a POST "/v1/me/downloads/$dl/confirm" >"$d/confirmed"
expect 200 confirm
[[ "$(json 'all(f["confirmed_at"] for f in d["files"])' <"$d/confirmed")" == True ]]
printf '{"files":[{"file_id":"%s","sha256":"%064d"}]}' "$f1" 0 | req a POST "/v1/me/downloads/$dl/confirm" >/dev/null
expect 409 "wrong digest"
req other GET "/v1/me/downloads/$dl" >/dev/null
expect 404 "other account"
# The cached representation now serves with ranges on the audio route.
req a GET "/v1/tracks/$t1/audio?profile=32" -H 'Range: bytes=100-199' >/dev/null
expect 206 "cached range"
[[ "$(hdr X-Neptone-Representation-State)" == cached && "$(hdr Etag)" == "\"$sha1\"" ]]
req operator GET '/v1/admin/transcodes?state=done' >"$d/admin"
python3 -c 'import json,sys;a=json.load(open(sys.argv[1]));assert a["cache"]["entries"]>=1 and a["jobs"] and a["jobs"][0]["state"]=="done",a' "$d/admin"

# Music: the music ladder on a FLAC, never upscaling an MP3, a live stream,
# and an album download at "flac" (FLAC-in-MP4 by stream copy, the MP3 as
# its original).
for ((i=0;i<25;i++)); do
  req a GET /v1/music/tracks >"$d/mtracks"
  grep -q 'Lossy Tone' "$d/mtracks" && break
  sleep .2
done
read -r mflac mmp3 < <(json '" ".join(next(t["id"] for t in d["tracks"] if t["title"]==n) for n in ("Lossless Tone","Lossy Tone"))' <"$d/mtracks")
req a GET "/v1/music/tracks/$mflac/representations" >"$d/mreps"
expect 200 "music representations"
python3 - "$d/mreps" <<'PY'
import json,sys
r=json.load(open(sys.argv[1]))["representations"]
assert [x["profile"] for x in r]==["original","flac","320","160","96","24"],r
f=r[1]
assert f["codec"]=="flac" and f["container"]=="m4a" and f["mime_type"]=="audio/mp4; codecs=flac" and f["lossless"],f
assert all(x["codec"]=="opus" and x["container"]=="m4a" for x in r[2:]),r
PY
req a GET "/v1/music/tracks/$mmp3/representations" >"$d/mreps2"
[[ "$(json '",".join(x["profile"] for x in d["representations"])' <"$d/mreps2")" == original,96,24 ]] || { cat "$d/mreps2" >&2; exit 1; }
req a GET "/v1/music/tracks/$mmp3/audio?profile=160" >"$d/upscale"
expect 409 "upscaled MP3 profile"
grep -q profile_unavailable "$d/upscale"
req a GET "/v1/music/tracks/$mflac/audio?profile=160&t=1" -o "$d/mlive.m4a"
expect 200 "music live stream"
[[ "$(hdr X-Neptone-Representation-State)" == streaming && "$(hdr X-Neptone-Start-Time)" == 1.000 ]] || { cat "$d/h" >&2; exit 1; }
read -r -a got < <(onsets "$d/mlive.m4a")
python3 -c 'import sys;g=[float(x) for x in sys.argv[1:]];assert len(g)==2 and abs(g[0]-1)<0.03 and abs(g[1]-6)<0.03,g' "${got[@]}"
req a GET /v1/albums >"$d/albums"
album=$(json 'next(a["id"] for a in d["albums"] if a["title"]=="Pilot Album")' <"$d/albums")
printf '{"items":[{"kind":"album","id":"%s","profile":"flac"}]}' "$album" | req a POST /v1/me/downloads -H "Idempotency-Key: $(python3 -c 'import uuid;print(uuid.uuid4())')" >"$d/mcreated"
expect 201 "album download"
mdl=$(json 'd["downloads"][0]["id"]' <"$d/mcreated")
for ((i=0;i<30;i++)); do
  req a GET "/v1/me/downloads/$mdl?wait=10" >"$d/mdl"
  [[ "$(json 'd["state"]' <"$d/mdl")" == ready ]] && break
done
python3 - "$d/mdl" <<'PY'
import json,sys
d=json.load(open(sys.argv[1]))
assert d["state"]=="ready",d
f=d["files"]
assert [(x["profile"],x["codec"],x["container"]) for x in f]==[("flac","flac","m4a"),("original","mp3","mp3")],f
PY
read -r mf1 msha1 < <(json '" ".join([d["files"][0]["file_id"],d["files"][0]["sha256"]])' <"$d/mdl")
req a GET "/v1/me/downloads/$mdl/files/$mf1" -o "$d/lossless.m4a"
expect 200 "FLAC-in-MP4 file"
python3 - "$d/lossless.m4a" "$msha1" <<'PY'
import hashlib,struct,sys
b=open(sys.argv[1],"rb").read()
assert hashlib.sha256(b).hexdigest()==sys.argv[2]
o=0;order=[]
while o<len(b):
    sz,t=struct.unpack(">I4s",b[o:o+8]);order.append(t.decode());o+=sz
assert order.index("moov")<order.index("mdat"),order
PY
pcm(){ ffmpeg -nostdin -v error -i "$1" -map 0:a:0 -c:a pcm_s32le -f md5 -; }
[[ "$(pcm "$d/lossless.m4a")" == "$(pcm "$d/music/Pilot Artist/Pilot Album/01 Lossless Tone.flac")" ]] || { echo "FLAC-in-MP4 samples differ from the source" >&2; exit 1; }

# Restart: the cache survives; then lose it entirely and it is rebuilt.
stop
start
req a GET "/v1/tracks/$t1/audio?profile=32" >/dev/null
expect 200 "cached after restart"
[[ "$(hdr X-Neptone-Representation-State)" == cached ]]
stop
rm -rf "$d/cache"/*
start
req a GET "/v1/me/downloads/$dl" >"$d/after-loss"
expect 200 "download after cache loss"
for ((i=0;i<50;i++)); do
  req a GET "/v1/me/downloads/$dl/files/$f1" -o "$d/again.m4a"
  [[ "$(status)" == 200 ]] && break
  sleep .2
done
expect 200 "file rebuilt after cache loss"
[[ "$(python3 -c 'import hashlib,sys;print(hashlib.sha256(open(sys.argv[1],"rb").read()).hexdigest())' "$d/again.m4a")" == "$sha1" ]]

# Revocation ends access and clears the device's downloads.
did=$(json 'd["device_id"]' <"$d/enrolled-a")
req operator DELETE "/v1/admin/devices/$did" >/dev/null
req a GET "/v1/tracks/$t1/audio?profile=24" >/dev/null
[[ "$(status)" == 403 ]]
req operator GET "/v1/admin/downloads?device=$did" >"$d/held"
[[ "$(json 'len(d["downloads"])' <"$d/held")" == 0 ]]
stop
printf 'PASS: real API with %s: Opus-in-MP4 representations, uncached live streams (first bytes %s ms, %s ms 18 min in) with accurate ?t= seek, 409 for uncached ranges, idempotent download, long poll, byte-exact resumable fetch with faststart/chapters/tags verified, digest-checked confirm, music ladder (never upscaling MP3), music live seek, album download with bit-exact FLAC-in-MP4, restart and cache loss recovery, revocation. No physical audio or iOS client tested.\n' "$ffmpeg_bin" "$live_ms" "$deep_ms"
