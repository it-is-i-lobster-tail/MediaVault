#!/usr/bin/env bash
# Strict-mTLS checks against the running dev stack, from inside the compose
# network (compose `smoke` service, neptone-devtools image).
#   smoke.sh provision          bind test-a/test-b (listener root, signed
#                               offline) to account "listener", grant every
#                               configured library (idempotent)
#   smoke.sh check              audiobooks, podcasts, music, transcoding and
#                               downloads, enrollment
#                               lifecycle, handshake refusals on both listeners
#   smoke.sh enroll-code ACCOUNT DEVICE
#                               create ACCOUNT if needed (listener role, all
#                               libraries granted) and an enrollment for DEVICE;
#                               prints the neptone://enroll?... payload
#   smoke.sh enroll-test        redeem -> /v1/me -> renewal -> revoke
# Host-side bundles and the refusal test binary come from ${NEPTONE_DEV_OUT}
# mounted read-only at /out.
set -euo pipefail
name=${NEPTONE_SERVER_NAME:-localhost}
ip=$(getent hosts api | awk '{print $1; exit}')
[[ -n $ip ]] || { echo "cannot resolve api on the compose network" >&2; exit 1; }
endpoint=$ip:8443
enroll_endpoint=$ip:8444
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
libraries='["books-main","mixed","music-main","podcasts"]'

# The main listener limits new connections per second; pace single calls.
target() {
  if [[ $1 == operator ]]; then echo "$ip:${NEPTONE_OPERATOR_PORT:-8443}"; else echo "$endpoint"; fi
}
ctl() { local who=$1; shift; sleep 0.05; neptone-player -tls "/out/devices/$who" -name "$name" -endpoint "$(target "$who")" "$@"; }
ctl_dir() { local dir=$1; shift; sleep 0.05; neptone-player -tls "$dir" -name "$name" -endpoint "$endpoint" "$@"; }
json() { python3 -I -c "import json,sys; d=json.load(open(sys.argv[1])); print($1)" "$2"; }
ok() { printf 'smoke: ok  %s\n' "$*"; }
die() { printf 'smoke: FAIL %s\n' "$*" >&2; exit 1; }
uuid() { python3 -I -c 'import uuid; print(uuid.uuid4())'; }

provision() {
  local d out
  for d in test-a test-b; do
    out=$work/enroll-$d
    if printf '{"uri":"urn:neptone:device:%s","fingerprint":"%s","account_id":"listener","role":"listener"}' \
      "$d" "$(cat "/out/devices/$d/fingerprint")" | ctl operator post /v1/admin/devices >"$out" 2>"$out.err"; then
      ok "bound urn:neptone:device:$d (listener root, account listener)"
    elif grep -q device_already_registered "$out"; then
      ok "urn:neptone:device:$d already bound"
    else
      cat "$out" "$out.err" >&2; return 1
    fi
  done
  printf '{"libraries":%s}' "$libraries" | ctl operator put /v1/admin/accounts/listener/grants >/dev/null
  ok "granted $libraries to account listener"
}

wait_for() { # description path python-predicate
  local i
  for ((i = 0; i < 90; i++)); do
    if ctl test-a get "$2" >"$work/poll" 2>/dev/null && [[ "$(json "$3" "$work/poll")" == True ]]; then return 0; fi
    sleep 2
  done
  echo "timed out waiting for $1" >&2
  cat "$work/poll" >&2 || true
  return 1
}

