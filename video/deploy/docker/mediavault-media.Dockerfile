# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# The media worker image: mediavault-media plus a minimal ffmpeg/ffprobe.
#
# ffmpeg is built from pinned, checksum-verified upstream sources with
# --disable-everything and then exactly the components the worker uses
# (media/mediaworker: tools.go, args*.go and the goldens). The worker's
# own start-up check (tools.go) is the authority: it refuses to start
# without a required piece and logs what else is missing.
#
# Everything ffmpeg links is static except glibc (libmvec included) and
# libva (with libva-drm and libdrm), so the node's NVIDIA driver libraries
# (libcuda, libnvidia-encode), which ffmpeg dlopens, can be loaded. No CUDA toolkit:
# nv-codec-headers only, and scale_cuda's kernels are compiled to PTX with
# clang (--enable-cuda-llvm).
#
# VA-API (Intel integrated and Arc GPUs, AMD GPUs): libva and the user-space
# drivers come from the pinned base image's Debian packages (the `vaapi`
# stage): Intel's media driver (iHD, amd64 only) and Mesa's (radeonsi for
# AMD), each copied with the libraries it loads but glibc, at the paths
# libva looks in. The kernel driver and the device node (/dev/dri/renderD*)
# are the node's: the chart passes them in through the vendor's device
# plugin. No Apple path: VideoToolbox exists only on macOS, where the worker
# runs natively with a Homebrew ffmpeg (README).
#
# Licences: libx264 and libx265 are GPL (GPL-2.0-or-later both), which
# makes this ffmpeg build GPL-2.0-or-later.
# The texts of everything linked are in /usr/share/licenses, with a NOTICE
# saying where the corresponding source is: every release publishes the
# exact source tarballs this file verifies, with this file, as release
# assets (.github/workflows/release.yml). The `sources` target exports them:
#   docker build -f video/deploy/docker/mediavault-media.Dockerfile --target sources \
#     --output type=local,dest=dist/sources .
#
# Reproducibility: the sources are pinned and verified; the build stage's
# Debian packages (compilers, nasm, meson) are whatever the pinned base
# image's apt sources serve that day, so the ffmpeg binary is verified by
# its inputs, not bit-reproducible.
#
# Build from the MediaVault repository root:
#   docker build -f video/deploy/docker/mediavault-media.Dockerfile -t mediavault-media:dev .

# Pinned sources. A change here is a new checksum: compute it from the
# official tarball and, where upstream publishes one, check it against the
# signature or checksum file (see the comments).
#
# FFmpeg: https://ffmpeg.org/releases/, signed (.asc) with the FFmpeg
# release key FCF986EA15E6E293A5644F10B4322F04D67658D8.
ARG FFMPEG_VERSION=9.1
ARG FFMPEG_SHA256=1a4d394ae63d190a526cd052eb4415c156b5c5e2df37efab41a7de0b8fde2433
# x264 has no releases: a commit of its stable branch, fetched with git
# (GitLab's on-the-fly archives are not byte-stable) and checked by commit
# id and tree hash. The tarball made from it (git archive) is checked
# again by tree hash before the build, so a copy of the published source
# tarball can be verified offline: unpack, `git init`, `git add -A -f`,
# `git write-tree`.
ARG X264_COMMIT=b35605ace3ddf7c1a5d67a2eb553f034aef41d55
ARG X264_TREE=0700538866963f968154ea768289bf100350e84e
# x265: the release tarball from https://bitbucket.org/multicoreware/x265_git/downloads/
# (no upstream checksum or signature; the checksum was computed from that
# download). Built twice for one static library: Main 10 (HIGH_BIT_DEPTH)
# linked into the 8-bit build (LINKED_10BIT), so one libx265 encodes
# Main and Main 10 (the worker's start-up check encodes one frame of each).
ARG X265_VERSION=4.1
ARG X265_SHA256=a31699c6a89806b74b0151e5e6a7df65de4b49050482fe5ebf8a4379d7af8f29
# dav1d: https://downloads.videolan.org/pub/videolan/dav1d/, with a
# published .sha256 file (matches) and an .asc signature.
ARG DAV1D_VERSION=1.5.5
ARG DAV1D_SHA256=ca96b1d0ba3f01f55de7231d775892b64994ba061aaeeaaa4f662a390b3abf9e
# nv-codec-headers: GitHub release asset; no upstream checksum; contents
# compared with the git tag. 12.1 needs NVIDIA driver 530.41 or later on
# Linux (the oldest line FFmpeg 9.1 still accepts is 11.1).
ARG NVCODEC_VERSION=12.1.14.1
ARG NVCODEC_SHA256=043e46265517855f13bcb98b3a225b2761b2a83983b1645fa1d05876f1c3a781

