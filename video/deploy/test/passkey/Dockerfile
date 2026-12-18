# syntax=docker/dockerfile:1@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183
#
# Test-only tooling for deploy/test/passkey.sh, never shipped: passkey-tools
# (the test CA, the TLS proxy, the fake SMTP relay) on the Go image, which
# also gives the client container a shell and curl. The script copies in the
# mediavaultctl of the MediaVault image under test.
FROM golang:1.27.5-trixie@sha256:0927a69e8e51ee2a7c8a9eebd81faf0dc9b363f3192a7e84f8c9b41635565f3c
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY video ./video
COPY core ./core
COPY media ./media
COPY shared ./shared
WORKDIR /src/video
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -o /usr/local/bin/passkey-tools ./deploy/test/passkey