# ------------------------------------------------------------- audiobooks --
books() {
  wait_for "catalog import" /v1/books 'len(d["books"])>0'
  ok "catalog has $(json 'len(d["books"])' "$work/poll") book(s) on the first page"
  cp "$work/poll" "$work/books"
  local b
  for b in $(json '" ".join(x["id"] for x in d["books"][:40])' "$work/books"); do
    ctl test-a get "/v1/books/$b" >"$work/book-$b"
  done
  read -r track ms title < <(python3 -I - "$work" <<'PY'
import glob, json, sys
best = None
for p in glob.glob(sys.argv[1] + "/book-*"):
    b = json.load(open(p))
    for t in b.get("tracks", []):
        if t.get("available") and (best is None or t["duration_ms"] < best[1]):
            best = (t["id"], t["duration_ms"], b["title"].replace(" ", "_"))
print(*best)
PY
)
  # Ranged fetch (4 MiB Range requests, strong ETag), whole-file digest
  # check, then local decode from a seek point.
  ctl test-a -decode-only -seek 0.5 play "$track"
  ok "audiobook ranged fetch + SHA-256 ETag verification + decode: $track ($title, ${ms} ms)"
  read -r long _ < <(python3 -I - "$work" <<'PY'
import glob, json, sys
for p in glob.glob(sys.argv[1] + "/book-*"):
    b = json.load(open(p))
    if b["title"] == "Long Seek Test":
        print(b["tracks"][0]["id"], b["tracks"][0]["duration_ms"]); break
else:
    print("-", 0)
PY
)
  if [[ $long != - ]]; then
    ctl test-a -decode-only -seek 7000 play "$long"
    ok "long-seek fixture decoded from 7000 s"
  fi
  python3 -I -c 'import glob,json,sys; assert any(json.load(open(p)).get("library_id")=="mixed" for p in glob.glob(sys.argv[1]+"/book-*")) or any(b.get("library_id")=="mixed" for b in json.load(open(sys.argv[1]+"/books"))["books"])' "$work" \
    || die "no audiobook from the mixed library's primary root"
  ok "mixed library: audiobook primary root imported"
}

# --------------------------------------------------------------- podcasts --
podcasts() {
  wait_for "podcast import" /v1/shows 'len(d["shows"])>0'
  local show
  show=$(json 'd["shows"][0]["id"]' "$work/poll")
  ctl test-a get "/v1/shows/$show/episodes" >"$work/eps"
  ok "show $(json 'd["shows"][0]["title"]' "$work/poll") has $(json 'len(d["episodes"])' "$work/eps") episode(s)"
  ctl test-a -decode-only -seek 1 play-episode "$(json 'd["episodes"][-1]["id"]' "$work/eps")"
  ok "podcast episode ranged fetch + decode"
}

# ------------------------------------------------------------------ music --
all_pages() { # who path key out
  local cursor="" sep page=0
  python3 -I -c 'import json,sys; json.dump([],open(sys.argv[1],"w"))' "$4"
  while :; do
    sep='?'; [[ $2 == *\?* ]] && sep='&'
    ctl "$1" get "$2${sep}limit=100${cursor:+&cursor=$cursor}" >"$work/page" 2>/dev/null
    python3 -I -c 'import json,sys; a=json.load(open(sys.argv[1])); a+=json.load(open(sys.argv[2]))[sys.argv[3]]; json.dump(a,open(sys.argv[1],"w"))' "$4" "$work/page" "$3"
    cursor=$(json 'd["next_cursor"]' "$work/page")
    [[ -n $cursor && $((++page)) -lt 50 ]] || break
  done
}