# ---- the verified sources (the `sources` target exports them) ----
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS fetch
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      ca-certificates curl git xz-utils \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /sources
ARG FFMPEG_VERSION FFMPEG_SHA256 X264_COMMIT X264_TREE X265_VERSION X265_SHA256 DAV1D_VERSION DAV1D_SHA256 NVCODEC_VERSION NVCODEC_SHA256
RUN set -eu; \
    fetch() { curl -fsSL --retry 3 -o "$1" "$2"; echo "$3  $1" | sha256sum -c -; }; \
    fetch "ffmpeg-${FFMPEG_VERSION}.tar.xz" "https://ffmpeg.org/releases/ffmpeg-${FFMPEG_VERSION}.tar.xz" "$FFMPEG_SHA256"; \
    fetch "x265_${X265_VERSION}.tar.gz" "https://bitbucket.org/multicoreware/x265_git/downloads/x265_${X265_VERSION}.tar.gz" "$X265_SHA256"; \
    fetch "dav1d-${DAV1D_VERSION}.tar.xz" "https://downloads.videolan.org/pub/videolan/dav1d/${DAV1D_VERSION}/dav1d-${DAV1D_VERSION}.tar.xz" "$DAV1D_SHA256"; \
    fetch "nv-codec-headers-${NVCODEC_VERSION}.tar.gz" "https://github.com/FFmpeg/nv-codec-headers/releases/download/n${NVCODEC_VERSION}/nv-codec-headers-${NVCODEC_VERSION}.tar.gz" "$NVCODEC_SHA256"; \
    git init -q /tmp/x264; cd /tmp/x264; \
    git fetch -q --depth 1 https://code.videolan.org/videolan/x264.git "$X264_COMMIT"; \
    test "$(git rev-parse FETCH_HEAD)" = "$X264_COMMIT"; \
    test "$(git rev-parse 'FETCH_HEAD^{tree}')" = "$X264_TREE"; \
    git archive --format=tar --prefix="x264-${X264_COMMIT}/" FETCH_HEAD | xz -9 > "/sources/x264-${X264_COMMIT}.tar.xz"; \
    cd /sources; rm -rf /tmp/x264; \
    sha256sum ./*.tar.* | sed 's|  \./|  |' > SHA256SUMS; cat SHA256SUMS

FROM scratch AS sources
COPY --from=fetch /sources/ /

# ---- ffmpeg and its libraries, built for the target platform ----
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS ffmpeg
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      ca-certificates git xz-utils make gcc g++ libc6-dev pkg-config \
      nasm meson ninja-build cmake clang llvm zlib1g-dev libva-dev \
 && rm -rf /var/lib/apt/lists/*
WORKDIR /src
ARG FFMPEG_VERSION X264_COMMIT X264_TREE X265_VERSION DAV1D_VERSION NVCODEC_VERSION
COPY --from=fetch /sources/ /sources/
RUN set -eu; \
    for d in ffmpeg x264 x265 dav1d nvcodec; do mkdir "$d"; done; \
    tar -xJf "/sources/ffmpeg-${FFMPEG_VERSION}.tar.xz" -C ffmpeg --strip-components=1; \
    tar -xzf "/sources/x265_${X265_VERSION}.tar.gz" -C x265 --strip-components=1; \
    tar -xJf "/sources/x264-${X264_COMMIT}.tar.xz" -C x264 --strip-components=1; \
    tar -xJf "/sources/dav1d-${DAV1D_VERSION}.tar.xz" -C dav1d --strip-components=1; \
    tar -xzf "/sources/nv-codec-headers-${NVCODEC_VERSION}.tar.gz" -C nvcodec --strip-components=1; \
    cd x264; git init -q; git add -A -f; test "$(git write-tree)" = "$X264_TREE"; rm -rf .git

ENV PKG_CONFIG_PATH=/opt/deps/lib/pkgconfig
# Debian's zlib and GCC's libstdc++ (x265 is C++), statically:
# /opt/deps/lib is searched first and holds no libz.so or libstdc++.so.
RUN mkdir -p /opt/deps/lib && cp "/usr/lib/$(gcc -dumpmachine)/libz.a" /opt/deps/lib/ \
 && cp "$(g++ -print-file-name=libstdc++.a)" /opt/deps/lib/
RUN make -C nvcodec PREFIX=/opt/deps install
RUN cd x264 \
 && ./configure --prefix=/opt/deps --enable-static --enable-pic --disable-cli \
      --disable-opencl --disable-avs --disable-swscale --disable-lavf \
      --disable-ffms --disable-gpac --disable-lsmash \
 && make -j"$(nproc)" && make install
# x265: the Main 10 library first, then the 8-bit one linking it in, then
# one archive of both (as x265's build/linux/multilib.sh does, without the
# 12-bit library nothing uses). x265.pc's private libraries name
# libgcc_s, which would link it dynamically: dropped (ffmpeg links with
# -static-libgcc, below); the ldd check below catches anything else.
RUN set -eu; cd x265/build/linux; mkdir 8bit 10bit; \
    common="-DENABLE_SHARED=OFF -DENABLE_CLI=OFF -DENABLE_LIBNUMA=OFF -DCMAKE_BUILD_TYPE=Release"; \
    (cd 10bit && cmake ../../../source $common -DHIGH_BIT_DEPTH=ON -DEXPORT_C_API=OFF && make -j"$(nproc)"); \
    cd 8bit; ln -sf ../10bit/libx265.a libx265_main10.a; \
    cmake ../../../source $common -DCMAKE_INSTALL_PREFIX=/opt/deps -DLIB_INSTALL_DIR=lib \
      -DEXTRA_LIB="x265_main10.a" -DEXTRA_LINK_FLAGS=-L. -DLINKED_10BIT=ON; \
    make -j"$(nproc)"; mv libx265.a libx265_main.a; \
    printf 'CREATE libx265.a\nADDLIB libx265_main.a\nADDLIB libx265_main10.a\nSAVE\nEND\n' | ar -M; \
    mkdir -p /opt/deps/include /opt/deps/lib/pkgconfig; \
    cp libx265.a /opt/deps/lib/; cp ../../../source/x265.h x265_config.h /opt/deps/include/; \
    sed -e 's/ -lgcc_s//g' -e 's/-lgcc_s //g' x265.pc > /opt/deps/lib/pkgconfig/x265.pc; \
    cat /opt/deps/lib/pkgconfig/x265.pc; \
    grep -q 'Libs.private:.*-lstdc++' /opt/deps/lib/pkgconfig/x265.pc; \
    if grep -q gcc_s /opt/deps/lib/pkgconfig/x265.pc; then echo "x265.pc still names libgcc_s"; exit 1; fi
RUN cd dav1d \
 && meson setup build --prefix=/opt/deps --libdir=lib --buildtype=release \
      --default-library=static -Denable_tools=false -Denable_tests=false \
 && ninja -C build install

# The component lists. Names are configure's (mpegps is the "mpeg"
# demuxer, image_*_pipe the *_pipe ones, msmpeg4v3 the "msmpeg4" decoder,
# dca is DTS, movtext mov_text). Sources of each list:
#  demuxers   mediaFormats, imageFormats (args.go), subtitle files (tools.go)
#  decoders   transcodeDecoders (tools.go) for video; the image formats;
#             audio any HLS conversion may read (AAC, E-AC-3 and FLAC
#             outputs take every source: playback/decide.go); text
#             subtitles (tools.go); native av1 for the NVDEC path
#             (args_nvenc.go); dvvideo for frames of the dv container
#  encoders   tools.go requiredComponents plus h264_nvenc and h264_vaapi
#             (gpu.go hwBackends) and libx265 (encode.go checkX265:
#             encoded download levels)
#  muxers     segment/mp4 (HLS), framecrc (first-packet probe), webvtt,
#             mjpeg (images), null (the GPU start-up checks), sup (PGS
#             extraction: args_subimage.go)
#  filters    every name in the argument builders' filter graphs and the
#             goldens; null/anull are the CLI's own, as is crop (fftools
#             inserts it for container cropping, e.g. Matroska PixelCrop;
#             configure selects it anyway, listed so `need` checks it)
#  protocols  file (every input and output), pipe (framecrc to stdout)
#  parsers    what the allowed demuxers need to split the allowed codecs
#             (dvdsub: the mpeg demuxer splits a VobSub unit over its PES
#             packets, and the VobSub writer, vobsub.go, needs it whole)
#  bsfs       what the mp4 muxer and the decoders insert by themselves,
#             and mpeg4_unpack_bframes (HLS copy of MPEG-4 Part 2:
#             args_hls.go)
#  hwaccels   hwDecodeFormats (args_hw.go) for NVDEC and VA-API
# configure ignores a misspelt name in a list that matches something
# else, so every name is checked in config_components.h afterwards.
# -static-libgcc: the static libstdc++ (x265) calls the unwinder
# (_Unwind_*), which gcc's default link takes from libgcc_s.so (it links
# -lgcc_s --as-needed); this takes it from libgcc_eh.a instead, as the rest
# of libgcc. libmvec is glibc's vector maths library (libc6, in the
# runtime base image): x265 is built with -ffast-math, so GCC vectorises
# some log/log2/atan2 loops into calls to it (glibc's math-vector.h).
RUN set -eu; cd ffmpeg; \
    join() { echo "$*" | tr ' ' ','; }; \
    demuxers="mov matroska avi mpegts mpegps mpegvideo flv asf ogg dv wtv h264 hevc \
      srt ass webvtt \
      image_png_pipe image_jpeg_pipe image_webp_pipe gif image_gif_pipe image_bmp_pipe image_tiff_pipe"; \
    decoders="h264 hevc av1 libdav1d vp8 vp9 mpeg1video mpeg2video mpeg4 msmpeg4v3 vc1 wmv3 theora prores dvvideo \
      mjpeg png webp gif bmp tiff \
      aac aac_latm ac3 eac3 truehd mlp dca flac alac mp1 mp1float mp2 mp2float mp3 mp3float \
      opus vorbis wmav1 wmav2 wmapro wmalossless \
      pcm_alaw pcm_mulaw pcm_bluray pcm_dvd pcm_f32be pcm_f32le pcm_f64be pcm_f64le \
      pcm_s16be pcm_s16be_planar pcm_s16le pcm_s16le_planar pcm_s24be pcm_s24le pcm_s24le_planar \
      pcm_s32be pcm_s32le pcm_s32le_planar pcm_s8 pcm_u8 \
      subrip ass ssa webvtt movtext text"; \
    encoders="libx264 libx265 h264_nvenc h264_vaapi aac eac3 flac mjpeg webvtt"; \
    muxers="segment mp4 framecrc webvtt mjpeg null sup"; \
    filters="scale split format setsar transpose hflip vflip setpts trim bwdif color scale_cuda \
      scale_vaapi hwupload \
      atrim aresample aformat anullsrc asetpts amix null anull crop"; \
    protocols="file pipe"; \
    parsers="h264 hevc av1 vp8 vp9 mpegvideo mpeg4video vc1 aac aac_latm ac3 mlp dca flac mpegaudio \
      opus vorbis mjpeg png webp gif bmp dvdsub"; \
    bsfs="null aac_adtstoasc extract_extradata h264_mp4toannexb hevc_mp4toannexb \
      vp9_superframe vp9_superframe_split av1_frame_split av1_frame_merge mpeg4_unpack_bframes"; \
    hwaccels="h264_nvdec hevc_nvdec av1_nvdec vp9_nvdec vp8_nvdec mpeg2_nvdec \
      h264_vaapi hevc_vaapi av1_vaapi vp9_vaapi vp8_vaapi mpeg2_vaapi"; \
    ./configure --prefix=/opt/ffmpeg --pkg-config-flags=--static \
      --extra-cflags=-I/opt/deps/include --extra-ldflags="-L/opt/deps/lib -static-libgcc" \
      --extra-version=mediavault \
      --enable-gpl --enable-static --disable-shared \
      --disable-autodetect --disable-everything --disable-network \
      --disable-doc --disable-debug --disable-ffplay --disable-avdevice \
      --enable-pthreads --enable-iconv --enable-zlib \
      --enable-libx264 --enable-libx265 --enable-libdav1d \
      --enable-ffnvcodec --enable-cuda --enable-cuda-llvm --enable-nvenc --enable-nvdec \
      --enable-vaapi \
      --enable-demuxer="$(join $demuxers)" --enable-decoder="$(join $decoders)" \
      --enable-encoder="$(join $encoders)" --enable-muxer="$(join $muxers)" \
      --enable-filter="$(join $filters)" --enable-protocol="$(join $protocols)" \
      --enable-parser="$(join $parsers)" --enable-bsf="$(join $bsfs)" \
      --enable-hwaccel="$(join $hwaccels)" \
      > /tmp/configure.log 2>&1 || { tail -50 /tmp/configure.log ffbuild/config.log; exit 1; }; \
    cat /tmp/configure.log; \
    need() { kind=$1; shift; for n in "$@"; do \
      grep -qx "#define CONFIG_$(echo "${n}_${kind}" | tr a-z A-Z) 1" config_components.h \
        || { echo "configure did not enable the $kind $n"; exit 1; }; done; }; \
    need demuxer $demuxers; need decoder $decoders; need encoder $encoders; need muxer $muxers; \
    need filter $filters; need protocol $protocols; need parser $parsers; need bsf $bsfs; \
    need hwaccel $hwaccels; \
    make -j"$(nproc)"; make install; \
    strip /opt/ffmpeg/bin/ffmpeg /opt/ffmpeg/bin/ffprobe; \
    for b in /opt/ffmpeg/bin/*; do \
      if ldd "$b" | grep -vE 'linux-vdso|ld-linux|libc\.so|libm\.so|libmvec\.so\.1|libva\.so\.2|libva-drm\.so\.2|libdrm\.so\.2'; then echo "$b links more than glibc and libva"; exit 1; fi; \
    done
# Licence texts of everything linked into ffmpeg/ffprobe. glibc's and
# libgcc's come with the base image (/usr/share/doc).
# libstdc++ and libgcc (with its unwinder, libgcc_eh) are linked in
# statically, under GCC's runtime library exception (its text is in the
# base image's /usr/share/doc, as libgcc's).
RUN set -eu; L=/opt/licenses; mkdir -p $L/ffmpeg $L/x264 $L/x265 $L/dav1d $L/nv-codec-headers $L/zlib; \
    cp ffmpeg/COPYING.GPLv2 ffmpeg/COPYING.LGPLv2.1 ffmpeg/LICENSE.md $L/ffmpeg/; \
    cp x264/COPYING $L/x264/; \
    cp x265/COPYING $L/x265/; \
    cp dav1d/COPYING $L/dav1d/; \
    sed -n '1,/\*\//p' nvcodec/include/ffnvcodec/nvEncodeAPI.h > $L/nv-codec-headers/LICENSE; \
    cp /usr/share/doc/zlib1g/copyright $L/zlib/; \
    cp /sources/SHA256SUMS $L/SOURCES.SHA256SUMS

# ---- VA-API: libva and the user-space drivers, from Debian ----
# Each file is copied with every library it loads (ldd) but glibc's, to the
# directory the dynamic linker and libva look in (resolved, so /lib and
# /usr/lib agree), under its own name (the soname). The final stage copies
# the tree over the distroless base, which has the same Debian release's
# glibc.
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS vaapi
ARG TARGETARCH
RUN set -eu; \
    intel=; [ "$TARGETARCH" = amd64 ] && intel=intel-media-va-driver; \
    apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
      libva2 libva-drm2 mesa-va-drivers $intel \
 && rm -rf /var/lib/apt/lists/*
RUN set -eu; out=/opt/vaapi; \
    M=$(basename "$(dirname "$(readlink -f "$(ls /usr/lib/*-linux-gnu/libva.so.2 | head -1)")")"); \
    D=/usr/lib/$M/dri; mkdir -p "$out$D"; \
    drivers="radeonsi"; [ "$TARGETARCH" = amd64 ] && drivers="iHD radeonsi"; \
    for d in $drivers; do cp -L "$D/${d}_drv_video.so" "$out$D/"; done; \
    files="/usr/lib/$M/libva.so.2 /usr/lib/$M/libva-drm.so.2"; \
    for d in $drivers; do files="$files $D/${d}_drv_video.so"; done; \
    deps=$(for f in $files; do ldd "$f" | awk '$2 == "=>" && $3 ~ /^\// {print $3}'; done | sort -u); \
    if for f in $files; do ldd "$f"; done | grep 'not found'; then echo "a VA-API library is missing a dependency"; exit 1; fi; \
    for l in /usr/lib/$M/libva.so.2 /usr/lib/$M/libva-drm.so.2 $deps; do \
      case "$(basename "$l")" in libc.so.*|libm.so.*|libpthread.so.*|libdl.so.*|librt.so.*|ld-linux*|libresolv.so.*) continue;; esac; \
      dir=$(readlink -f "$(dirname "$l")"); mkdir -p "$out$dir"; cp -L "$l" "$out$dir/$(basename "$l")"; \
    done; \
    L=$out/usr/share/licenses/vaapi; mkdir -p "$L"; \
    for l in $files $deps; do dpkg -S "$(readlink -f "$l")" 2>/dev/null || dpkg -S "$l"; done \
      | cut -d: -f1 | sort -u | while read -r pkg; do \
        [ -f "/usr/share/doc/$pkg/copyright" ] && { mkdir -p "$L/$pkg"; cp "/usr/share/doc/$pkg/copyright" "$L/$pkg/"; }; \
        dpkg-query -W -f '${Package} ${Version}\n' "$pkg" >> "$L/PACKAGES"; \
      done; \
    sort -u -o "$L/PACKAGES" "$L/PACKAGES"; cat "$L/PACKAGES"; \
    find "$out" -type f | sort; du -sh "$out"

# ---- mediavault-media, cross-compiled on the build platform ----
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS worker
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY video ./video
COPY core ./core
COPY media ./media
COPY shared ./shared
WORKDIR /src/video
ARG TARGETOS TARGETARCH
# The version stamp, as for the server image (no .git in the context).
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH make build-worker VERSION="$VERSION"

# ---- the licence notice and source offer, which name the release ----
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS notice
ARG FFMPEG_VERSION X264_COMMIT X265_VERSION DAV1D_VERSION NVCODEC_VERSION
ARG VERSION=dev
ARG SOURCE_REPO=https://github.com/it-is-i-lobster-tail/MediaVault
RUN set -eu; \
    case "$VERSION" in v[0-9]*) where="$SOURCE_REPO/releases/tag/$VERSION";; \
      *) where="$SOURCE_REPO/releases (the release whose tag is this image's version; this build says $VERSION)";; esac; \
    printf '%s\n' \
      "ffmpeg and ffprobe in this image are FFmpeg ${FFMPEG_VERSION} built with libx264" \
      "(${X264_COMMIT}), libx265 ${X265_VERSION}, libdav1d ${DAV1D_VERSION}," \
      "nv-codec-headers ${NVCODEC_VERSION}, zlib and GCC's libstdc++." \
      "Because libx264 and libx265 are GPL, these binaries are licensed under" \
      "the GNU GPL version 2 or later (see ffmpeg/COPYING.GPLv2)." \
      "" \
      "Corresponding source: the exact upstream source tarballs they were built" \
      "from (FFmpeg, x264, x265, libdav1d, nv-codec-headers; checksums in" \
      "SOURCES.SHA256SUMS beside this file) and the Dockerfile that builds them" \
      "(mediavault-media.Dockerfile: the complete build script, configure options" \
      "included) are published as assets of the release of this image:" \
      "  $where" \
      "zlib is Debian's zlib1g-dev and libstdc++ the libstdc++ of Debian's g++" \
      "of the build image (Debian's source archive)." \
      "libva, the VA-API drivers and the libraries they load are Debian's" \
      "binary packages, unmodified; vaapi/PACKAGES names each with its version" \
      "(source: Debian's archive, snapshot.debian.org), with its copyright file." \
      "" \
      "Written offer: for at least three years after this image was last" \
      "distributed, anyone may obtain that same source from the MediaVault project" \
      "(open an issue at $SOURCE_REPO/issues) for no more than the cost of" \
      "providing it." \
      > /NOTICE

# ---- gotest: the mediaworker tests against this ffmpeg (make images-gotest) ----
# Not part of the image. Two runs, as a non-root user (some tests skip as
# root):
#  product  the worker's own ffmpeg/ffprobe runs (and every component
#           listing) go to this build, everything else (fixture
#           generation, test-side checks of the output) to Debian's full
#           ffmpeg; it must pass.
#  trimmed  this build for everything: lists the tests whose fixtures need
#           an encoder that only tests use; informative, never fails.
FROM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS gotest
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ffmpeg libva2 libva-drm2 \
 && rm -rf /var/lib/apt/lists/* \
 && useradd -m -u 1000 tester
COPY --from=ffmpeg /opt/ffmpeg/bin/ffmpeg /opt/ffmpeg/bin/ffprobe /opt/trimmed/
COPY video/deploy/docker/ffmpeg-route.sh /opt/route/ffmpeg
RUN ln -s ffmpeg /opt/route/ffprobe
USER tester
WORKDIR /home/tester/src
COPY --chown=tester go.mod go.sum ./
RUN go mod download
COPY --chown=tester video ./video
COPY --chown=tester core ./core
COPY --chown=tester media ./media
RUN go test -c -o /home/tester/mediaworker.test ./media/mediaworker
ARG GOTEST_FLAGS="-test.timeout=40m"
RUN cd media/mediaworker \
 && /opt/trimmed/ffmpeg -hide_banner -version | head -1 \
 && echo "== product run: the worker on this ffmpeg, fixtures on Debian's $(/usr/bin/ffmpeg -hide_banner -version | head -1)" \
 && PATH=/opt/route:$PATH /home/tester/mediaworker.test $GOTEST_FLAGS -test.v > /tmp/product.log 2>&1; rc=$?; \
    grep -E '^(--- FAIL|FAIL|ok|PASS)' /tmp/product.log | tail -40; \
    echo "skipped:"; grep -E '^ *--- SKIP' /tmp/product.log | sed -E 's/^ *--- SKIP: //; s/ \(.*//' | sort -u | tr '\n' ' '; echo; \
    echo "skip reasons:"; grep -ohE '[a-z0-9_]+_test\.go:[0-9]+: .*' /tmp/product.log | grep -E 'lacks|cannot|needs|MEDIAVAULT_TEST|not installed' | sort | uniq -c; \
    if [ $rc -ne 0 ]; then grep -E -B2 -A25 '^ *--- FAIL' /tmp/product.log | grep -vE ' INFO | WARN '; exit $rc; fi
