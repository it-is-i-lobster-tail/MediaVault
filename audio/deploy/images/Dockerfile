# BuildKit multi-stage image. Supply a digest-pinned Linux Go 1.27.5 builder image
# with gcc, make, pkg-config, xz, binutils and libc static archives. zlib and
# libopus are built from pinned sources in the ffprobe-build stage.
ARG BUILDER_IMAGE
FROM ${BUILDER_IMAGE} AS go-src
WORKDIR /src
ENV GOTOOLCHAIN=local CGO_ENABLED=0
COPY go.mod go.sum ./
RUN go version | grep -q 'go1\.27\.5 linux/' && go mod download && go mod verify
COPY audio ./audio
COPY music ./music
COPY audiobooks ./audiobooks
COPY podcasts ./podcasts
COPY shared ./shared
COPY core/introspect ./core/introspect
COPY webApp/server ./webApp/server

FROM go-src AS api-build
# Source revision reported by GET /v1/admin/system (audio/scripts/build-images.sh).
ARG NEPTONE_REVISION=unknown
RUN --network=none go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w -X github.com/it-is-i-lobster-tail/mediavault/audio/core.Revision=${NEPTONE_REVISION}" -o /out/neptone-api ./audio/cmd/neptone-api

FROM go-src AS scanner-build
RUN --network=none go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w" -o /out/neptone-indexer ./audio/cmd/neptone-indexer

FROM ${BUILDER_IMAGE} AS ffprobe-build
COPY audio/deploy/images/build-ffprobe.sh /build-ffprobe.sh
COPY audio/deploy/images/source/ffmpeg-9.1.tar.xz audio/deploy/images/source/opus-1.6.1.tar.gz audio/deploy/images/source/zlib-1.4.tar.gz /src/
RUN --network=none sh /build-ffprobe.sh /src/ffmpeg-9.1.tar.xz /out /src/opus-1.6.1.tar.gz /src/zlib-1.4.tar.gz

# The static ffmpeg + ffprobe pair alone: the dev toolbox copies it so `make
# test-linux` and `make pilots` exercise exactly the production binaries.
FROM scratch AS ffmpeg
COPY --from=ffprobe-build /out/ /opt/neptone/

FROM scratch AS api
COPY --from=api-build /out/neptone-api /usr/local/bin/neptone-api
# Transcoding and artwork: transcode.ffmpeg/ffprobe = /usr/bin/ffmpeg, /usr/bin/ffprobe.
COPY --from=ffprobe-build /out/ffmpeg /out/ffprobe /usr/bin/
COPY --from=ffprobe-build /out/ffmpeg-LGPL-2.1.txt /out/opus-COPYING.txt /out/zlib-LICENSE.txt /licenses/
ENV PATH=/usr/local/bin:/usr/bin TMPDIR=/var/run/neptone
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/neptone-api"]
CMD ["serve"]

FROM scratch AS indexer
COPY --from=scanner-build /out/neptone-indexer /usr/local/bin/neptone-indexer
COPY --from=ffprobe-build /out/ffmpeg /out/ffprobe /usr/bin/
COPY --from=ffprobe-build /out/ffmpeg-LGPL-2.1.txt /out/opus-COPYING.txt /out/zlib-LICENSE.txt /licenses/
ENV PATH=/usr/local/bin:/usr/bin TMPDIR=/tmp
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/neptone-indexer"]

FROM go-src AS podcast-indexer-build
RUN --network=none go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w" -o /out/neptone-podcast-indexer ./audio/cmd/neptone-podcast-indexer

FROM scratch AS podcast-indexer
COPY --from=podcast-indexer-build /out/neptone-podcast-indexer /usr/local/bin/neptone-podcast-indexer
COPY --from=ffprobe-build /out/ffprobe /usr/bin/ffprobe
COPY --from=ffprobe-build /out/ffmpeg-LGPL-2.1.txt /out/opus-COPYING.txt /out/zlib-LICENSE.txt /licenses/
ENV PATH=/usr/local/bin:/usr/bin TMPDIR=/tmp
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/neptone-podcast-indexer"]

FROM go-src AS podcast-collector-build
RUN --network=none go build -mod=readonly -trimpath -buildvcs=false -ldflags="-s -w" -o /out/neptone-podcast-collector ./audio/cmd/neptone-podcast-collector

FROM scratch AS podcast-collector
COPY --from=podcast-collector-build /out/neptone-podcast-collector /usr/local/bin/neptone-podcast-collector
ENV PATH=/usr/local/bin TMPDIR=/tmp
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/neptone-podcast-collector"]
