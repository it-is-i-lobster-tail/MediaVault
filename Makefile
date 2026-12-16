# NeptoneD developer and CI entry points. `make help` lists targets.
#
# Everything Docker-related is named neptone-* and the compose project is
# neptone-dev. These targets never stop, remove or prune anything else.

SHELL := bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help
MAKEFLAGS += --no-builtin-rules

# Official golang image, pinned by multi-arch index digest. Bump together with go.mod.
GO_IMAGE ?= golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f
NEPTONE_IMAGE_TAG ?= dev
TOOLBOX := neptone-toolbox:$(NEPTONE_IMAGE_TAG)
export GO_IMAGE NEPTONE_IMAGE_TAG

# Fixture set mounted into the dev stack: synthetic (CI default, seconds) or
# real (open-licensed corpus, `make fixtures`). NEPTONE_MEDIA_ROOT and
# NEPTONE_PODCAST_BUNDLES override the paths entirely.
FIXTURE_SET ?= synthetic
export FIXTURE_SET

# One shared named volume for the Go module and build caches.
GO_CACHE_VOLUME := neptone-dev-gocache
UID_GID := $(shell id -u):$(shell id -g)
RUN_TOOLBOX = docker run --rm --init --name neptone-dev-$(1)-$$$$ \
	--user $(UID_GID) -e HOME=/tmp -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/mod \
	-e GOFLAGS=-buildvcs=false -e GOTOOLCHAIN=local \
	-v $(GO_CACHE_VOLUME):/cache -v "$(CURDIR)":/src -w /src $(TOOLBOX)

GO ?= go

# The audio side of MediaVault (music, audiobooks, podcasts and what they
# share). video/ has its own Makefile.
AUDIO_PKGS := ./audio/... ./music/... ./audiobooks/... ./podcasts/... ./shared/... ./media/audiotranscode/... ./webApp/server/...

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

# ---------------------------------------------------------------- Go (host) --
.PHONY: test vet race fuzz-smoke vulncheck
test: ## go test the audio packages on the host (podfeed confinement tests need Linux)
	$(GO) test $(AUDIO_PKGS)

vet: ## go vet the audio packages on the host
	$(GO) vet $(AUDIO_PKGS)

race: ## go test -race the audio packages on the host
	$(GO) test -race $(AUDIO_PKGS)

FUZZTIME ?= 10s
fuzz-smoke: ## Run every audio-side Fuzz* target briefly (FUZZTIME=10s)
	audio/scripts/fuzz-smoke.sh "$(FUZZTIME)" $(AUDIO_PKGS)

GOVULNCHECK_VERSION ?= v1.11.0
vulncheck: ## govulncheck ./... (pinned version)
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

# ------------------------------------------------------------ Go (Linux) --
PG_TEST_IMAGE ?= neptone-postgres-test:local
.PHONY: test-postgres18
test-postgres18: ## Isolated Go/libpq compatibility gate for the PostgreSQL 18 TLS profile
	docker build -t $(PG_TEST_IMAGE) audio/deploy/tests/postgres18
	docker run --rm --network none --tmpfs /tmp:rw,nosuid,nodev,mode=1777 $(PG_TEST_IMAGE)

PG_APP_IMAGE ?= neptone-pg-app:$(NEPTONE_IMAGE_TAG)
PG_BUILD = docker build --build-arg FFMPEG_IMAGE=neptone-ffmpeg:$(NEPTONE_IMAGE_TAG) -f audio/deploy/images/Dockerfile.postgres18
.PHONY: test-postgres-app postgres-api
test-postgres-app: toolbox ## Run live PostgreSQL 18 application contracts in a private network namespace
	$(PG_BUILD) --build-arg TOOLBOX=$(TOOLBOX) --target integration -t $(PG_APP_IMAGE) .
	docker run --rm --network none --tmpfs /tmp:rw,nosuid,nodev,mode=1777 $(PG_APP_IMAGE)

postgres-api: toolbox ## Build the optional PostgreSQL-enabled API (SQLite remains the default)
	$(PG_BUILD) --build-arg NEPTONE_REVISION=$(shell git rev-parse HEAD) --target api -t neptone-api-postgres:$(NEPTONE_IMAGE_TAG) .

.PHONY: toolbox test-linux pilots go-cache-volume
toolbox: ## Build the Linux toolbox image (Go + ffmpeg + python3)
	audio/scripts/build-images.sh toolbox

