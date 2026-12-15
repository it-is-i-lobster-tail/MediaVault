#!/usr/bin/env bash
# Disposable local music integration over the real API, indexer and player.
# Media is generated with ffmpeg (sine tones, solid-colour covers), or copied
# from NEPTONE_MUSIC_FIXTURES=<dir> (open-licensed fixtures only). Never point
# this script at a real media library.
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
fail() { echo "FAIL: $*" >&2; [[ -f "$d/server.log" ]] && tail -20 "$d/server.log" >&2; exit 1; }
mkdir "$d"/{bin,state,backup,exchange,scratch,media,music,tls}
for app in api indexer pki player; do go build -o "$d/bin/$app" "./audio/cmd/neptone-$app"; done
for p in ffmpeg ffprobe python3; do command -v "$p" >/dev/null; done
port=$(python3 -c 'import socket;s=socket.socket();s.bind(("127.0.0.1",0));print(s.getsockname()[1])')
"$d/bin/pki" ca -role server -dir "$d/server-ca"
"$d/bin/pki" ca -role listener -dir "$d/listener-ca"
"$d/bin/pki" ca -role operator -dir "$d/operator-ca"
"$d/bin/pki" csr -role server -name localhost -dir "$d/server"
"$d/bin/pki" sign -role server -name localhost -ca "$d/server-ca" -csr "$d/server/request.pem" -out "$d/tls/cert.pem"
cp "$d/server/key.pem" "$d/tls/key.pem"
for role in server listener operator; do cp "$d/$role-ca/ca.pem" "$d/tls/$role-ca.pem"; done
# Three roots, as in local-pilot.sh: the operator under the operator root,
# listener devices under the listener root.
issue(){ local role=$1 uri=$2 who=$3
  "$d/bin/pki" csr -role "$role" -name "$uri" -dir "$d/$who" >"$d/$who.fp"
  "$d/bin/pki" sign -role "$role" -name "$uri" -ca "$d/$role-ca" -csr "$d/$who/request.pem" -out "$d/$who/cert.pem"
  cp "$d/tls/server-ca.pem" "$d/$who/server-ca.pem"
  cp "$d/$role-ca/ca.pem" "$d/$who/client-ca.pem"
}
issue operator urn:neptone:operator:operator operator
for name in alice bob; do issue listener "urn:neptone:device:$name" "$name"; done
printf '{"uri":"urn:neptone:operator:operator","fingerprint":"%s","account_id":"operator","role":"operator"}\n' "$(cat "$d/operator.fp")" >"$d/bootstrap.json"
# One mixed library: audiobooks at its primary root, music at an extra root.
python3 - "$d" "$port" <<'PY'
import json,sys,pathlib
p=pathlib.Path(sys.argv[1])
cfg={"listen":"127.0.0.1:"+sys.argv[2],"server_name":"localhost","state_dir":str(p/"state"),"backup_dir":str(p/"backup"),"exchange_dir":str(p/"exchange"),
     "tls_dir":str(p/"tls"),"scratch_dir":str(p/"scratch"),"libraries":{"demo":str(p/"media")},"library_roots":{"demo":{"music":str(p/"music")}},"backup_interval_seconds":3600}
(p/"config").write_text(json.dumps(cfg))
cfg["bootstrap_file"]=str(p/"bootstrap.json")
(p/"init-config").write_text(json.dumps(cfg))
PY
NEPTONE_CONFIG="$d/init-config" "$d/bin/api" init
printf 'demo\n' >"$d/media/.neptone-library"
printf 'demo\n' >"$d/music/.neptone-library"
mkdir "$d/media/Fixture Book"
ffmpeg -nostdin -v error -f lavfi -i 'sine=frequency=330:duration=2' -metadata title="Fixture Book" -metadata track=1 -c:a libmp3lame "$d/media/Fixture Book/01.mp3"

