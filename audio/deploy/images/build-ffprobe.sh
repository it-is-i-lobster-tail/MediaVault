#!/bin/sh
# Build-only tool. Pass the exact upstream source archive; the runtime has no network clients.
set -eu
usage="usage: build-ffprobe.sh /path/to/ffmpeg-9.1.tar.xz /absolute/output-dir /path/to/opus-1.6.1.tar.gz /path/to/zlib-1.4.tar.gz"
archive=${1:?$usage}
out=${2:?$usage}
opus=${3:?$usage}
zlib=${4:?$usage}
case "$archive:$out:$opus:$zlib" in /*:/*:/*:/*) ;; *) echo "all inputs must be absolute paths" >&2; exit 1 ;; esac
# Pinned upstream digests (audio/scripts/fetch-ffmpeg-source.sh reads these lines).
echo "1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433  $archive" | sha256sum -c -
echo "6ffcb593207be92584df15b32466ed64bbec99109f007c82205f0194572411a1  $opus" | sha256sum -c -
echo "02dd159783677a749c04adbdd02b55b8a2bcc7e054f51b76b549199a916ad584  $zlib" | sha256sum -c -
build=$(mktemp -d)
trap 'rm -rf "$build"' EXIT HUP INT TERM
prefix=$build/prefix
jobs=${BUILD_JOBS:-2}

# --- static libraries (transcoding) ----------------------------------------
# zlib (PNG artwork decode) and libopus (the Opus encoder; FFmpeg's native
# Opus encoder is experimental), both static, from the verified archives.
tar -xzf "$zlib" -C "$build"
(cd "$build/zlib-1.4" && CFLAGS="-O2" ./configure --static --prefix="$prefix" >/dev/null && make -j"$jobs" >/dev/null && make install >/dev/null)
tar -xzf "$opus" -C "$build"
(cd "$build/opus-1.6.1" && ./configure --prefix="$prefix" --disable-shared --enable-static --disable-doc --disable-extra-programs >/dev/null &&
  make -j"$jobs" >/dev/null && make install >/dev/null)
export PKG_CONFIG_PATH="$prefix/lib/pkgconfig"
# --- end static libraries ----------------------------------------------------

tar -xJf "$archive" -C "$build"
cd "$build/ffmpeg-9.1"

# --- music scanning and artwork (music module) -------------------------------
# Scanning: demuxers, parsers and decoders for FLAC, MP3, AAC and ALAC in MP4,
# Vorbis/Opus/FLAC in Ogg, raw AAC and WAV PCM (catalog musicDemuxers).
# (The native Opus decoder needs libswresample.)
# Artwork: an ffmpeg with only still-image demux/decode (JPEG; PNG when zlib
# headers are present), the scale filter, the MJPEG encoder, the
# image2pipe/mjpeg muxers and pipe output (core StoreArtwork,
# catalog ExtractPicture). Both binaries come from this one configure.
music="--enable-demuxer=flac,ogg,wav,aac,image_jpeg_pipe,image_png_pipe \
  --enable-parser=flac,vorbis,opus,mjpeg,png \
  --enable-decoder=flac,alac,vorbis,opus,pcm_s16le,pcm_s24le,pcm_s32le,pcm_f32le,pcm_u8,mjpeg,png \
  --enable-ffmpeg --enable-avfilter --enable-swscale --enable-swresample --enable-filter=scale,format,null \
  --enable-encoder=mjpeg --enable-muxer=image2pipe,mjpeg --enable-protocol=pipe"
music="$music --enable-zlib"
# --- end music ----------------------------------------------------------------

# --- transcoding (downloads/transcode) ----------------------------------------
# Sources: MP3, AAC/ALAC in MP4, FLAC, WAV PCM, Vorbis/Opus/FLAC in Ogg
# (transcode decoders table; -f and -codec_whitelist pin each one).
# Outputs: libopus, native AAC and FLAC into MP4 (faststart and fragmented
# live), Ogg, CAF and native FLAC; ffprobe verifies every output, so it needs
# the caf demuxer too. aresample/aformat/anull carry -ar/-ac conversion.
transcode="--enable-libopus --enable-encoder=libopus,aac,flac \
  --enable-demuxer=caf --enable-decoder=pcm_s32le,pcm_f32le \
  --enable-muxer=mp4,ogg,flac,caf --enable-parser=aac \
  --enable-filter=aresample,aformat,anull,atrim --enable-protocol=file \
  --pkg-config-flags=--static --extra-cflags=-I$prefix/include --extra-ldflags=-L$prefix/lib"
# --- end transcoding -----------------------------------------------------------

# shellcheck disable=SC2086 # $music and $transcode are lists of configure flags
./configure \
  --disable-network --disable-everything --disable-autodetect --disable-x86asm \
  --disable-doc --disable-ffmpeg --disable-ffplay --disable-avdevice --disable-avfilter \
  --disable-swscale --disable-swresample --disable-shared --enable-static \
  --enable-ffprobe --enable-protocol=file --enable-demuxer=mov,mp3 \
  --enable-parser=aac,mpegaudio --enable-decoder=aac,mp3float --extra-ldflags=-static \
  $music $transcode
make -j"$jobs" ffprobe ffmpeg
# Require the allowlist and no dynamic interpreter before packaging into scratch.
# pipe carries ffmpeg's output only; inputs are whitelisted to file by callers.
for bin in ffprobe ffmpeg; do
  protocols=$(./$bin -v error -protocols | awk '/^ +[a-zA-Z0-9_-]+$/ {print $1}' | sort -u | tr '\n' ' ')
  [ "$protocols" = "file pipe " ] || { echo "unexpected $bin protocol set: $protocols" >&2; exit 1; }
  if readelf -l ./$bin | grep -q 'INTERP'; then
    echo "$bin is dynamically linked" >&2
    exit 1
  fi
done
# The music formats must all be there (a missing one scans as a file error).
for d in mov mp3 flac ogg wav; do ./ffprobe -v error -demuxers | grep -Eq " ([a-z0-9_]+,)*${d}[ ,]" || { echo "ffprobe lacks the $d demuxer" >&2; exit 1; }; done
for d in aac mp3float flac alac vorbis opus pcm_s16le mjpeg; do ./ffprobe -v error -decoders | grep -Eq " $d +" || { echo "ffprobe lacks the $d decoder" >&2; exit 1; }; done
# PNG covers need zlib (built above from the pinned source).
./ffmpeg -v error -decoders | grep -Eq ' png +' || { echo "ffmpeg lacks the png decoder (zlib)" >&2; exit 1; }
if ! ./ffmpeg -v error -encoders | grep -Eq ' mjpeg +' || ! ./ffmpeg -v error -filters | grep -Eq ' scale +'; then
  echo "ffmpeg lacks artwork support" >&2
  exit 1
fi
# Transcoding: the components, then a real encode of each default and a probe
# of each result (a silent 1 s 44.1 kHz stereo WAV, built here byte by byte).
for d in caf mov ogg flac; do ./ffprobe -v error -demuxers | grep -Eq " ([a-z0-9_]+,)*${d}[ ,]" || { echo "ffprobe lacks the $d demuxer" >&2; exit 1; }; done
for e in libopus aac flac; do ./ffmpeg -v error -encoders | grep -Eq " $e +" || { echo "ffmpeg lacks the $e encoder" >&2; exit 1; }; done
for m in mp4 ogg flac caf; do ./ffmpeg -v error -muxers | grep -Eq " $m +" || { echo "ffmpeg lacks the $m muxer" >&2; exit 1; }; done
for f in aresample aformat; do ./ffmpeg -v error -filters | grep -Eq " $f +" || { echo "ffmpeg lacks the $f filter" >&2; exit 1; }; done
t=$build/selftest
mkdir "$t"
{ printf 'RIFF\064\261\002\000WAVEfmt \020\000\000\000\001\000\002\000\104\254\000\000\020\261\002\000\004\000\020\000data\020\261\002\000'; head -c 176400 /dev/zero; } >"$t/in.wav"
for row in "libopus -b:a 96k -ar 48000|mp4|opus" "aac -b:a 160k|mp4|aac" "flac|mp4|flac" "libopus -b:a 24k|ogg|opus" "flac|flac|flac"; do
  codec=${row%%|*}; rest=${row#*|}; muxer=${rest%%|*}; want=${rest#*|}
  # shellcheck disable=SC2086 # $codec is an encoder and its options
  ./ffmpeg -nostdin -v error -protocol_whitelist file -f wav -i "$t/in.wav" -c:a $codec -f "$muxer" -movflags +faststart -y "$t/out.$muxer"
  got=$(./ffprobe -v error -protocol_whitelist file -show_entries stream=codec_name -of csv=p=0 "$t/out.$muxer")
  [ "$got" = "$want" ] || { echo "self-test $row: probed codec '$got'" >&2; exit 1; }
done
mkdir -p "$out"
install -m 0755 ffprobe "$out/ffprobe"
install -m 0755 ffmpeg "$out/ffmpeg"
install -m 0644 COPYING.LGPLv2.1 "$out/ffmpeg-LGPL-2.1.txt"
install -m 0644 "$build/opus-1.6.1/COPYING" "$out/opus-COPYING.txt"
install -m 0644 "$build/zlib-1.4/LICENSE" "$out/zlib-LICENSE.txt"
