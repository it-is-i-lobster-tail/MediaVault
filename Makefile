# MediaVault developer and CI entry points for music, audiobooks and
# podcasts. `make help` lists targets. video/ has its own Makefile, which
# also tests core/.

SHELL := bash
.SHELLFLAGS := -euo pipefail -c
.DEFAULT_GOAL := help
MAKEFLAGS += --no-builtin-rules

# Official golang image, pinned by multi-arch index digest. Bump together with go.mod.
GO_IMAGE ?= golang:1.27.5-bookworm@sha256:d4287285014a0f2664e06158c254c19ac707abbdc2120e66cf6a5b6b6d29ed8f

GO ?= go

AUDIO_PKGS := ./music/... ./audiobooks/... ./podcasts/... ./shared/... ./media/audiotranscode/...

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*## "} /^[a-zA-Z0-9_-]+:.*## / {printf "  \033[36m%-20s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)

.PHONY: test vet race fuzz-smoke vulncheck
test: ## go test the audio packages (podfeed confinement tests need Linux)
	$(GO) test $(AUDIO_PKGS)

vet: ## go vet the audio packages
	$(GO) vet $(AUDIO_PKGS)

race: ## go test -race the audio packages
	$(GO) test -race $(AUDIO_PKGS)

FUZZTIME ?= 10s
fuzz-smoke: ## Run every audio-side Fuzz* target briefly (FUZZTIME=10s)
	shared/fuzzsmoke/fuzz-smoke.sh "$(FUZZTIME)" $(AUDIO_PKGS)

GOVULNCHECK_VERSION ?= v1.11.0
vulncheck: ## govulncheck ./... (pinned version)
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

.PHONY: fixtures fixtures-offline fixtures-synthetic
fixtures: ## Download + verify the open-licensed corpus and build library roots
	shared/audiofixtures/fetch-fixtures.sh

fixtures-offline: ## Same, from shared/audiofixtures/cache/downloads only (no network)
	shared/audiofixtures/fetch-fixtures.sh --offline

fixtures-synthetic: ## Generate the tiny ffmpeg-only fixture set (seconds)
	shared/audiofixtures/fetch-fixtures.sh --synthetic

.PHONY: lint shellcheck
lint: shellcheck ## shellcheck our scripts, actionlint the workflows
	actionlint .github/workflows/*.yml

shellcheck:
	shellcheck shared/audiofixtures/*.sh shared/fuzzsmoke/*.sh shared/audiocore/api/lint.sh
