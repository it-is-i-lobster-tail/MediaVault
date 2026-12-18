#!/usr/bin/env bash
# Fetch, verify and lay out the open-licensed fixture corpus.
#
#   shared/audiofixtures/fetch-fixtures.sh              download (if needed), verify, build
#   shared/audiofixtures/fetch-fixtures.sh --offline    use shared/audiofixtures/cache/downloads only
#   shared/audiofixtures/fetch-fixtures.sh --synthetic  build only the tiny ffmpeg-generated set
#   shared/audiofixtures/fetch-fixtures.sh --pin        record SHA-256 for manifest entries
#                                          whose sha256 is empty (maintainers)
#
# Every downloaded file is pinned in shared/audiofixtures/MANIFEST.json by URL, size,
# SHA-256, licence and attribution (see shared/audiofixtures/LICENSES.md). A mismatch is
# fatal. Everything lands in shared/audiofixtures/cache/ (git-ignored):
#
#   downloads/<source>/...                 verified originals, never modified
#   libraries/{music-main,books-main}/     library roots + .mediavault-library
#   libraries/{mixed,mixed-music}/         ONE library "mixed": audiobook primary
#                                          root + separate music root (siblings)
#   podcasts/bundles/<batch>/              offline RSS bundles (podcasts/docs/podcast-ingest.md)
#   INVENTORY.json                         every built file with size/SHA-256/codec
#   synthetic/{libraries,podcasts}/...     same layout, generated in seconds
#
# Derived files (re-encodes, retags, M4B, long-seek concat) are rebuilt only
# when MANIFEST.json, this script or the ffmpeg version changes. Their bytes
# depend on the local ffmpeg build, so they are inventoried, not pinned.
set -euo pipefail
cd "$(dirname "$0")/../.."
umask 022

manifest=shared/audiofixtures/MANIFEST.json
cache=shared/audiofixtures/cache
mode=fetch
offline=0
for arg in "$@"; do
  case "$arg" in
    --offline) offline=1 ;;
    --synthetic) mode=synthetic ;;
    --pin) mode=pin ;;
    -h|--help) sed -n '2,24p' "$0"; exit 0 ;;
    *) echo "unknown argument: $arg" >&2; exit 2 ;;
  esac
done

for tool in ffmpeg ffprobe python3; do
  command -v "$tool" >/dev/null || { echo "missing required tool: $tool" >&2; exit 1; }
done