go-cache-volume:
	@docker volume inspect $(GO_CACHE_VOLUME) >/dev/null 2>&1 || docker volume create --label org.neptone.dev=true $(GO_CACHE_VOLUME) >/dev/null
	@docker run --rm --name neptone-dev-cacheperm-$$$$ --user 0 -v $(GO_CACHE_VOLUME):/cache $(TOOLBOX) \
		sh -c 'mkdir -p /cache/mod /cache/go-build && chown -R $(UID_GID) /cache'

TESTFLAGS ?=
test-linux: toolbox go-cache-volume ## go vet, go test and go test -race inside Linux, real-ffmpeg tests against the production ffmpeg (TESTFLAGS=-count=1 bypasses the cache)
	$(call RUN_TOOLBOX,test) sh -c 'go version && go vet $(AUDIO_PKGS) && NEPTONE_REQUIRE_FFMPEG=1 go test $(TESTFLAGS) $(AUDIO_PKGS) && NEPTONE_REQUIRE_FFMPEG=1 go test -race $(TESTFLAGS) $(AUDIO_PKGS)'

pilots: toolbox go-cache-volume ## Run the local, podcast, music and transcode pilots inside Linux
	$(call RUN_TOOLBOX,pilots) sh -c './audio/scripts/local-pilot.sh && ./audio/scripts/podcast-pilot.sh && ./audio/scripts/music-pilot.sh && ./audio/scripts/transcode-pilot.sh'

# Music at scale: import a generated 50k-track manifest and a changed
# re-import, time list/sort/search/sync pages and print their query plans.
SCALE ?= 50000
.PHONY: test-scale
test-scale: toolbox go-cache-volume ## Music import and query bounds at SCALE generated tracks (default 50000)
	$(call RUN_TOOLBOX,scale) sh -c 'NEPTONE_SCALE=$(SCALE) NEPTONE_SCALE_PLANS=1 go test -count=1 -v -timeout 30m -run "^TestImportScale$$" ./music && \
		NEPTONE_SCALE_MANIFEST=1 NEPTONE_SCALE_SCAN=1 go test -count=1 -v -timeout 20m -run "AtScale$$" ./shared/catalog'

# Music against a fixture corpus (CORPUS_SET=real by default, from `make
# fixtures`; synthetic works too): the scanner + module test and the music
# pilot over the corpus's music-main root. Skips when the corpus is absent.
# FIXTURE_CACHE names the corpus cache (default audio/fixtures/cache); it is
# mounted read-only, so another worktree's cache can be used in place.
CORPUS_SET ?= real
FIXTURE_CACHE ?= audio/fixtures/cache
.PHONY: test-corpus
test-corpus: toolbox go-cache-volume ## Scan, import and pilot music over $(FIXTURE_CACHE)/$(CORPUS_SET) (skips when absent)
	@if [[ ! -f "$(FIXTURE_CACHE)/$(CORPUS_SET)/libraries/music-main/.neptone-library" ]]; then \
		echo "test-corpus: SKIP, no $(FIXTURE_CACHE)/$(CORPUS_SET)/libraries (run make fixtures)"; exit 0; fi; \
	docker run --rm --init --name neptone-dev-corpus-$$$$ \
		--user $(UID_GID) -e HOME=/tmp -e GOCACHE=/cache/go-build -e GOMODCACHE=/cache/mod \
		-e GOFLAGS=-buildvcs=false -e GOTOOLCHAIN=local \
		-v $(GO_CACHE_VOLUME):/cache -v "$(CURDIR)":/src -v "$(abspath $(FIXTURE_CACHE))":/fixtures:ro -w /src $(TOOLBOX) \
		sh -c 'NEPTONE_CORPUS=/fixtures/$(CORPUS_SET)/libraries go test -count=1 -v -run "^TestCorpus$$" ./music && \
		NEPTONE_MUSIC_FIXTURES=/fixtures/$(CORPUS_SET)/libraries/music-main ./audio/scripts/music-pilot.sh'

# --------------------------------------------------------------- fixtures --
.PHONY: fixtures fixtures-offline fixtures-synthetic
fixtures: ## Download + verify the open-licensed corpus and build library roots
	audio/scripts/fetch-fixtures.sh

fixtures-offline: ## Same, from audio/fixtures/cache/downloads only (no network)
	audio/scripts/fetch-fixtures.sh --offline

fixtures-synthetic: ## Generate the tiny ffmpeg-only fixture set (seconds)
	audio/scripts/fetch-fixtures.sh --synthetic

# ----------------------------------------------------------------- images --
.PHONY: images
images: ## Build production images (api, indexer, podcast-*) and dev images
	audio/scripts/build-images.sh all