tone() { # file codec-args... ; metadata from $meta
  local out=$1; shift
  ffmpeg -nostdin -v error -f lavfi -i "sine=frequency=$((200 + RANDOM % 600)):duration=3" "${meta[@]}" "$@" "$out"
}
if [[ -n "${NEPTONE_MUSIC_FIXTURES:-}" ]]; then
  [[ -d "$NEPTONE_MUSIC_FIXTURES" ]] || fail "NEPTONE_MUSIC_FIXTURES is not a directory"
  cp -R "$NEPTONE_MUSIC_FIXTURES"/. "$d/music/"
  printf 'demo\n' >"$d/music/.neptone-library"
else
  a="$d/music/Tone Artist/Tone Album"
  mkdir -p "$a" "$d/music/Mixed/Tone Mix" "$d/music/Tone Artist/Embedded"
  ffmpeg -nostdin -v error -f lavfi -i 'color=c=teal:s=1500x1500' -frames:v 1 "$a/cover.png"
  common=(-metadata "album=Tone Album" -metadata "artist=Tone Artist" -metadata date=2021 -metadata genre="Electronic;Test")
  meta=("${common[@]}" -metadata title="Flac Tone" -metadata track=1/7); tone "$a/01 Flac Tone.flac" -c:a flac
  meta=("${common[@]}" -metadata title="Mp3 Tone" -metadata track=2/7); tone "$a/02 Mp3 Tone.mp3" -c:a libmp3lame -id3v2_version 4
  meta=("${common[@]}" -metadata title="Aac Tone" -metadata track=3/7); tone "$a/03 Aac Tone.m4a" -c:a aac
  meta=("${common[@]}" -metadata title="Alac Tone" -metadata track=4/7); tone "$a/04 Alac Tone.m4a" -c:a alac
  meta=("${common[@]}" -metadata title="Vorbis Tone" -metadata track=5/7); tone "$a/05 Vorbis Tone.ogg" -c:a libvorbis
  meta=("${common[@]}" -metadata title="Opus Tone" -metadata track=6/7); tone "$a/06 Opus Tone.opus" -c:a libopus
  meta=("${common[@]}" -metadata title="Wav Tone" -metadata track=7/7); tone "$a/07 Wav Tone.wav" -c:a pcm_s16le
  meta=(-metadata "album=Tone Mix" -metadata "artist=First Voice" -metadata title="Mix One"); tone "$d/music/Mixed/Tone Mix/01 Mix One.mp3" -c:a libmp3lame
  meta=(-metadata "album=Tone Mix" -metadata "artist=Second Voice; Guest Voice" -metadata title="Mix Two"); tone "$d/music/Mixed/Tone Mix/02 Mix Two.flac" -c:a flac
  # No tags at all: the folder names the artist, album, number and title.
  meta=(); tone "$d/music/Tone Artist/Embedded/03 Untagged Name.flac" -c:a flac -map_metadata -1
  ffmpeg -nostdin -v error -f lavfi -i 'color=c=orange:s=400x400' -frames:v 1 "$d/scratch/art.png"
  ffmpeg -nostdin -v error -f lavfi -i 'sine=frequency=500:duration=3' -i "$d/scratch/art.png" -map 0:a -map 1:v -c:a libmp3lame -c:v png -disposition:v attached_pic \
    -id3v2_version 3 -metadata album=Embedded -metadata artist="Tone Artist" -metadata title="Embedded Art" -metadata track=1 "$d/music/Tone Artist/Embedded/01 Embedded Art.mp3"
  rm "$d/scratch/art.png"
fi

NEPTONE_CONFIG="$d/config" "$d/bin/indexer" >"$d/indexer.log" 2>&1
grep -q 'kind=music' "$d/indexer.log" || fail "indexer did not scan the music root: $(cat "$d/indexer.log")"
[[ -s "$d/exchange/demo.json" && -s "$d/exchange/demo.music.json" ]] || fail "manifests missing"