music() {
  wait_for "music import" '/v1/music/tracks?limit=1' 'len(d["tracks"])>0'
  all_pages test-a /v1/music/tracks tracks "$work/tracks.json"
  all_pages test-a /v1/albums albums "$work/albums.json"
  all_pages test-a /v1/artists artists "$work/artists.json"
  ctl test-a get /v1/genres >"$work/genres" 2>/dev/null
  python3 -I - "$work" <<'PY' || die "music catalog"
import json, sys, collections
w = sys.argv[1]
t = json.load(open(w + "/tracks.json")); al = json.load(open(w + "/albums.json")); ar = json.load(open(w + "/artists.json"))
libs = collections.Counter(x["library_id"] for x in t)
assert libs.get("music-main"), libs
assert libs.get("mixed"), ("mixed library's music root not imported", libs)
art = sum(1 for x in t if x["artwork_hash"])
print("smoke: ok  music: %d tracks (%s), %d albums, %d artists, %d genres, artwork on %d/%d tracks"
      % (len(t), ", ".join("%s=%d" % kv for kv in sorted(libs.items())), len(al), len(ar), len(json.load(open(w + "/genres"))["genres"]), art, len(t)))
PY
  local album artist
  for album in $(json '" ".join(a["id"] for a in d)' "$work/albums.json"); do
    ctl test-a get "/v1/albums/$album" >"$work/album-$album" 2>/dev/null
  done
  artist=$(json 'd[0]["id"]' "$work/artists.json")
  ctl test-a get "/v1/artists/$artist" >/dev/null 2>&1
  ok "browse: every album detail, artist detail, genres"

  # Every codec: one explicit Range request (206) and a full ranged fetch +
  # ETag digest + decode from 0.5 s.
  local codec id
  : >"$work/range.in"
  while read -r codec id; do
    printf '{"method":"GET","path":"/v1/music/tracks/%s/audio","headers":{"Range":"bytes=0-4095"}}\n' "$id" >>"$work/range.in"
    ctl test-a -decode-only -seek 0.5 play-music "$id" >/dev/null || die "play-music $codec $id"
    ok "music $codec: ranged fetch + ETag digest + decode ($id)"
  done < <(python3 -I -c '
import json,sys
seen={}
for x in json.load(open(sys.argv[1])):
    if x["available"]: seen.setdefault(x["codec"], x["id"])
for c in sorted(seen): print(c, seen[c])' "$work/tracks.json")
  ctl test-a batch - <"$work/range.in" >"$work/range.out"
  python3 -I -c '
import json,sys
r=[json.loads(l) for l in open(sys.argv[1])]
assert r and all(x["status"]==206 and x.get("body_bytes")==4096 for x in r), r' "$work/range.out" || die "Range requests: $(cat "$work/range.out")"
  ok "Range: bytes=0-4095 -> 206 with 4096 bytes for $(wc -l <"$work/range.out") codecs"

  # Artwork: every hash in use at 300 px, one hash at every size.
  local h s n=0
  for h in $(json '" ".join(sorted({x["artwork_hash"] for x in d if x["artwork_hash"]}))' "$work/tracks.json"); do
    ctl test-a get "/v1/artwork/$h?size=300" >"$work/art.jpg" 2>/dev/null || die "artwork $h"
    python3 -I -c 'import sys; assert open(sys.argv[1],"rb").read(2)==b"\xff\xd8"' "$work/art.jpg" || die "artwork $h not JPEG"
    ((++n))
    if ((n == 1)); then
      for s in 1200 600 96; do ctl test-a get "/v1/artwork/$h?size=$s" >"$work/art.jpg" 2>/dev/null || die "artwork $h $s"; done
    fi
  done
  ((n > 0)) || die "no artwork served"
  ok "artwork: $n distinct image(s) served as JPEG (all sizes for the first)"

  # Search.
  local q
  q=$(python3 -I -c 'import json,sys; print(json.load(open(sys.argv[1]))[0]["title"].split()[0])' "$work/albums.json")
  ctl test-a get "/v1/search?q=$(python3 -I -c 'import sys,urllib.parse; print(urllib.parse.quote(sys.argv[1]))' "$q")" >"$work/search" 2>/dev/null
  python3 -I -c 'import json,sys; r=json.load(open(sys.argv[1]))["results"]; assert any(x["kind"] in ("album","music_track","artist") for x in r), r' "$work/search" || die "search for $q"
  ok "search q=$q -> $(json 'len(d["results"])' "$work/search") result(s)"

  # Sync: full snapshot, then incremental from its cursor.
  ctl test-a get '/v1/sync?limit=500' >"$work/sync" 2>/dev/null
  python3 -I -c 'import json,sys; s=json.load(open(sys.argv[1])); assert s["full_snapshot"] and s["changes"], s.get("full_snapshot")' "$work/sync" || die "sync snapshot"
  local cur
  cur=$(json 'd["next_cursor"]' "$work/sync")
  ctl test-a get "/v1/sync?cursor=$cur&limit=500" >"$work/sync2" 2>/dev/null
  ok "sync: snapshot of $(json 'len(d["changes"])' "$work/sync") change(s), incremental page $(json 'len(d["changes"])' "$work/sync2")"

  # Playlists: idempotent create, If-Match add, stale write refused, delete.
  local first second key pl rev
  read -r first second < <(json '" ".join(x["id"] for x in d[:2])' "$work/tracks.json")
  key=$(uuid)
  printf '{"name":"Smoke %s","track_ids":["%s","%s"]}' "$key" "$first" "$second" | ctl test-a -idempotency-key "$key" post /v1/me/playlists >"$work/pl" 2>/dev/null
  printf '{"name":"Smoke %s","track_ids":["%s","%s"]}' "$key" "$first" "$second" | ctl test-a -idempotency-key "$key" post /v1/me/playlists >"$work/pl2" 2>"$work/pl2.err"
  grep -q 'Idempotent-Replayed: true' "$work/pl2.err" || die "playlist create not replayed"
  pl=$(json 'd["id"]' "$work/pl"); rev=$(json 'd["revision"]' "$work/pl")
  if printf '{"track_ids":["%s"]}' "$first" | ctl test-a -if-match "\"$(uuid | tr -d -)\"" post "/v1/me/playlists/$pl/items" >"$work/stale" 2>/dev/null; then die "stale playlist write accepted"; fi
  grep -q stale_revision "$work/stale" || die "stale write: $(cat "$work/stale")"
  printf '{"track_ids":["%s"],"index":0}' "$second" | ctl test-a -if-match "\"$rev\"" post "/v1/me/playlists/$pl/items" >"$work/pl3" 2>/dev/null
  [[ "$(json 'len(d["entries"])' "$work/pl3")" -eq 3 ]] || die "playlist add: $(cat "$work/pl3")"
  ctl test-a -if-match "\"$(json 'd["revision"]' "$work/pl3")\"" delete "/v1/me/playlists/$pl" >"$work/pldel" 2>&1 || die "playlist delete: $(cat "$work/pldel")"
  if ctl test-a get "/v1/me/playlists/$pl" >/dev/null 2>&1; then die "deleted playlist still visible"; fi
  ok "playlists: idempotent create (replayed), If-Match add, 412 stale_revision, delete"

}

# ------------------------------------------------------------ transcoding --
# neptone-http (media/audiotranscode/pilot) sends arbitrary headers and prints
# "HTTP <status>" and the response headers to stderr.
http() { local who=$1; shift; sleep 0.05; neptone-http -tls "/out/devices/$who" -name "$name" -endpoint "$(target "$who")" "$@" 2>"$work/h"; }
status() { sed -n 's/^HTTP //p' "$work/h"; }
hdr() { sed -n "s/^$1: //p" "$work/h"; }
expect() { [[ "$(status)" == "$1" ]] || { cat "$work/h" >&2; die "$2: HTTP $(status), want $1"; }; }
sha() { sha256sum "$1" | awk '{print $1}'; }

transcode() {
  http test-a get /v1/me >"$work/me-t"
  expect 200 "GET /v1/me"
  python3 -I -c '
import json,sys
m=json.load(open(sys.argv[1])); t=m["transcoding"]
assert t and t["lossy_codec"]=="opus-mp4" and t["lossless_codec"]=="flac-mp4" and t["live_streaming"], t
assert t["profiles"]["music"]==["original","flac","320","160","96","24"] and t["profiles"]["audiobook"]==["original","64","32","24"], t
assert "transcoding" in m["features"] and "live_transcoding" in m["features"], m["features"]' "$work/me-t" || die "/v1/me transcoding: $(cat "$work/me-t")"
  ok "GET /v1/me: Opus-in-MP4 + FLAC-in-MP4, music and spoken ladders, live transcoding"

  # Representations for a music track (a FLAC), a book and an episode.
  local flac album book episode
  read -r flac album < <(python3 -I -c '
import json,sys
t=[x for x in json.load(open(sys.argv[1])) if x["available"] and x["codec"]=="flac" and x["duration_ms"]>=3000]
print(t[0]["id"], t[0]["album"]["id"])' "$work/tracks.json") || die "no FLAC track to transcode"
  http test-a get "/v1/music/tracks/$flac/representations" >"$work/reps-m"
  expect 200 "music representations"
  python3 -I -c '
import json,sys
r=json.load(open(sys.argv[1]))["representations"]
assert [x["profile"] for x in r]==["original","flac","320","160","96","24"], r
assert r[1]["codec"]=="flac" and r[1]["container"]=="m4a" and all(x["codec"]=="opus" and x["container"]=="m4a" for x in r[2:]), r' "$work/reps-m" || die "music representations: $(cat "$work/reps-m")"
  book=$(json 'd["books"][0]["id"]' "$work/books")
  http test-a get "/v1/books/$book/representations" >"$work/reps-b"
  expect 200 "book representations"
  python3 -I -c '
import json,sys
b=json.load(open(sys.argv[1]))
for t in b["tracks"]:
    p=[x["profile"] for x in t["representations"]]
    assert p[0]=="original" and set(p)<= {"original","64","32","24"}, p' "$work/reps-b" || die "book representations: $(cat "$work/reps-b")"
  episode=$(json 'd["episodes"][-1]["id"]' "$work/eps")
  http test-a get "/v1/episodes/$episode/representations" >"$work/reps-e"
  expect 200 "episode representations"
  python3 -I -c '
import json,sys
p=[x["profile"] for x in json.load(open(sys.argv[1]))["representations"]]
assert p[0]=="original" and set(p)<= {"original","64","32","24"}, p' "$work/reps-e" || die "episode representations: $(cat "$work/reps-e")"
  ok "representations: music $flac ($(json '",".join(x["profile"] for x in d["representations"])' "$work/reps-m")), book, episode ($(json '",".join(x["profile"] for x in d["representations"])' "$work/reps-e"))"

  # Uncached live stream from 1 s: no length, no ETag, decodable.
  http test-a -o "$work/live.m4a" get "/v1/music/tracks/$flac/audio?profile=160&t=1"
  expect 200 "live stream"
  [[ "$(hdr X-Neptone-Representation-State)" == streaming && "$(hdr X-Neptone-Start-Time)" == 1.000 && "$(hdr Accept-Ranges)" == none && -z "$(hdr Etag)" ]] \
    || { cat "$work/h" >&2; die "live stream headers"; }
  ffmpeg -nostdin -v error -i "$work/live.m4a" -f null - || die "live stream does not decode"
  ok "live stream ?profile=160&t=1: streaming from 1.000 s, first bytes after $(hdr X-Pilot-First-Byte-Ms) ms, decodes"

  # A full request starts the cache fill; once ready, ranges come from the cache.
  http test-a -o /dev/null get "/v1/music/tracks/$flac/audio?profile=96"
  local i
  for ((i = 0; i < 60; i++)); do
    http test-a get "/v1/music/tracks/$flac/representations" >"$work/reps-m"
    [[ "$(json 'next(x["ready"] for x in d["representations"] if x["profile"]=="96")' "$work/reps-m")" == True ]] && break
    sleep 1
  done
  http test-a -o "$work/range" -H 'Range: bytes=0-1023' get "/v1/music/tracks/$flac/audio?profile=96"
  expect 206 "cached range"
  [[ "$(hdr X-Neptone-Representation-State)" == cached && "$(hdr Content-Range)" == "bytes 0-1023/"* && $(stat -c %s "$work/range") -eq 1024 ]] \
    || { cat "$work/h" >&2; die "cached range headers"; }
  [[ "$(hdr Etag)" == "\"$(json 'next(x["sha256"] for x in d["representations"] if x["profile"]=="96")' "$work/reps-m")\"" ]] || die "cached ETag is not the representation sha256"
  ok "cached profile 96: 206 $(hdr Content-Range), ETag = representation sha256"

  # Album download at 96 through to a digest-checked confirm, then delete.
  local key dl files body
  key=$(uuid)
  printf '{"items":[{"kind":"album","id":"%s","profile":"96"}]}' "$album" | http test-a -H "Idempotency-Key: $key" post /v1/me/downloads >"$work/dl"
  expect 201 "create album download"
  printf '{"items":[{"kind":"album","id":"%s","profile":"96"}]}' "$album" | http test-a -H "Idempotency-Key: $key" post /v1/me/downloads >"$work/dl2"
  [[ "$(hdr Idempotent-Replayed)" == true ]] || die "download create not replayed"
  dl=$(json 'd["downloads"][0]["id"]' "$work/dl")
  local etag='"none"'
  for ((i = 0; i < 60; i++)); do
    http test-a -H "If-None-Match: $etag" get "/v1/me/downloads/$dl?wait=10" >"$work/dl.new"
    [[ "$(status)" == 304 ]] && continue
    expect 200 "poll download"
    mv "$work/dl.new" "$work/dl"; etag=$(hdr Etag)
    [[ "$(json 'd["state"]' "$work/dl")" =~ ^(ready|failed|stale)$ ]] && break
  done
  [[ "$(json 'd["state"]' "$work/dl")" == ready ]] || die "album download: $(cat "$work/dl")"
  files=$(json '" ".join(f["file_id"]+"="+f["sha256"] for f in d["files"])' "$work/dl")
  body='{"files":['
  local f id digest n=0
  for f in $files; do
    IFS='=' read -r id digest <<<"$f"
    http test-a -o "$work/file" get "/v1/me/downloads/$dl/files/$id"
    expect 200 "download file $id"
    [[ "$(sha "$work/file")" == "$digest" && "$(hdr Etag)" == "\"$digest\"" ]] || die "file $id digest mismatch"
    ((n++ == 0)) || body+=','
    body+="{\"file_id\":\"$id\",\"sha256\":\"$digest\"}"
  done
  body+=']}'
  printf '{"files":[{"file_id":"%s","sha256":"%064d"}]}' "${files%%=*}" 0 | http test-a post "/v1/me/downloads/$dl/confirm" >/dev/null
  expect 409 "confirm with a wrong digest"
  printf '%s' "$body" | http test-a post "/v1/me/downloads/$dl/confirm" >"$work/confirmed"
  expect 200 "confirm"
  [[ "$(json 'all(f["confirmed_at"] for f in d["files"])' "$work/confirmed")" == True ]] || die "confirm: $(cat "$work/confirmed")"
  ok "album download at 96: $n file(s) ($(json '",".join(sorted({f["profile"] for f in d["files"]}))' "$work/dl")) fetched, SHA-256 = ETag, wrong digest 409, confirm 200"
  http operator get /v1/admin/transcodes >"$work/admin-t"
  expect 200 "admin transcodes"
  [[ "$(json 'd["encoder"]["available"] and d["cache"]["entries"]>0' "$work/admin-t")" == True ]] || die "admin transcodes: $(cat "$work/admin-t")"
  http test-a -H "Idempotency-Key: $(uuid)" delete "/v1/me/downloads/$dl" >/dev/null
  expect 204 "delete download"
  ok "admin transcodes: encoder $(json 'd["encoder"]["version"]' "$work/admin-t"), $(json 'd["cache"]["entries"]' "$work/admin-t") cache entries; download deleted"
}

# ------------------------------------------------------------- enrollment --
ensure_account() { # id
  local out=$work/acct
  if printf '{"id":"%s","display_name":"%s"}' "$1" "$1" | ctl operator post /v1/admin/accounts >"$out" 2>/dev/null; then
    echo "created listener account $1" >&2
  elif ! grep -q account_exists "$out"; then
    cat "$out" >&2; return 1
  fi
  printf '{"libraries":%s}' "$libraries" | ctl operator put "/v1/admin/accounts/$1/grants" >/dev/null
}

new_code() { # account device-label -> prints qr payload
  ensure_account "$1"
  printf '{"account_id":"%s","device_label":"%s"}' "$1" "$2" | ctl operator post /v1/admin/enrollments >"$work/enr" 2>/dev/null \
    || { cat "$work/enr" >&2; return 1; }
  json 'd["qr_payload"]' "$work/enr"
}

enroll_code() {
  local account=${1:?usage: enroll-code ACCOUNT DEVICE} device=${2:?usage: enroll-code ACCOUNT DEVICE}
  new_code "$account" "$device" >"$work/qr"
  echo "enrollment for urn:neptone:device:$device (account $account), expires $(date -u -d "@$(json 'd["expires_at"]' "$work/enr")" +%FT%TZ):" >&2
  cat "$work/qr"
}

enroll_test() {
  local label qr r1=$work/redeemed r2=$work/renewed dev
  label=e2e-$(date +%s)-$((RANDOM % 1000))
  qr=$(new_code e2e "$label")
  [[ $qr == "neptone://enroll?v=1&n=$name&e="* ]] || die "unexpected QR payload $qr"
  ok "enrollment code for urn:neptone:device:$label (payload ${#qr} bytes)"
  neptone-pki redeem -qr "$qr" -dir "$r1" -connect "$enroll_endpoint" -client-ca /out/listener-ca.pem >/dev/null
  [[ "$(grep -c 'BEGIN CERTIFICATE' "$r1/cert.pem")" -eq 2 ]] || die "redeemed chain is not leaf + intermediate"
  ok "redeemed over the enrollment listener (pinned server root, leaf + issuing intermediate)"
  # Same code, different key: refused.
  if neptone-pki redeem -qr "$qr" -dir "$work/again" -connect "$enroll_endpoint" >"$work/again.out" 2>&1; then die "consumed code redeemed with a new key"; fi
  grep -q enrollment_refused "$work/again.out" || die "consumed code: $(cat "$work/again.out")"
  ok "consumed code with a different key -> 403 enrollment_refused"
  ctl_dir "$r1" get /v1/me >"$work/me" 2>/dev/null
  python3 -I -c '
import json,sys
m=json.load(open(sys.argv[1]))
assert m["role"]=="listener" and m["device"]["uri"]=="urn:neptone:device:"+sys.argv[2] and m["device"]["source"]=="enrollment", m
assert m["certificate"]["renewal_available"] and "certificate_renewal" in m["features"], m
assert sorted(g["library_id"] for g in m["grants"])==sorted(json.loads(sys.argv[3])), m["grants"]' "$work/me" "$label" "$libraries" || die "/v1/me: $(cat "$work/me")"
  dev=$(json 'd["device"]["id"]' "$work/me")
  ok "/v1/me as urn:neptone:device:$label (listener, enrollment, renewal available)"
  neptone-pki renew -tls "$r1" -dir "$r2" -name "$name" -connect "$endpoint" >/dev/null
  ctl_dir "$r2" get /v1/me >/dev/null 2>&1 || die "renewed credential refused"
  if ctl_dir "$r1" get /v1/me >"$work/old" 2>/dev/null; then die "old key still accepted after the renewed key's first use"; fi
  ok "renewal: new key works, old key refused after first use ($(json 'd["code"]' "$work/old"))"
  ctl operator delete "/v1/admin/devices/$dev" >/dev/null 2>&1 || die "revoke"
  if ctl_dir "$r2" get /v1/me >"$work/revoked" 2>/dev/null; then die "revoked device still accepted"; fi
  grep -q device_denied "$work/revoked" || die "revoked: $(cat "$work/revoked")"
  ok "revoke: renewed credential -> 403 device_denied"
  if [[ ${1:-} == keep ]]; then
    # Hand a redeemed (revoked) chain to the refusal suite for the
    # leaf-without-intermediate case: the handshake must fail before any
    # binding is looked up.
    cp -R "$r1" /tmp/redeemed
  fi
}

# ---------------------------------------------------- handshake refusals --
refusals() {
  # Conventional client first: classical key exchange, no client certificate.
  local port
  for port in 8443 8444; do
    if curl -sk --max-time 5 -o /dev/null "https://$ip:$port/" 2>/dev/null; then die "conventional TLS client accepted on :$port"; fi
  done
  ok "conventional TLS client refused at handshake on both listeners"
  if [[ ${NEPTONE_OPERATOR_PORT:-8443} != 8443 ]]; then
    neptone-http -tls /out/devices/operator -name "$name" -endpoint "$endpoint" get /v1/me >"$work/denied" 2>"$work/h"
    expect 403 "operator on the listener port"
    neptone-http -tls /out/devices/test-a -name "$name" -endpoint "$(target operator)" get /v1/me >"$work/denied" 2>"$work/h"
    expect 403 "listener on the operator port"
    if curl -sk --max-time 5 -o /dev/null "https://$(target operator)/" 2>/dev/null; then die "conventional TLS client accepted on the operator port"; fi
    ok "operator and listener identities denied on opposite sockets"
  fi
  [[ -x /out/bin/refusal.test ]] || die "missing /out/bin/refusal.test (audio/scripts/dev-stack.sh builds it)"
  NEPTONE_E2E_MAIN=$endpoint NEPTONE_E2E_ENROLL=$enroll_endpoint NEPTONE_E2E_NAME=$name \
    NEPTONE_E2E_DEVICE=/out/devices/test-a NEPTONE_E2E_REDEEMED=$([[ -d /tmp/redeemed ]] && echo /tmp/redeemed) \
    /out/bin/refusal.test -test.run '^TestDevStackRefusals$' -test.v >"$work/refusal.log" 2>&1 \
    || { cat "$work/refusal.log" >&2; die "refusal suite"; }
  ok "refusal suite: $(grep -c -- '--- PASS' "$work/refusal.log") passing cases on the main and enrollment listeners (TLS 1.2, classical/other-hybrid groups, classical chains, raw ClientHellos, wrong/absent client certs, no resumption)"
}

# The kind run first verifies the operator NodePort with real credentials,
# then switches the chart back to private and checks for withdrawn access.
private_admin() {
  neptone-http -tls /out/devices/operator -name "$name" -endpoint "$endpoint" get /v1/me >"$work/denied" 2>"$work/h"
  expect 403 "operator on the main listener after switching to private"
  local i
  for ((i = 0; i < 20; i++)); do
    if ! neptone-http -timeout 5s -tls /out/devices/operator -name "$name" -endpoint "$(target operator)" get /v1/me >"$work/nodeport" 2>"$work/h"; then
      ok "former operator NodePort withdrawn, main listener still rejects operator"
      return
    fi
    sleep 1
  done
  die "former operator NodePort still reachable"
}

check() {
  ctl test-a get /v1/libraries >"$work/libs"
  python3 -I -c 'import json,sys; got=sorted(l["id"] for l in json.load(open(sys.argv[1]))["libraries"]); want=json.loads(sys.argv[2]); assert got==want,(got,want)' "$work/libs" "$libraries"
  ok "GET /v1/libraries -> $(tr -d '\n' <"$work/libs")"
  books
  podcasts
  music
  transcode
  enroll_test keep
  refusals
  echo "smoke: PASS (strict mTLS: TLS 1.3, X25519MLKEM768, ML-DSA-65 both ways; server name $name)"
}

case "${1:-check}" in
  provision) provision ;;
  check) check ;;
  private-admin) private_admin ;;
  enroll-code) shift; enroll_code "$@" ;;
  enroll-test) enroll_test ;;
  *) echo "usage: smoke.sh provision|check|enroll-code ACCOUNT DEVICE|enroll-test" >&2; exit 2 ;;
esac