# -------------------------------------------------------------- dev stack --
.PHONY: dev dev-down dev-clean dev-logs dev-ps scan smoke e2e-smoke enroll-code enroll-test
# Ports (loopback only): API 127.0.0.1:18443, enrollment 127.0.0.1:18444.
dev: images go-cache-volume ## Start the compose stack (neptone-dev) and prove strict mTLS works
	audio/scripts/dev-stack.sh up

dev-down: ## Stop the stack (keeps volumes: state, PKI, enrolled devices)
	audio/scripts/dev-stack.sh down

dev-clean: ## Stop the stack and delete its neptone-dev_* volumes and test credentials
	audio/scripts/dev-stack.sh clean

dev-logs: ## Follow API logs
	audio/scripts/dev-stack.sh logs

dev-ps: ## Show stack status
	audio/scripts/dev-stack.sh ps

scan: ## Re-run the catalog indexer and podcast inspection against the fixtures
	audio/scripts/dev-stack.sh scan

smoke: go-cache-volume ## Smoke test the running stack: books, podcasts, music, enrollment, refusals
	audio/scripts/dev-stack.sh smoke

ACCOUNT ?=
DEVICE ?=
enroll-code: ## Print a neptone://enroll?... code for the simulator (ACCOUNT=<name> DEVICE=<label>)
	@[[ -n "$(ACCOUNT)" && -n "$(DEVICE)" ]] || { echo "usage: make enroll-code ACCOUNT=<name> DEVICE=<label>" >&2; exit 2; }
	@scripts/dev-stack.sh enroll-code "$(ACCOUNT)" "$(DEVICE)"

enroll-test: ## Redeem a fresh code with neptone-pki, /v1/me, renew, revoke (+ host redeem via 127.0.0.1)
	audio/scripts/dev-stack.sh enroll-test

e2e-smoke: ## Pilots (Linux, incl. music) + bring up the dev stack (runs the full smoke)
	$(MAKE) pilots
	$(MAKE) dev

# ------------------------------------------------------------ system tests --
# Black-box scenarios against one compose stack (audio/e2e/README via audio/docs/testing.md):
# project neptone-systest, loopback ports 48543-48545, images :systest. Only
# neptone-systest* containers and volumes are created or removed.
.PHONY: e2e e2e-postgres e2e-up e2e-run e2e-down e2e-images
E2E_ENV = NEPTONE_IMAGE_TAG=$(E2E_IMAGE_TAG) NEPTONE_COMPOSE_PROJECT=$(E2E_PROJECT) \
	NEPTONE_API_PORT=$(E2E_API_PORT) NEPTONE_ENROLL_PORT=$(E2E_ENROLL_PORT) NEPTONE_CONSOLE_PORT=$(E2E_CONSOLE_PORT) \
	FIXTURE_SET=$(E2E_FIXTURE_SET)
E2E_IMAGE_TAG ?= systest
E2E_PROJECT ?= neptone-systest
E2E_API_PORT ?= 48543
E2E_ENROLL_PORT ?= 48544
E2E_CONSOLE_PORT ?= 48545
# E2E_FULL=1 (long variants, 10-minute soak) runs on the real corpus unless
# FIXTURE_SET is given explicitly. E2E_FIXTURE_CACHE points at an audio/fixtures/cache.
E2E_FIXTURE_SET = $(if $(filter command line environment,$(origin FIXTURE_SET)),$(FIXTURE_SET),$(if $(filter 1,$(E2E_FULL)),real,synthetic))
SCENARIO ?=

e2e-images: ## Build the neptone-*:systest images the system tests run
	NEPTONE_IMAGE_TAG=$(E2E_IMAGE_TAG) audio/scripts/build-images.sh all

e2e-postgres: e2e-images ## Run the same system suite on PostgreSQL 18 using the production API image
	$(MAKE) postgres-api NEPTONE_IMAGE_TAG=$(E2E_IMAGE_TAG)
	$(E2E_ENV) E2E_POSTGRES=1 SCENARIO="$(SCENARIO)" audio/e2e/stack.sh all

e2e: e2e-images ## System tests: fresh stack, every scenario, artifacts in audio/e2e/artifacts, tear down (E2E_KEEP=1 keeps it)
	$(E2E_ENV) SCENARIO="$(SCENARIO)" audio/e2e/stack.sh all

e2e-up: e2e-images ## Start a fresh system-test stack (neptone-systest)
	$(E2E_ENV) audio/e2e/stack.sh up

e2e-run: ## Run scenarios on the running stack: make e2e-run SCENARIO=02,08 (all when empty)
	$(E2E_ENV) audio/e2e/stack.sh run "$(SCENARIO)"