serve() {
  NEPTONE_CONFIG="$d/config" "$d/bin/api" serve >"$d/server.log" 2>&1 &
  api_pid=$!
  for ((i=0;i<40;i++)); do
    if NEPTONE_CONFIG="$d/config" "$d/bin/api" probe readiness >/dev/null 2>&1; then return; fi
    kill -0 "$api_pid" 2>/dev/null || fail "api exited"
    sleep .25
  done
  fail "api not ready"
}
restart() { kill "$api_pid"; wait "$api_pid" || true; api_pid=; serve; }
serve
# Every player run is a new TLS connection; the API accepts at most 32 new
# connections a second by default (max_new_connections_per_second), so single
# calls are paced. `player batch -` (below) reuses one connection instead.
ctl(){ local who=$1; shift; sleep 0.05; "$d/bin/player" -tls "$d/$who" -name localhost -endpoint "127.0.0.1:$port" "$@"; }
json(){ python3 -c "import json,sys;d=json.load(sys.stdin);print($1)"; }
for name in alice bob; do
  printf '{"uri":"urn:neptone:device:%s","fingerprint":"%s","account_id":"%s","role":"listener"}\n' "$name" "$(cat "$d/$name.fp")" "$name" | ctl operator post /v1/admin/devices >/dev/null
done
printf '{"libraries":["demo"]}\n' | ctl operator put /v1/admin/accounts/alice/grants >/dev/null
for ((i=0;i<40;i++)); do
  ctl alice get '/v1/music/tracks?limit=100' >"$d/tracks" 2>/dev/null || true
  [[ "$(json 'len(d["tracks"])' <"$d/tracks" 2>/dev/null || echo 0)" -gt 0 ]] && break
  sleep .25
done
ntracks=$(json 'len(d["tracks"])' <"$d/tracks")
nfiles=$(python3 -c 'import json,sys;print(len(json.load(open(sys.argv[1]))["tracks"]))' "$d/exchange/demo.music.json")
[[ "$ntracks" -gt 0 && "$ntracks" -le "$nfiles" ]] || fail "imported $ntracks of $nfiles"
grep -q 'Fixture Book' < <(ctl alice get /v1/books) || fail "audiobook root of the mixed library lost"

# Browse.
ctl alice get /v1/artists >"$d/artists"
ctl alice get /v1/albums >"$d/albums"
ctl alice get /v1/genres >"$d/genres"
album=$(json 'd["albums"][0]["id"]' <"$d/albums")
ctl alice get "/v1/albums/$album" | json 'len(d["tracks"])' >/dev/null
artist=$(json 'd["artists"][0]["id"]' <"$d/artists")
ctl alice get "/v1/artists/$artist" >/dev/null
if [[ -z "${NEPTONE_MUSIC_FIXTURES:-}" ]]; then
  grep -q '"Tone Album"' "$d/albums" || fail "album missing"
  grep -q '"Various Artists"' "$d/albums" || fail "compilation not grouped"
  grep -q '"Guest Voice"' "$d/artists" || fail "multi-artist split missing"
  grep -q '"Untagged Name"' "$d/tracks" || fail "folder fallback missing"
  grep -q '"Electronic"' "$d/genres" || fail "genres missing"
  [[ "$ntracks" -eq 11 ]] || fail "expected 11 tracks, got $ntracks"
  grep -q '"Vorbis Tone"' < <(ctl alice get '/v1/search?q=vorbis') || fail "search"
fi
# Range-play and decode every track.
mapfile -t ids < <(json 'print(*(t["id"] for t in d["tracks"]),sep="\n")' <"$d/tracks" | sed '/^None$/d')
for id in "${ids[@]}"; do ctl alice -decode-only -seek 0.5 play-music "$id" || fail "play $id"; done
# Artwork: every hash in use is served at every size, immutable.
mapfile -t hashes < <(json 'print(*sorted({t["artwork_hash"] for t in d["tracks"] if t["artwork_hash"]}),sep="\n")' <"$d/tracks" | sed '/^None$/d;/^$/d')
for h in "${hashes[@]}"; do
  for s in 1200 600 300 96; do ctl alice get "/v1/artwork/$h?size=$s" >"$d/art.jpg" 2>/dev/null || fail "artwork $h $s"; done
  python3 -c 'import sys;b=open(sys.argv[1],"rb").read();assert b[:2]==b"\xff\xd8"' "$d/art.jpg"
