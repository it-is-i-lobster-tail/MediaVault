# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# Test-only image for deploy/test/kind.sh, never shipped: the smoke driver
# (deploy/test/images-smoke: the in-cluster smoke, the TLS fake issuer and
# the network probes), with the mediavaultctl of the MediaVault image under
# test and the worker image's ffprobe (for `check playback`), both taken
# from the named build context `bins`:
#
#   docker build -f video/deploy/test/kind-driver.Dockerfile --build-context bins=DIR .
#
# That ffprobe links libva, libva-drm and libdrm (the worker image's ffmpeg
# is built with VA-API), which the distroless base lacks: they come from
# the same Debian release's packages, as the worker image's do, so the
# driver can run the ffprobe of the current and of the previous release.
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY video ./video
COPY core ./core
COPY media ./media
COPY shared ./shared
WORKDIR /src/video
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -o /out/ ./deploy/test/images-smoke

# libva and what it loads, but glibc, at the path the dynamic linker
# searches (resolved, so /lib and /usr/lib agree).
FROM debian:trixie-slim@sha256:8aa5a7bf5a1955bddbe7d74fcdd0b91ab30e74362a8b73af672b0481b35b44a0 AS libva
RUN apt-get update \
 && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends libva2 libva-drm2 \
 && rm -rf /var/lib/apt/lists/*
RUN set -eu; out=/opt/libva; \
    libs=$(ls /usr/lib/*-linux-gnu/libva.so.2 /usr/lib/*-linux-gnu/libva-drm.so.2); \
    if for f in $libs; do ldd "$f"; done | grep 'not found'; then echo "libva is missing a dependency"; exit 1; fi; \
    for l in $libs $(for f in $libs; do ldd "$f" | awk '$2 == "=>" && $3 ~ /^\// {print $3}'; done | sort -u); do \
      case "$(basename "$l")" in libc.so.*|libm.so.*|libpthread.so.*|libdl.so.*|librt.so.*|ld-linux*) continue;; esac; \
      dir=$(readlink -f "$(dirname "$l")"); mkdir -p "$out$dir"; cp -L "$l" "$out$dir/$(basename "$l")"; \
    done; \
    find "$out" -type f | sort

FROM gcr.io/distroless/cc-debian13:nonroot@sha256:147226966a55b5d45e282d5c504872f2b0abcc2ef2a3a7eba44f8e175f872bdd
COPY --from=build /out/images-smoke /usr/local/bin/
COPY --from=bins mediavaultctl ffprobe /usr/local/bin/
COPY --from=libva /opt/libva/ /
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/images-smoke"]