RUN cd media/mediaworker \
 && echo "== trimmed run: this ffmpeg for everything (informative)" \
 && PATH=/opt/trimmed:$PATH /home/tester/mediaworker.test $GOTEST_FLAGS -test.v > /tmp/trimmed.log 2>&1; \
    echo "exit $?"; \
    echo "failed:"; grep -E '^ *--- FAIL' /tmp/trimmed.log | sed 's/ (.*//' | sort -u; \
    echo "why (fixture runs the trimmed build cannot do):"; \
    grep -oE "Unknown (input format|encoder)[^.]*|Unknown filter '[^']*'|No such filter: '[^']*'|Encoder not found|lacks the [a-z0-9_]+ [a-z]+" /tmp/trimmed.log | sort | uniq -c | sort -rn; \
    echo "skipped:"; grep -E '^ *--- SKIP' /tmp/trimmed.log | sed -E 's/^ *--- SKIP: //; s/ \(.*//' | sort -u | tr '\n' ' '; echo; \
    echo "skip reasons:"; grep -ohE '[a-z0-9_]+_test\.go:[0-9]+: .*' /tmp/trimmed.log | grep -E 'lacks|cannot|needs|MEDIAVAULT_TEST|not installed' | sort | uniq -c

# ---- final: distroless cc (glibc, libgcc), nonroot 65532 ----
FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd
COPY --from=ffmpeg /opt/ffmpeg/bin/ffmpeg /opt/ffmpeg/bin/ffprobe /usr/local/bin/
COPY --from=ffmpeg /opt/licenses /usr/share/licenses/
COPY --from=vaapi /opt/vaapi/ /
COPY --from=notice /NOTICE /usr/share/licenses/NOTICE
COPY --from=worker /src/video/bin/mediavault-media /mediavault-media
ARG VERSION=dev
LABEL org.opencontainers.image.version="$VERSION" \
      org.opencontainers.image.source="https://github.com/it-is-i-lobster-tail/MediaVault"
ENV MEDIAVAULT_MEDIA_FFMPEG=/usr/local/bin/ffmpeg \
    MEDIAVAULT_MEDIA_FFPROBE=/usr/local/bin/ffprobe
USER 65532:65532
EXPOSE 8081
ENTRYPOINT ["/mediavault-media"]
