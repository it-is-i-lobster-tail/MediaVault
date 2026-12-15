.PHONY: build build-server build-worker test lint generate images image-cuemarkd image-cuemarkd-media images-smoke images-gotest image-sources passkey-test
export CGO_ENABLED=0

# Reproducible: -trimpath drops paths, -buildid= the build ID; the VCS stamp is
# the commit. Two builds of one commit are identical (CI job `reproducible`).
# VERSION, when set, is stamped instead (images and releases, which build
# without .git).
LDFLAGS := -s -w -buildid=$(if $(VERSION), -X main.version=$(VERSION))
GOBUILD = go build -trimpath -ldflags='$(LDFLAGS)'

build:
	$(GOBUILD) -o bin/ ./cmd/...

# One binary per image, with the flags of build.
build-server:
	$(GOBUILD) -o bin/ ./cmd/cuemarkd ./cmd/cuemarkdctl

build-worker:
	$(GOBUILD) -o bin/ ./cmd/cuemarkd-media

test:
	go test ./...

lint:
	go vet ./...
	go tool staticcheck ./...

generate:
	go generate ./...

# Container images for the local platform, as cuemarkd:dev and
# cuemarkd-media:dev. The worker image builds ffmpeg (about 10 minutes the
# first time; Docker's cache keeps it after).
IMAGE_TAG ?= dev
IMAGE_VERSION ?= dev-$(shell git rev-parse --short=12 HEAD 2>/dev/null)
DOCKER_BUILD ?= docker build

images: image-cuemarkd image-cuemarkd-media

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