done
if [[ -z "${NEPTONE_MUSIC_FIXTURES:-}" ]]; then [[ ${#hashes[@]} -ge 2 ]] || fail "expected folder and embedded artwork"; fi

# Playlists with an idempotency key.
first=${ids[0]} second=${ids[1]}
key=$(python3 -c 'import uuid;print(uuid.uuid4())')
printf '{"name":"Pilot","track_ids":["%s","%s"]}' "$first" "$second" | ctl alice -idempotency-key "$key" post /v1/me/playlists >"$d/pl" 2>"$d/pl.err" || fail "create playlist: $(cat "$d/pl" "$d/pl.err")"
printf '{"name":"Pilot","track_ids":["%s","%s"]}' "$first" "$second" | ctl alice -idempotency-key "$key" post /v1/me/playlists >"$d/pl2" 2>"$d/pl2.err" || fail "replay: $(cat "$d/pl2" "$d/pl2.err")"
grep -q 'Idempotent-Replayed: true' "$d/pl2.err" || fail "no idempotent replay"
cmp -s "$d/pl" "$d/pl2" || fail "replay differs"
[[ "$(ctl alice get /v1/me/playlists | json 'len(d["playlists"])')" -eq 1 ]] || fail "duplicate playlist"
pl=$(json 'd["id"]' <"$d/pl")
rev=$(json 'd["revision"]' <"$d/pl")
if printf '{"track_ids":["%s"]}' "$first" | ctl alice -if-match "\"$(python3 -c 'import uuid;print(uuid.uuid4().hex)')\"" post "/v1/me/playlists/$pl/items" >"$d/stale" 2>/dev/null; then fail "stale playlist write accepted"; fi
grep -q stale_revision "$d/stale"
printf '{"track_ids":["%s"],"index":0}' "$second" | ctl alice -if-match "\"$rev\"" post "/v1/me/playlists/$pl/items" >/dev/null 2>&1
ctl alice put "/v1/me/favourites/music_track/$first" </dev/null >/dev/null
printf '{"rating":5}' | ctl alice put "/v1/me/ratings/music_track/$first" >/dev/null
printf '{"track_ids":["%s","%s"],"current_index":0,"position_ms":1200,"shuffle":false,"repeat":"all","context":{"kind":"playlist","id":"%s"}}' "$first" "$second" "$pl" |
  ctl alice -create put /v1/me/music-queue >/dev/null 2>&1
ctl alice get /v1/sync >"$d/sync0"
cursor=$(json 'd["next_cursor"]' <"$d/sync0")

# A rename keeps the logical track, so the playlist still names it.
if [[ -z "${NEPTONE_MUSIC_FIXTURES:-}" ]]; then
  path=$(python3 -c 'import json,sys;m=json.load(open(sys.argv[1]));print(next(t["path"] for t in m["tracks"] if t["title"]=="Wav Tone"))' "$d/exchange/demo.music.json")
  wav=$(json 'next(t["id"] for t in d["tracks"] if t["title"]=="Wav Tone")' <"$d/tracks")
  printf '{"track_ids":["%s"]}' "$wav" | ctl alice -if-match "$(ctl alice get "/v1/me/playlists/$pl" 2>&1 >/dev/null | sed -n 's/^ETag: //p')" post "/v1/me/playlists/$pl/items" >/dev/null 2>&1
  mv "$d/music/$path" "$d/music/Tone Artist/Tone Album/07 Wav Tone (renamed).wav"
  NEPTONE_CONFIG="$d/config" "$d/bin/indexer" >/dev/null 2>&1
  restart
  grep -q '"available":true' < <(ctl alice get "/v1/music/tracks/$wav") || fail "renamed track lost its identity"
  grep -q "\"track_id\":\"$wav\",\"added_at\":\"[^\"]*\",\"available\":true" < <(ctl alice get "/v1/me/playlists/$pl") || fail "playlist entry not available after rename"
  ctl alice -decode-only play-music "$wav"
  grep -q "\"id\":\"$wav\"" < <(ctl alice get "/v1/sync?cursor=$cursor") || fail "rename not in change feed"
fi

# A second account sees nothing until granted; revocation removes it again.
[[ "$(ctl bob get /v1/albums | json 'len(d["albums"])')" -eq 0 ]] || fail "ungranted account sees albums"
if ctl bob get "/v1/music/tracks/$first" >"$d/bob.out" 2>/dev/null; then fail "ungranted track visible"; fi
grep -q '"not_found"' "$d/bob.out"
if ctl bob get "/v1/me/playlists/$pl" >/dev/null 2>&1; then fail "foreign playlist visible"; fi
[[ "$(ctl bob get '/v1/search?q=tone' | json 'len(d["results"])')" -eq 0 ]] || fail "ungranted search hits"
bobcur=$(ctl bob get /v1/sync | json 'd["next_cursor"]')
printf '{"libraries":["demo"]}\n' | ctl operator put /v1/admin/accounts/bob/grants >/dev/null
ctl bob get "/v1/sync?cursor=$bobcur&limit=500" >"$d/bobsync"
grep -q '"access_granted"' "$d/bobsync" || fail "grant not in change feed"
bobcur=$(json 'd["next_cursor"]' <"$d/bobsync")
ctl bob -decode-only play-music "$first"
printf '{"libraries":[]}\n' | ctl operator put /v1/admin/accounts/bob/grants >/dev/null
if ctl bob get "/v1/music/tracks/$first/audio" >/dev/null 2>&1; then fail "revoked account streamed"; fi
grep -q '"access_revoked"' < <(ctl bob get "/v1/sync?cursor=$bobcur&limit=500") || fail "revocation not in change feed"
python3 -c 'import json,sys,uuid,datetime;print(json.dumps({"plays":[{"play_id":str(uuid.uuid4()),"kind":"music_track","item_id":sys.argv[1],"started_at":datetime.datetime.now(datetime.UTC).strftime("%Y-%m-%dT%H:%M:%SZ"),"played_ms":2000,"completed":True,"profile":"original","source":"stream"}]}))' "$first" >"$d/plays"
grep -q '"accepted":1' < <(ctl alice post /v1/me/plays <"$d/plays") || fail "plays"
ctl alice get /v1/me/home >"$d/home"
python3 -c 'import json,sys;h=json.load(open(sys.argv[1]));c=h["continue_listening"];assert c and c[0]["track_id"]==sys.argv[2] and c[0]["position_ms"]==1200,c;assert any(i["track"]["id"]==sys.argv[2] for i in h["recently_played"])' "$d/home" "$first" || fail "home: $(cat "$d/home")"
grep -q '"kind":"playlist"' < <(ctl alice get '/v1/search?q=pilot&kinds=playlist') || fail "playlist search"
ctl operator get /v1/admin/scans >"$d/scans"
python3 -c 'import json,sys;s=json.load(open(sys.argv[1]))["scans"];assert any(x["library_id"]=="demo" and x["root"]=="additional" and x["media_kind"]=="music" and x["files"]>0 and x["file_errors"]==0 for x in s),s' "$d/scans" || fail "admin scans: $(cat "$d/scans")"
# Scripts reuse one connection with `batch -` instead of pacing new ones.
for ((i=0;i<60;i++)); do printf '{"method":"GET","path":"/v1/music/tracks/%s"}\n' "$first"; done >"$d/batch.in"
"$d/bin/player" -tls "$d/alice" -name localhost -endpoint "127.0.0.1:$port" batch - <"$d/batch.in" >"$d/batch.out" || fail "batch"
[[ "$(grep -c '"status":200' "$d/batch.out")" -eq 60 ]] || fail "batch: $(head -3 "$d/batch.out")"
ctl operator get /v1/admin/libraries/demo/unmatched >/dev/null
restart
ctl alice get "/v1/me/playlists/$pl" >/dev/null
set_name="synthetic set: FLAC, MP3, AAC, ALAC, Vorbis, Opus, WAV"
[[ -n "${NEPTONE_MUSIC_FIXTURES:-}" ]] && set_name="fixtures from $NEPTONE_MUSIC_FIXTURES"
printf 'PASS: mixed library (audiobook + music roots) over the real API and player: %s tracks range-played and decoded (%s); artwork at every size; playlists, idempotent replay, stale-write refusal, favourites, ratings, queue, continue listening, playlist search, admin scans of the music root, batch over one connection, rename identity, change feed, grant and revocation isolation.\n' "$ntracks" "$set_name"