log() { printf '==> %s\n' "$*"; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
sha256() {
  if command -v sha256sum >/dev/null; then sha256sum "$1" | awk '{print $1}'; else shasum -a 256 "$1" | awk '{print $1}'; fi
}
ff() { ffmpeg -nostdin -hide_banner -loglevel error -y "$@"; }
duration() { ffprobe -v error -show_entries format=duration -of default=nw=1:nk=1 "$1"; }
encoders=$(ffmpeg -hide_banner -encoders 2>/dev/null | awk '{print $2}')
have_encoder() { grep -qx "$1" <<<"$encoders"; }

# Vorbis: prefer libvorbis; fall back to FFmpeg's native (experimental) encoder,
# which some builds (e.g. Homebrew) ship instead.
if have_encoder libvorbis; then vorbis=(-c:a libvorbis -q:a 4); else vorbis=(-c:a vorbis -strict -2 -ac 2 -b:a 128k); fi
for enc in libmp3lame aac alac flac libopus pcm_s16le; do
  have_encoder "$enc" || die "ffmpeg lacks the $enc encoder"
done

# ---------------------------------------------------------------- downloads --
entries() {
  python3 -I - "$manifest" <<'PY'
import json, sys
m = json.load(open(sys.argv[1], encoding="utf-8"))
for s in m["sources"]:
    for f in s["files"]:
        print("\x1f".join([f["path"], f["url"], f.get("sha256", ""), str(f["bytes"])]))
PY
}

fetch_all() {
  local dl=$cache/downloads total=0 path url want bytes dest got tmp
  mkdir -p "$dl"
  while IFS=$'\x1f' read -r path url want bytes; do
    total=$((total + bytes))
    dest=$dl/$path
    if [[ -f "$dest" ]]; then
      got=$(sha256 "$dest")
      if [[ -n "$want" && "$got" == "$want" ]]; then continue; fi
      if [[ -z "$want" && "$mode" == pin ]]; then pin "$path" "$got"; continue; fi
      [[ $offline -eq 0 ]] || die "--offline: cached $path fails SHA-256 verification (got $got)"
      echo "cached file fails verification, refetching: $path" >&2
      rm -f "$dest"
    fi
    [[ $offline -eq 0 ]] || die "--offline: $path missing or unverified in $dl"
    [[ -n "$want" || "$mode" == pin ]] || die "$path has no pinned sha256 (run --pin as a maintainer)"
    mkdir -p "$(dirname "$dest")"
    tmp=$(mktemp "$dest.part.XXXXXX")
    log "fetch $path ($((bytes / 1048576)) MiB)"
    if ! curl -fsSL --retry 4 --retry-delay 3 --proto '=https' --tlsv1.2 -o "$tmp" "$url"; then
      rm -f "$tmp"; die "download failed: $url"
    fi
    got=$(sha256 "$tmp")
    if [[ "$mode" == pin && -z "$want" ]]; then
      pin "$path" "$got"
    elif [[ "$got" != "$want" ]]; then
      rm -f "$tmp"
      die "SHA-256 mismatch for $url: got $got, manifest pins $want"
    fi
    if [[ "$bytes" != 0 && "$(wc -c <"$tmp" | tr -d ' ')" != "$bytes" ]]; then
      rm -f "$tmp"; die "size mismatch for $url (manifest: $bytes bytes)"
    fi
    mv "$tmp" "$dest"
  done < <(entries)
  log "corpus verified: $((total / 1048576)) MiB in $dl"
}

pin() {
  python3 -I - "$manifest" "$1" "$2" <<'PY'
import json, sys
p, path, digest = sys.argv[1:]
m = json.load(open(p, encoding="utf-8"))
for s in m["sources"]:
    for f in s["files"]:
        if f["path"] == path and not f.get("sha256"):
            f["sha256"] = digest
with open(p, "w", encoding="utf-8") as out:
    json.dump(m, out, indent=2, ensure_ascii=False)
    out.write("\n")
PY
  echo "pinned $1 $2"
}

# ------------------------------------------------------------------ helpers --
sentinel() { mkdir -p "$1"; printf '%s\n' "$2" >"$1/.mediavault-library"; }

# ffmetadata with one chapter per input file, titles from $titles[].
chapters_for() { # out title author narrator file...
  local out=$1 title=$2 author=$3 narrator=$4 start=0 end d i=0
  shift 4
  {
    echo ';FFMETADATA1'
    echo "title=$title"
    echo "album=$title"
    echo "artist=$author"
    echo "album_artist=$author"
    echo "composer=$narrator"
    echo "genre=Audiobook"
    for f in "$@"; do
      d=$(duration "$f")
      end=$(python3 -I -c 'import sys;print(int(round(float(sys.argv[1])*1000))+int(sys.argv[2]))' "$d" "$start")
      printf '[CHAPTER]\nTIMEBASE=1/1000\nSTART=%s\nEND=%s\ntitle=%s\n' "$start" "$end" "${chapter_titles[$i]}"
      start=$end
      i=$((i + 1))
    done
  } >"$out"
}

concat_list() { # out file...
  local out=$1 f
  shift
  : >"$out"
  for f in "$@"; do printf "file '%s'\n" "$(cd "$(dirname "$f")" && pwd)/$(basename "$f")" >>"$out"; done
}

inventory() { # root out
  python3 -I - "$1" "$2" <<'PY'
import hashlib, json, os, subprocess, sys
root, out = sys.argv[1:]
items = []
for d, _, files in sorted(os.walk(root)):
    for n in sorted(files):
        p = os.path.join(d, n)
        rel = os.path.relpath(p, root)
        h = hashlib.sha256()
        with open(p, "rb") as f:
            for b in iter(lambda: f.read(1 << 20), b""):
                h.update(b)
        e = {"path": rel, "bytes": os.path.getsize(p), "sha256": h.hexdigest()}
        if n.rsplit(".", 1)[-1].lower() in {"mp3", "flac", "ogg", "opus", "m4a", "m4b", "wav"}:
            r = subprocess.run(["ffprobe", "-v", "error", "-select_streams", "a:0", "-show_entries",
                                "stream=codec_name:format=duration", "-of", "json", p], capture_output=True, text=True)
            if r.returncode == 0:
                j = json.loads(r.stdout)
                e["codec"] = (j.get("streams") or [{}])[0].get("codec_name")
                e["duration_s"] = round(float(j.get("format", {}).get("duration", 0)), 3)
        items.append(e)
json.dump({"root": os.path.basename(os.path.abspath(root)), "files": items}, open(out, "w"), indent=1, ensure_ascii=False)
PY
}

# ------------------------------------------------------- real corpus layout --
build_real() {
  local src=$cache/downloads out=$1
  local music=$out/libraries/music-main books=$out/libraries/books-main mixed=$out/libraries/mixed mixedm=$out/libraries/mixed-music
  local sh=$src/scrap-heap-love-letters ch=$src/musopen-chopin cc=$src/chump-change-footage-east
  local hp=$src/librivox-happy-prince lv=$src/librivox-community-podcast work=$out/.work
  mkdir -p "$work"
  sentinel "$music" music-main
  sentinel "$books" books-main
  sentinel "$mixed" mixed
  sentinel "$mixedm" mixed

  log "music: Scrap Heap - Love Letters (original FLAC, partial tags, sidecar cover)"
  local d=$music/Scrap\ Heap/Love\ Letters\ \(2006\)
  mkdir -p "$d"
  cp "$sh"/*.flac "$d/"
  cp "$sh/sh_loveletters.jpg" "$d/cover.jpg"

  log "music: format matrix FLAC/MP3/Vorbis/Opus/AAC/ALAC/WAV from lossless source"
  d=$music/Scrap\ Heap/Love\ Letters\ \(format\ matrix\)
  mkdir -p "$d"
  cp "$sh/sh_loveletters.jpg" "$d/cover.jpg"
  local tags=(-metadata "album=Love Letters (format matrix)" -metadata "album_artist=Scrap Heap" -metadata "artist=Scrap Heap" -metadata date=2006)
  local art=(-i "$sh/sh_loveletters.jpg" -map 0:a -map 1 -c:v copy -disposition:v attached_pic -metadata:s:v "comment=Cover (front)")
  ff -i "$sh/01-rise_to_the_challenge.flac" "${art[@]}" -c:a flac "${tags[@]}" -metadata track=1/7 "$d/01 Rise to the Challenge.flac"
  ff -i "$sh/02-the_rest_of_our_lives.flac" "${art[@]}" -c:a libmp3lame -q:a 2 -id3v2_version 3 "${tags[@]}" -metadata track=2/7 "$d/02 The Rest of Our Lives.mp3"
  ff -i "$sh/03-quiet_moments_alone_with_you.flac" -map 0:a "${vorbis[@]}" "${tags[@]}" -metadata track=3/7 "$d/03 Quiet Moments Alone With You.ogg"
  ff -i "$sh/04-ill_do_anything_for_you.flac" -map 0:a -c:a libopus -b:a 96k "${tags[@]}" -metadata track=4/7 "$d/04 I'll Do Anything for You.opus"
  ff -i "$sh/05-our_burning_hearts_will_keep_us_warm.flac" "${art[@]}" -c:a aac -b:a 160k "${tags[@]}" -metadata track=5/7 "$d/05 Our Burning Hearts Will Keep Us Warm.m4a"
  ff -i "$sh/06-catching_butterflies.flac" "${art[@]}" -c:a alac "${tags[@]}" -metadata track=6/7 "$d/06 Catching Butterflies.m4a"
  ff -i "$sh/07-your_mesmerizing_smile.flac" -map 0:a -c:a pcm_s16le "${tags[@]}" -metadata track=7/7 "$d/07 Your Mesmerizing Smile.wav"

  log "music: gapless pair (sample-exact split, MP3 with LAME delay/padding and AAC)"
  local split=1984500 # 45.000 s at 44.1 kHz
  local g=$sh/05-our_burning_hearts_will_keep_us_warm.flac gtags=(-metadata "artist=Scrap Heap" -metadata "album_artist=Scrap Heap" -metadata "comment=Gapless pair: part 2 starts at the exact sample where part 1 ends")
  d=$music/Scrap\ Heap/Our\ Burning\ Hearts\ \(gapless\ MP3\)
  mkdir -p "$d"
  ff -i "$g" -af "atrim=end_sample=$split" -c:a libmp3lame -q:a 2 "${gtags[@]}" -metadata "album=Our Burning Hearts (gapless MP3)" -metadata track=1/2 -metadata "title=Our Burning Hearts (part 1)" "$d/01 Our Burning Hearts (part 1).mp3"
  ff -i "$g" -af "atrim=start_sample=$split,asetpts=PTS-STARTPTS" -c:a libmp3lame -q:a 2 "${gtags[@]}" -metadata "album=Our Burning Hearts (gapless MP3)" -metadata track=2/2 -metadata "title=Our Burning Hearts (part 2)" "$d/02 Our Burning Hearts (part 2).mp3"
  d=$music/Scrap\ Heap/Our\ Burning\ Hearts\ \(gapless\ AAC\)
  mkdir -p "$d"
  ff -i "$g" -af "atrim=end_sample=$split" -c:a aac -b:a 192k "${gtags[@]}" -metadata "album=Our Burning Hearts (gapless AAC)" -metadata track=1/2 -metadata "title=Our Burning Hearts (part 1)" "$d/01 Our Burning Hearts (part 1).m4a"
  ff -i "$g" -af "atrim=start_sample=$split,asetpts=PTS-STARTPTS" -c:a aac -b:a 192k "${gtags[@]}" -metadata "album=Our Burning Hearts (gapless AAC)" -metadata track=2/2 -metadata "title=Our Burning Hearts (part 2)" "$d/02 Our Burning Hearts (part 2).m4a"

  log "music: untagged rips (no metadata at all; artist/album must come from folders)"
  d=$music/Scrap\ Heap/Love\ Letters\ \(untagged\ rips\)
  mkdir -p "$d"
  ff -i "$sh/08-you_make_me_complete.flac" -map 0:a -map_metadata -1 -fflags +bitexact -flags:a +bitexact -c:a libmp3lame -q:a 4 -write_xing 1 -id3v2_version 0 "$d/08 You Make Me Complete.mp3"
  ff -i "$sh/09-youll_never_know_how_much_you_mean_to_me.flac" -map 0:a -map_metadata -1 -fflags +bitexact -flags:a +bitexact -c:a flac "$d/09 You'll Never Know How Much You Mean to Me.flac"
  ff -i "$sh/10-stay_close.flac" -map 0:a -map_metadata -1 -fflags +bitexact -flags:a +bitexact -c:a libopus -b:a 64k "$d/10 Stay Close.opus"

  log "music: Chump Change - Footage / East (multiple artists, embedded PNG cover)"
  d=$music/Chump\ Change/Footage\ -\ East\ \(2015\)
  mkdir -p "$d"
  ff -i "$cc/01-Chump_Change-Footage_feat._Deserved.mp3" -map 0 -c copy -id3v2_version 4 -metadata "artist=Chump Change feat. Deserved" -metadata "ARTISTS=Chump Change;Deserved" "$d/01 Footage (feat. Deserved).mp3"
  ff -i "$cc/02-Chump_Change-East_feat._Deserved.mp3" -map 0 -c copy -id3v2_version 4 -metadata "artist=Chump Change feat. Deserved" -metadata "ARTISTS=Chump Change;Deserved" "$d/02 East (feat. Deserved).mp3"

  log "music: Musopen Chopin - compilation / Various Artists across two discs (MusicBrainz IDs kept)"
  local base=$music/Various\ Artists/The\ Complete\ Works\ of\ Frédéric\ Chopin\ \(Musopen\ selection\) n=0 disc track f name
  local preludes=()
  while IFS= read -r f; do preludes+=("$f"); done < <(find "$ch" -name '*.flac' | python3 -I -c '
import re, sys
paths = [l.rstrip("\n") for l in sys.stdin]
paths.sort(key=lambda p: int(re.search(r"No\. (\d+)", p).group(1)))
print("\n".join(paths))')
  for f in "${preludes[@]}"; do
    disc=$((n / 6 + 1)); track=$((n % 6 + 1)); n=$((n + 1))
    name=$(basename "$f" .flac)
    name=${name#Preludes, Op. 28 - }
    name=$(tr -s ' ' <<<"${name//\'/}")
    mkdir -p "$base/Disc $disc"
    ff -i "$f" -map 0 -c copy -metadata "disc=$disc/2" -metadata "track=$track/6" -metadata "album=The Complete Works of Frédéric Chopin (Musopen selection)" "$base/Disc $disc/$(printf '%02d' "$track") Prelude Op. 28 $name.flac"
  done

  log "audiobooks: The Happy Prince and Other Tales (multi-file MP3)"
  d=$books/Oscar\ Wilde/The\ Happy\ Prince\ and\ Other\ Tales
  mkdir -p "$d"
  cp "$hp"/hpot_0*_64kb.mp3 "$d/"
  cp "$hp/Happy_Prince_and_Other_Tales_1103.jpg" "$d/cover.jpg"

  log "audiobooks: M4B with chapters built from the LibriVox sections"
  local sections=("$hp"/hpot_0*_64kb.mp3)
  chapter_titles=("The Happy Prince" "The Nightingale and the Rose" "The Selfish Giant" "The Devoted Friend" "The Remarkable Rocket")
  chapters_for "$work/hpot.meta" "The Happy Prince and Other Tales" "Oscar Wilde" "Joy Chan" "${sections[@]}"
  concat_list "$work/hpot.list" "${sections[@]}"
  d=$books/Oscar\ Wilde/The\ Happy\ Prince\ and\ Other\ Tales\ \(M4B\)
  mkdir -p "$d"
  ff -f concat -safe 0 -i "$work/hpot.list" -i "$work/hpot.meta" -i "$hp/Happy_Prince_and_Other_Tales_1103.jpg" \
    -map 0:a -map 2 -map_metadata 1 -map_chapters 1 -c:a aac -b:a 64k -ac 1 -c:v copy -disposition:v attached_pic \
    -movflags +faststart -f ipod "$d/The Happy Prince and Other Tales.m4b"

  log "audiobooks: >=2 h single-file long-seek fixture (local concat, CBR re-encode)"
  d=$books/LibriVox/Long\ Seek\ Test
  mkdir -p "$d"
  concat_list "$work/long.list" "${sections[@]}" "${sections[0]}" "${sections[1]}" "${sections[2]}"
  # Re-encode to mono CBR so the result is uniform (and seek offsets exact) across joins.
  ff -f concat -safe 0 -i "$work/long.list" -map 0:a -c:a libmp3lame -b:a 32k -ac 1 -map_metadata -1 -write_xing 1 -id3v2_version 3 \
    -metadata "title=Long Seek Test" -metadata "album=Long Seek Test" -metadata "artist=Oscar Wilde" \
    -metadata "comment=Concatenation of LibriVox Happy Prince sections for seek tests (public domain)" "$d/Long Seek Test.mp3"
  python3 -I -c 'import sys; d=float(sys.argv[1]); assert d >= 7200, d' "$(duration "$d/Long Seek Test.mp3")" || die "long-seek fixture shorter than 2 h"

  log "mixed: one library, audiobook primary root (mixed) + music root (mixed-music)"
  d=$mixedm/Chump\ Change/Footage\ -\ East
  mkdir -p "$d"
  cp "$cc"/0*.mp3 "$d/"
  d=$mixedm/Frédéric\ Chopin/Preludes\ \(selection\)
  mkdir -p "$d"
  cp "${preludes[0]}" "${preludes[3]}" "${preludes[5]}" "$d/"
  d=$mixed/Oscar\ Wilde/The\ Nightingale\ and\ the\ Rose
  mkdir -p "$d"
  cp "$hp/hpot_02_nightingale_rose_64kb.mp3" "$d/"
  d=$mixed/Oscar\ Wilde/The\ Selfish\ Giant
  mkdir -p "$d"
  local half
  half=$(python3 -I -c 'import sys;print(int(float(sys.argv[1])*500))' "$(duration "$hp/hpot_03_selfish_giant_64kb.mp3")")
  printf ';FFMETADATA1\ntitle=The Selfish Giant\nalbum=The Selfish Giant\nartist=Oscar Wilde\ncomposer=Joy Chan\ngenre=Audiobook\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=%s\ntitle=Part 1\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=%s\nEND=%s\ntitle=Part 2\n' \
    "$half" "$half" "$(python3 -I -c 'import sys;print(int(float(sys.argv[1])*1000))' "$(duration "$hp/hpot_03_selfish_giant_64kb.mp3")")" >"$work/giant.meta"
  ff -i "$hp/hpot_03_selfish_giant_64kb.mp3" -i "$work/giant.meta" -map 0:a -map_metadata 1 -map_chapters 1 -c:a aac -b:a 48k -ac 1 -f ipod "$d/The Selfish Giant.m4b"

  log "podcasts: offline RSS bundles, two generations"
  local pb=$out/podcasts/bundles
  bundle "$pb/lvcp-gen1" 1 "$lv" 123 128
  bundle "$pb/lvcp-gen2" 2 "$lv" 129
  rm -rf "$work"
}

# Real episode metadata (titles, dates, durations from the archive.org item).
episode_meta() {
  case "$1" in
    123) echo "Episode 123 - Dickens at 200|Wed, 01 Feb 2012 12:00:00 +0000" ;;
    128) echo "Episode 128 - The Pioneer Days, Part 3|Sun, 01 Jul 2012 12:00:00 +0000" ;;
    129) echo "Episode 129 - The Pioneer Days, Part 4|Sun, 15 Jul 2012 12:00:00 +0000" ;;
    *) return 1 ;;
  esac
}

bundle() { # dir generation srcdir episode...
  local dir=$1 gen=$2 src=$3 ep meta title date items="" audio="" sep=""
  shift 3
  mkdir -p "$dir/audio"
  for ep in "$@"; do
    meta=$(episode_meta "$ep")
    title=${meta%%|*}; date=${meta#*|}
    cp "$src/librivox_community_podcast_$ep.mp3" "$dir/audio/episode-$ep.mp3"
    items+="<item><guid isPermaLink=\"false\">librivox-community-podcast-$ep</guid><title>$title</title><description>LibriVox Community Podcast episode $ep (CC0 1.0).</description><pubDate>$date</pubDate><enclosure url=\"https://archive.org/download/librivox_community_2012/librivox_community_podcast_$ep.mp3\" type=\"audio/mpeg\" length=\"$(wc -c <"$dir/audio/episode-$ep.mp3" | tr -d ' ')\"/></item>"
    audio+="$sep\"librivox-community-podcast-$ep\":\"audio/episode-$ep.mp3\""
    sep=,
  done
  printf '<?xml version="1.0" encoding="UTF-8"?>\n<rss version="2.0"><channel><title>LibriVox Community Podcast</title><link>https://librivox.org/</link><description>News and features from the LibriVox volunteer community. Public domain (CC0 1.0).</description>%s</channel></rss>\n' "$items" >"$dir/feed.xml"
  printf '{"version":1,"source":"librivox-community","generation":%s,"feed":"feed.xml","audio":{%s}}\n' "$gen" "$audio" >"$dir/offline.json"
}

# --------------------------------------------------------- synthetic layout --
build_synthetic() {
  local out=$1
  local music=$out/libraries/music-main books=$out/libraries/books-main mixed=$out/libraries/mixed mixedm=$out/libraries/mixed-music work=$out/.work d
  mkdir -p "$work"
  sentinel "$music" music-main
  sentinel "$books" books-main
  sentinel "$mixed" mixed
  sentinel "$mixedm" mixed
  local src="sine=frequency=440:duration=3:sample_rate=44100"
  ff -f lavfi -i "$src" -ac 2 -c:a flac "$work/a.flac"
  ff -f lavfi -i "sine=frequency=660:duration=3:sample_rate=44100" -ac 2 -c:a flac "$work/b.flac"
  ff -f lavfi -i "color=c=0x336699:s=64x64:d=1" -frames:v 1 "$work/cover.jpg"
  local t=(-metadata "artist=Synthetic Artist" -metadata "album_artist=Synthetic Artist" -metadata "album=Format Matrix" -metadata date=2026)
  local art=(-i "$work/cover.jpg" -map 0:a -map 1 -c:v copy -disposition:v attached_pic)
  d=$music/Synthetic\ Artist/Format\ Matrix
  mkdir -p "$d"
  cp "$work/cover.jpg" "$d/cover.jpg"
  ff -i "$work/a.flac" "${art[@]}" -c:a flac "${t[@]}" -metadata track=1/7 -metadata "title=Tone FLAC" \
    -metadata MUSICBRAINZ_TRACKID=00000000-0000-4000-8000-000000000001 -metadata MUSICBRAINZ_ALBUMID=00000000-0000-4000-8000-0000000000a1 \
    -metadata MUSICBRAINZ_ARTISTID=00000000-0000-4000-8000-0000000000b1 "$d/01 Tone FLAC.flac"
  ff -i "$work/a.flac" "${art[@]}" -c:a libmp3lame -q:a 4 "${t[@]}" -metadata track=2/7 -metadata "title=Tone MP3" "$d/02 Tone MP3.mp3"
  ff -i "$work/a.flac" -map 0:a "${vorbis[@]}" "${t[@]}" -metadata track=3/7 -metadata "title=Tone Vorbis" "$d/03 Tone Vorbis.ogg"
  ff -i "$work/a.flac" -map 0:a -c:a libopus -b:a 64k "${t[@]}" -metadata track=4/7 -metadata "title=Tone Opus" "$d/04 Tone Opus.opus"
  ff -i "$work/a.flac" "${art[@]}" -c:a aac -b:a 96k "${t[@]}" -metadata track=5/7 -metadata "title=Tone AAC" "$d/05 Tone AAC.m4a"
  ff -i "$work/a.flac" "${art[@]}" -c:a alac "${t[@]}" -metadata track=6/7 -metadata "title=Tone ALAC" "$d/06 Tone ALAC.m4a"
  ff -i "$work/a.flac" -map 0:a -c:a pcm_s16le "${t[@]}" -metadata track=7/7 -metadata "title=Tone WAV" "$d/07 Tone WAV.wav"
  for disc in 1 2; do
    d=$music/Various\ Artists/Synthetic\ Compilation/Disc\ $disc
    mkdir -p "$d"
    ff -i "$work/b.flac" -map 0:a -c:a flac -metadata "album=Synthetic Compilation" -metadata "album_artist=Various Artists" \
      -metadata compilation=1 -metadata "artist=Performer $disc" -metadata "disc=$disc/2" -metadata track=1/1 -metadata "title=Disc $disc Tone" "$d/01 Disc $disc Tone.flac"
  done
  d=$music/Synthetic\ Artist/Duet
  mkdir -p "$d"
  ff -i "$work/b.flac" -map 0:a -c:a libmp3lame -q:a 4 -id3v2_version 4 -metadata "artist=Synthetic Artist feat. Guest" -metadata "ARTISTS=Synthetic Artist;Guest" -metadata "album=Duet" -metadata track=1/1 -metadata "title=Duet" "$d/01 Duet.mp3"
  d=$music/Synthetic\ Artist/Gapless
  mkdir -p "$d"
  ff -f lavfi -i "sine=frequency=330:duration=4:sample_rate=44100" -af atrim=end_sample=88200 -c:a libmp3lame -q:a 4 -metadata "album=Gapless" -metadata track=1/2 -metadata "title=Gapless part 1" "$d/01 Gapless part 1.mp3"
  ff -f lavfi -i "sine=frequency=330:duration=4:sample_rate=44100" -af "atrim=start_sample=88200,asetpts=PTS-STARTPTS" -c:a libmp3lame -q:a 4 -metadata "album=Gapless" -metadata track=2/2 -metadata "title=Gapless part 2" "$d/02 Gapless part 2.mp3"
  d=$music/Folder\ Artist/Folder\ Album
  mkdir -p "$d"
  ff -i "$work/b.flac" -map 0:a -map_metadata -1 -fflags +bitexact -flags:a +bitexact -c:a libmp3lame -q:a 4 -id3v2_version 0 "$d/01 Untagged.mp3"

  d=$books/Synthetic\ Author/Two\ Part\ Book
  mkdir -p "$d"
  ff -f lavfi -i "sine=frequency=220:duration=3" -c:a libmp3lame -metadata "title=Two Part Book" -metadata "album=Two Part Book" -metadata "artist=Synthetic Author" -metadata track=1 "$d/01.mp3"
  ff -f lavfi -i "sine=frequency=247:duration=3" -c:a libmp3lame -metadata "title=Two Part Book" -metadata "album=Two Part Book" -metadata "artist=Synthetic Author" -metadata track=2 "$d/02.mp3"
  d=$books/Synthetic\ Author/Chaptered\ Book
  mkdir -p "$d"
  printf ';FFMETADATA1\ntitle=Chaptered Book\nalbum=Chaptered Book\nartist=Synthetic Author\ngenre=Audiobook\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=0\nEND=3000\ntitle=Chapter One\n[CHAPTER]\nTIMEBASE=1/1000\nSTART=3000\nEND=6000\ntitle=Chapter Two\n' >"$work/book.meta"
  ff -f lavfi -i "sine=frequency=262:duration=6" -i "$work/book.meta" -map 0:a -map_metadata 1 -map_chapters 1 -c:a aac -b:a 48k -f ipod "$d/Chaptered Book.m4b"

  d=$mixedm/Synthetic\ Artist/Mixed\ Single
  mkdir -p "$d"
  ff -i "$work/a.flac" -map 0:a -c:a libmp3lame -q:a 4 -metadata "artist=Synthetic Artist" -metadata "album=Mixed Single" -metadata track=1/1 -metadata "title=Mixed Single" "$d/01 Mixed Single.mp3"
  d=$mixed/Synthetic\ Author/Mixed\ Book
  mkdir -p "$d"
  ff -f lavfi -i "sine=frequency=294:duration=3" -c:a aac -metadata "title=Mixed Book" -metadata "artist=Synthetic Author" -metadata track=1 -f ipod "$d/Mixed Book.m4b"

  local pb=$out/podcasts/bundles
  for gen in 1 2; do
    d=$pb/synthetic-gen$gen
    mkdir -p "$d/audio"
    ff -f lavfi -i "sine=frequency=$((400 + gen * 100)):duration=3" -c:a libmp3lame "$d/audio/episode-$gen.mp3"
    printf '<?xml version="1.0" encoding="UTF-8"?>\n<rss version="2.0"><channel><title>MediaVault Synthetic Podcast</title><item><guid isPermaLink="false">synthetic-episode-%s</guid><title>Synthetic episode %s</title><pubDate>Sat, 1%s Dec 2026 12:00:00 +0000</pubDate><enclosure url="https://offline.invalid/episode-%s.mp3" type="audio/mpeg" length="1"/></item></channel></rss>\n' "$gen" "$gen" "$gen" "$gen" >"$d/feed.xml"
    printf '{"version":1,"source":"librivox-community","generation":%s,"feed":"feed.xml","audio":{"synthetic-episode-%s":"audio/episode-%s.mp3"}}\n' "$gen" "$gen" "$gen" >"$d/offline.json"
  done
  rm -rf "$work"
}

# ------------------------------------------------------------------- driver --
stamp_for() {
  { cat "$manifest" "$0"; ffmpeg -version | head -1; printf '%s\n' "${vorbis[*]}" "$1"; } | python3 -I -c 'import hashlib,sys;print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest())'
}

install_tree() { # kind dest
  local kind=$1 dest=$2 stamp tmp
  stamp=$(stamp_for "$kind")
  if [[ -f "$dest/.stamp" && "$(cat "$dest/.stamp")" == "$stamp" ]]; then
    log "$kind fixtures up to date in $dest"
    return
  fi
  tmp=$(mktemp -d "$cache/.build-$kind.XXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  "build_$kind" "$tmp"
  inventory "$tmp" "$tmp/INVENTORY.json"
  printf '%s\n' "$stamp" >"$tmp/.stamp"
  # Media is read-only for every workload; mirror that on the fixture tree.
  find "$tmp/libraries" "$tmp/podcasts" -type f -exec chmod 0444 {} +
  find "$tmp/libraries" "$tmp/podcasts" -type d -exec chmod 0755 {} +
  if [[ -e "$dest" ]]; then
    chmod -R u+w "$dest"
    rm -rf "$dest"
  fi
  mkdir -p "$(dirname "$dest")"
  mv "$tmp" "$dest"
  trap - EXIT
  log "$kind fixtures ready: $dest ($(du -sh "$dest" | awk '{print $1}'))"
}

mkdir -p "$cache"
case "$mode" in
  pin) fetch_all ;;
  synthetic) install_tree synthetic "$cache/synthetic" ;;
  fetch)
    fetch_all
    install_tree real "$cache/real"
    # Stable entry points: shared/audiofixtures/cache/{libraries,podcasts,INVENTORY.json}.
    ln -sfn real/libraries "$cache/libraries"
    ln -sfn real/podcasts "$cache/podcasts"
    ln -sfn real/INVENTORY.json "$cache/INVENTORY.json"
    ;;
esac
