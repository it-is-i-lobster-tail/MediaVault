.PHONY: build build-server build-mediavault build-worker test lint generate images image-cuemarkd image-cuemarkd-media image-mediavault images-smoke images-gotest image-sources passkey-test
export CGO_ENABLED=0

# Reproducible: -trimpath drops paths, -buildid= the build ID; the VCS stamp is
# the commit. Two builds of one commit are identical (CI job `reproducible`).
# VERSION, when set, is stamped instead (images and releases, which build
# without .git).
LDFLAGS := -s -w -buildid=$(if $(VERSION), -X github.com/it-is-i-lobster-tail/mediavault/video/servercmd.Version=$(VERSION))
GOBUILD = go build -trimpath -ldflags='$(LDFLAGS)'

build:
	$(GOBUILD) -o bin/ ./cmd/...

# One binary per image, with the flags of build.
build-server:
	$(GOBUILD) -o bin/ ./cmd/cuemarkd ./cmd/cuemarkdctl

# The one server (core/cmd/mediavault) with the command-line client.
build-mediavault:
	$(GOBUILD) -o bin/ ../core/cmd/mediavault ./cmd/cuemarkdctl

build-worker:
	$(GOBUILD) -o bin/ ./cmd/cuemarkd-media

# core holds the sign-in, database and mail packages the video server runs
# on, so they are tested and generated with it.
test:
	go test ./... ../core/... ../webApp/host/... ../media/worker/... ../media/mediaworker/...

lint:
	go vet ./... ../core/... ../webApp/host/... ../media/worker/... ../media/mediaworker/...
	go tool staticcheck ./... ../core/... ../webApp/host/... ../media/worker/... ../media/mediaworker/...

generate:
	go generate ./... ../core/...
	for f in internal/*/sqlc.yaml ../core/*/sqlc.yaml; do go tool sqlc generate -f "$$f"; done

# Container images for the local platform, as cuemarkd:dev and
# cuemarkd-media:dev. The worker image builds ffmpeg (about 10 minutes the
# first time; Docker's cache keeps it after).
IMAGE_TAG ?= dev
IMAGE_VERSION ?= dev-$(shell git rev-parse --short=12 HEAD 2>/dev/null)
DOCKER_BUILD ?= docker build

images: image-cuemarkd image-cuemarkd-media image-mediavault

image-mediavault:
	$(DOCKER_BUILD) -f ../core/deploy/docker/mediavault.Dockerfile --build-arg VERSION=$(IMAGE_VERSION) -t mediavault:$(IMAGE_TAG) ..

image-cuemarkd:
	$(DOCKER_BUILD) -f deploy/docker/cuemarkd.Dockerfile --build-arg VERSION=$(IMAGE_VERSION) -t cuemarkd:$(IMAGE_TAG) ..

image-cuemarkd-media:
	$(DOCKER_BUILD) -f deploy/docker/cuemarkd-media.Dockerfile --build-arg VERSION=$(IMAGE_VERSION) -t cuemarkd-media:$(IMAGE_TAG) ..

# The verified source tarballs the worker's ffmpeg is built from, with
# SHA256SUMS, into dist/sources (what a release publishes for the GPL).
image-sources:
	$(DOCKER_BUILD) -f deploy/docker/cuemarkd-media.Dockerfile --target sources --output type=local,dest=dist/sources ..

# Both images together under the hardened docker run settings, the worker's
# start-up check and a cuemarkdctl smoke (deploy/test/images-smoke.sh).
images-smoke: images
	deploy/test/images-smoke.sh cuemarkd:$(IMAGE_TAG) cuemarkd-media:$(IMAGE_TAG)

# Passkeys end to end under the host name cuemarkd.test behind a TLS proxy,
# all in Docker (deploy/test/passkey.sh).
passkey-test: image-cuemarkd
	deploy/test/passkey.sh cuemarkd:$(IMAGE_TAG)

# The mediaworker package tests against the image's ffmpeg (the
# gotest target of the worker Dockerfile).
images-gotest:
	$(DOCKER_BUILD) -f deploy/docker/cuemarkd-media.Dockerfile --target gotest --progress plain ..
