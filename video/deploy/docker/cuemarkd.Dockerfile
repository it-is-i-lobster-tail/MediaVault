# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# The server image: cuemarkd and cuemarkdctl, static (CGO_ENABLED=0), on
# distroless static, nonroot 65532, no shell. Probe with
# `cuemarkd healthcheck` where an exec probe is needed.
#
# Build from the MediaVault repository root:
#   docker build -f video/deploy/docker/cuemarkd.Dockerfile -t cuemarkd:dev .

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
# The version stamp (no .git in the context, so no VCS stamp).
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH make build-server VERSION="$VERSION"

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /src/video/bin/cuemarkd /src/video/bin/cuemarkdctl /
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/cuemarkd", "healthcheck"]
ENTRYPOINT ["/cuemarkd"]
CMD ["serve"]