e2e-down: ## Remove the system-test stack, its volumes and audio/e2e/.work
	$(E2E_ENV) audio/e2e/stack.sh down

# ---------------------------------------------------------------- console --
# Admin console (audio/docs/console.md): React app in webApp/client/, embedded into
# audio/cmd/neptone-console. npm runs with the committed lockfile only.
CONSOLE_DIR := webApp/client
NPM := npm --prefix $(CONSOLE_DIR)

.PHONY: console-deps console-gen console-check console-lint console-test console-build console-image console-e2e console console-renew
console-deps: ## Install the console's pinned npm dependencies (npm ci, lockfile only)
	@[[ -d $(CONSOLE_DIR)/node_modules ]] || $(NPM) ci --ignore-scripts --no-audit --no-fund

console-gen: console-deps ## Regenerate webApp/client/src/api/schema.d.ts from audio/api/neptone.yaml
	$(NPM) run gen:api

console-check: console-deps ## Fail if the generated API client is stale (CI drift check)
	$(NPM) run check:api

console-lint: console-deps ## ESLint + TypeScript type-check of the console app
	$(NPM) run lint
	$(NPM) run typecheck

console-test: console-deps ## Vitest suite + Go console tests (race) + short fuzz of the matchers
	$(NPM) test
	$(GO) test -race ./webApp/server/... ./audio/cmd/neptone-console/...
	$(GO) test -run '^$$' -fuzz '^FuzzMatch$$' -fuzztime 5s ./webApp/server
	$(GO) test -run '^$$' -fuzz '^FuzzSessionCookie$$' -fuzztime 5s ./webApp/server

console-build: console-deps ## Build the web app into the Go embed dir, then bin/neptone-console
	$(NPM) run build
	$(GO) build -trimpath -o bin/neptone-console ./audio/cmd/neptone-console

console-image: ## Build the neptone-console:$(NEPTONE_IMAGE_TAG) image
	audio/scripts/build-images.sh console

console: console-image ## (Re)provision and start the console on the running dev stack
	audio/scripts/dev-stack.sh console

console-renew: ## Re-sign the console's browser and API certificates now (running dev stack)
	audio/scripts/dev-stack.sh console-renew

# Isolated stack (project neptone-console-e2e, ports 28443-28445) + Playwright.
console-e2e: console-deps ## Playwright against a fresh compose stack (CONSOLE_E2E_KEEP=1 keeps it)
	webApp/client/e2e/run.sh

# ------------------------------------------------------------------ lint --
# Every script, pilots included.
SHELL_SCRIPTS := $(wildcard audio/scripts/*.sh) $(wildcard audio/deploy/compose/bin/*.sh) $(wildcard audio/deploy/images/*.sh) $(wildcard audio/deploy/tests/*.sh) $(wildcard audio/deploy/tests/kind/*.sh) $(wildcard audio/deploy/tests/postgres18/*.sh) $(wildcard audio/e2e/*.sh)

.PHONY: lint shellcheck
lint: shellcheck ## shellcheck our scripts, actionlint the workflow
	actionlint .github/workflows/*.yml

shellcheck:
	shellcheck $(SHELL_SCRIPTS)

# ------------------------------------------------------------------ chart --
# Helm chart (audio/deploy/helm/neptone, audio/docs/kubernetes.md). Tools are pinned and
# checksum-verified by audio/deploy/tests/tools.sh into audio/deploy/tests/.tools; the
# offline suite needs python3 + PyYAML, and Go for the binary config checks.
.PHONY: chart-tools chart-test chart-golden chart-kind chart-kind-clean
chart-tools: ## Download the pinned helm, kubeconform, conftest and schemas
	audio/deploy/tests/tools.sh

chart-test: chart-tools ## Offline chart tests: lint, render matrix, kubeconform, policy, golden configs, real-binary config checks, negative cases
	python3 audio/deploy/tests/test_chart.py -v

chart-golden: chart-tools ## Rewrite audio/deploy/tests/golden after an intended config change
	UPDATE_GOLDEN=1 python3 audio/deploy/tests/test_chart.py Golden

CHART_IMAGE_TAG ?= helm
chart-kind: ## Throwaway kind cluster neptone-chart-test: images (CHART_IMAGE_TAG=helm), dev PKI, install, smoke, delete
	NEPTONE_IMAGE_TAG=$(CHART_IMAGE_TAG) audio/deploy/tests/kind/run.sh

chart-kind-clean: ## Delete the neptone-chart-test kind cluster if a run left it behind
	audio/deploy/tests/kind/run.sh clean
