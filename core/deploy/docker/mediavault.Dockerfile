# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# The server image: mediavault (the one server and its admin commands),
# mediavaultctl (the API's command-line client) and the web app's build, on
# distroless static, nonroot 65532, no shell. Probe with
# `mediavault healthcheck` where an exec probe is needed.
#
# Build from the MediaVault repository root:
#   docker build -f core/deploy/docker/mediavault.Dockerfile -t mediavault:dev .

# The web app: the admin console and the media pages, one static build.
# --ignore-scripts: no dependency's install script runs.
FROM --platform=$BUILDPLATFORM node:24-trixie-slim@sha256:dba4ec110a0d6a2f5c030319586a231e634325e344b80577e25f9cbf303aa6f7 AS web
WORKDIR /src/webApp/client
COPY webApp/client/package.json webApp/client/package-lock.json ./
RUN --mount=type=cache,target=/root/.npm npm ci --ignore-scripts
COPY webApp/client ./
RUN npm run build

FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY core ./core
COPY video ./video
COPY music ./music
COPY audiobooks ./audiobooks
COPY podcasts ./podcasts
COPY shared ./shared
COPY media ./media
COPY webApp/host ./webApp/host
WORKDIR /src/video
ARG TARGETOS TARGETARCH
# The version stamp (no .git in the context, so no VCS stamp).
ARG VERSION=dev
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH make build-mediavault VERSION="$VERSION"

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --from=build /src/video/bin/mediavault /src/video/bin/mediavaultctl /
COPY --from=web /src/webApp/client/dist /web
ENV MEDIAVAULT_WEB_DIR=/web
USER 65532:65532
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["/mediavault", "healthcheck"]
ENTRYPOINT ["/mediavault"]
CMD ["serve"]
