# CactusFS — build entry point.
#
# Every target below runs inside the pinned builder image (the `builder` stage
# of the Dockerfile), so each developer and CI use identical tool versions. The
# host needs only `make` and a container engine:
#
#   make check                  # the whole quality bar
#   make check ENGINE=podman    # the same, with Podman
#
# Plain `go build ./cmd/cactusfs`, `go test ./...` and `go vet ./...` work
# without make. Works with GNU Make 3.81 and later.

SHELL := /bin/sh
.DEFAULT_GOAL := help

MODULE        := github.com/albievan/cactusfs
ENGINE        ?= docker
# The engine's socket, passed to the builder. With ENGINE=podman it is
# Podman's API socket (podman.socket), root's or this user's: on a host that
# also runs Docker, Docker's socket would build with dockerd's classic builder,
# which the Dockerfile does not support.
ifeq ($(ENGINE),podman)
ENGINE_SOCKET ?= $(if $(filter 0,$(shell id -u 2>/dev/null)),/run/podman/podman.sock,$(XDG_RUNTIME_DIR)/podman/podman.sock)
else
ENGINE_SOCKET ?= /var/run/docker.sock
endif
IMAGE         ?= cactusfs
BUILDER_IMAGE ?= cactusfs-builder:local
CACHE_VOLUME  ?= cactusfs-builder-cache
NODE_VOLUME   ?= cactusfs-builder-node-modules
# Docker Hub's anonymous mirror, which every Docker Hub image make builds
# from or pulls - and so CI, whose runners reach Docker Hub's limit on
# anonymous pulls - comes through, by the same name and digest (PLAN BJ.8):
# the base images of the Dockerfile and of the earlier commits test-rolling
# builds (scripts/hub-mirror-args.sh, as --build-arg), the images the tests
# start (test/hubmirror) and the reaper of testcontainers-go
# (scripts/tc-reaper.sh). The Dockerfile itself names Docker Hub: a plain
# `docker build .`, and the deployment script's helm image, are unchanged.
# HUB_MIRROR= (empty) pulls everything from Docker Hub.
HUB_MIRROR    ?= mirror.gcr.io
export HUB_MIRROR
# The --build-arg's that move the Dockerfile's Docker Hub images to HUB_MIRROR.
HUB_BUILD_ARGS = $(shell HUB_MIRROR='$(HUB_MIRROR)' sh scripts/hub-mirror-args.sh < Dockerfile)

# Which build this is (scripts/buildid.sh). VERSION is the release, read from
# internal/buildinfo/VERSION, the one place it is set; BUILD numbers the build, by the
# count of commits; COMMIT is the commit, with -dirty when the tree has
# uncommitted changes. Each can be given: make image VERSION=1.0.0 BUILD=7.
# They are worked out here, on the host, and handed to the builder, which
# works them out itself only if it is started without them. Without git, or
# outside a repository, BUILD is 0 and COMMIT is empty - never an error.
BUILDINFO := $(MODULE)/internal/buildinfo
ifeq ($(strip $(VERSION)),)
VERSION := $(shell sh scripts/buildid.sh version)
endif
ifeq ($(strip $(BUILD)),)
BUILD := $(shell sh scripts/buildid.sh build)
endif
ifeq ($(origin COMMIT),undefined)
COMMIT := $(shell sh scripts/buildid.sh commit)
endif

# The rolling upgrade `make test-rolling` runs: the commit whose release the
# cluster starts from, and the test that upgrades it to this tree. They are
# a pair - a test asserts what THAT release registers, writes and answers, and
# fails when it is handed the image of another commit:
#   make test-rolling                                    # schema 4 to 5 (ADR-0023)
#   make test-rolling ROLLING_FROM_COMMIT=0b7d825 ROLLING_TEST=TestRollingUpgradeFromSchema3ToSchema4
# 84334a7 is the commit whose binary wrote the fixture of schema 4
# (test/integration/testdata/schema-4); 0b7d825 is the last whose
# MetadataVersion is 3. Both are handed to the builder, which runs the recipe.
# The upgrade to entry schema 10 (ADR-0041) is from build 403, whose
# MetadataVersion is 8:
#   make test-rolling ROLLING_FROM_COMMIT=9546745 ROLLING_TEST=TestRollingUpgradeFromSchema8ToSchema10
# The upgrade to entry schema 11 (ADR-0043) is from build 409, whose
# MetadataVersion is 10:
#   make test-rolling ROLLING_FROM_COMMIT=bd199f4 ROLLING_TEST=TestRollingUpgradeFromSchema10ToSchema11
# The upgrade to entry schema 12 (ADR-0039, ADR-0045) is from 0.9.0, build
# 414, whose MetadataVersion is 11:
#   make test-rolling ROLLING_FROM_COMMIT=9db867e ROLLING_TEST=TestRollingUpgradeFromSchema11ToSchema12
# The upgrade to entry schema 13 (ADR-0046) is from 0.10.0, build 429, and
# from 0.10.1, build 432, each of MetadataVersion 12:
#   make test-rolling ROLLING_FROM_COMMIT=ca18e29 ROLLING_TEST=TestRollingUpgradeFromSchema12ToSchema13
#   make test-rolling ROLLING_FROM_COMMIT=3ddece9 ROLLING_TEST=TestRollingUpgradeFromSchema12ToSchema13
# The upgrade to entry schema 14 (ADR-0047) is from 0.11.0, build 451, whose
# MetadataVersion is 13:
#   make test-rolling ROLLING_FROM_COMMIT=a9f2c31 ROLLING_TEST=TestRollingUpgradeFromSchema13ToSchema14
# The upgrade to entry schema 15 (ADR-0049) is from 0.12.0, build 456, whose
# MetadataVersion is 14:
#   make test-rolling ROLLING_FROM_COMMIT=c8ff36f ROLLING_TEST=TestRollingUpgradeFromSchema14ToSchema15
# The upgrade from schema 15 to 16 (PLAN AT.15, ADR-0051) starts from the last
# commit of Goal AS:
#   make test-rolling ROLLING_FROM_COMMIT=eab4be3 ROLLING_TEST=TestRollingUpgradeFromSchema15ToSchema16
# 0.13.0 ships schemas 15 and 16 together, so the upgrade a deployment makes
# is from 0.12.0, of schema 14, to 16:
#   make test-rolling ROLLING_FROM_COMMIT=c8ff36f ROLLING_TEST=TestRollingUpgradeFromSchema14ToSchema16
# The upgrade to entry schema 17 (PLAN AY.12, ADR-0053) is from 0.15.0, build
# 496, whose MetadataVersion is 16:
#   make test-rolling ROLLING_FROM_COMMIT=3d53fdc ROLLING_TEST=TestRollingUpgradeFromSchema16ToSchema17
# The upgrade to entry schema 18 (PLAN BN.7, BO.7, ADR-0056, ADR-0057) is from
# 0.21.4, build 519, the last release whose MetadataVersion is 17:
#   make test-rolling ROLLING_FROM_COMMIT=97dbea8 ROLLING_TEST=TestRollingUpgradeFromSchema17ToSchema18
# The upgrade to entry schema 19 (PLAN BQ.5-BQ.8, ADR-0058) is from 0.22.0,
# build 526, the last release whose MetadataVersion is 18:
#   make test-rolling ROLLING_FROM_COMMIT=c4eaaf45 ROLLING_TEST=TestRollingUpgradeFromSchema18ToSchema19
# The upgrade to entry schema 20 (PLAN BR.6, ADR-0059) is from 0.23.0, the
# last release whose MetadataVersion is 19:
#   make test-rolling ROLLING_FROM_COMMIT=aa6fbfc2 ROLLING_TEST=TestRollingUpgradeFromSchema19ToSchema20
ROLLING_FROM_COMMIT ?= 84334a7
ROLLING_TEST        ?= TestRollingUpgradeFromSchema4ToSchema5

# Targets that run inside the builder image.
BUILDER_TARGETS := gen settings-docs fmt fmt-check lint vet test cover test-int int-shards s3-compat \
	s3-compat-record test-chaos test-rolling test-k8s vuln contracts licences web-install web-lock web-check web-test \
	web-build build build-all image sbom sign-verify helm-lint observability-check verify-clone tidy \
	trusted-root policy-corpus brand-png deploy-check check check-without-int

.PHONY: help builder shell run up down clean release $(BUILDER_TARGETS)

help:
	@echo "CactusFS make targets (run inside the builder image; ENGINE=docker|podman):"
	@echo "  check          the quality bar: every gate below"
	@echo "  check-without-int  every gate but test-int, whose shards CI runs as jobs of their own"
	@echo "  fmt            format Go sources          fmt-check   fail on unformatted Go"
	@echo "  lint           golangci-lint              vet         go vet"
	@echo "  test           unit tests, fast           cover       unit tests + coverage gate"
	@echo "  test-int       integration tests          s3-compat   S3 compatibility vs baseline"
	@echo "  int-shards     every test of test/integration in exactly one shard (test/integration/shards.txt)"
	@echo "  vuln           govulncheck                licences    dependency licence allow-list; console notices file"
	@echo "  contracts      generated code + API contracts in sync"
	@echo "  web-check      console lint, typecheck, test"
	@echo "  web-test       console tests only, or those of WEB_TESTS=<files> (not part of check)"
	@echo "  build          cactusfs for this OS -> bin/"
	@echo "  build-all      six OS/arch targets -> dist/"
	@echo "  image          container images for linux/amd64 and linux/arm64 (< 100 MB)"
	@echo "  image-binaries the image's own binaries for linux/amd64 and linux/arm64 -> dist/image/"
	@echo "  image-from-binaries  an image of dist/image equals the product image (after image; with podman, on the host)"
	@echo "  sbom           SPDX SBOMs of both images and of the console's packages -> dist/sbom/ (after image)"
	@echo "  sign-verify    sign, attest and verify against a throw-away registry; what must be refused, is"
	@echo "  release        publish a release: the release workflow only, on a tag v<version>; refuses anywhere else"
	@echo "  helm-lint      lint and render the Helm chart"
	@echo "  deploy-check   deploy/deploy.sh: shfmt, dash -n, bash -n, and its harness against recording fakes"
	@echo "  observability-check  alerting rules and their tests, dashboards, the chart's monitoring templates"
	@echo "  verify-clone   prove a clean export builds with Go alone and with a container engine alone"
	@echo "  gen            regenerate code from API contracts, and the settings documents"
	@echo "  settings-docs  write deploy/cactusfs.env.example and the settings tables of README and ARCHITECTURE"
	@echo "  policy-corpus  write web/src/policy/testdata/corpus.json from the API's policy parsers"
	@echo "  tidy           go mod tidy                web-lock    rewrite web/pnpm-lock.yaml"
	@echo "  trusted-root   refresh Sigstore's trusted root the release verifier embeds (network; not part of check)"
	@echo "  brand-png      render docs/brand/favicon.svg to the PNG the emails carry (not part of check)"
	@echo "  run            run the standalone binary (host)   shell   open a shell in the builder"
	@echo "  up / down      4-node compose cluster     test-chaos  fault injection"
	@echo "  test-k8s       the Helm chart on k3s (a privileged container; not part of check)"
	@echo "  test-deploy    deploy/deploy.sh's lifecycle on this host's engine, standalone or DEPLOY_MODE=cluster (host; not part of check)"
	@echo "  clean          remove build output"

ifndef CACTUSFS_IN_BUILDER
# ------------------------------------------------------------------------------
# Host side: build the builder image and re-run the target inside it.
# ------------------------------------------------------------------------------

# The OS and architecture `make build` compiles for: this host, not the builder.
UNAME_S := $(shell uname -s 2>/dev/null || echo Windows)
UNAME_M := $(shell uname -m 2>/dev/null || echo x86_64)
ifeq ($(UNAME_S),Darwin)
HOST_GOOS := darwin
else ifeq ($(UNAME_S),Linux)
HOST_GOOS := linux
else
HOST_GOOS := windows
endif
ifneq (,$(filter $(UNAME_M),arm64 aarch64))
HOST_GOARCH := arm64
else
HOST_GOARCH := amd64
endif
ifeq ($(HOST_GOOS),windows)
EXE := .exe
endif

# On a machine that is shared, the builder can be held to a part of it:
#   make check BUILDER_LIMITS=--cpus=4,--memory=6g GO_P=2
# The limits are engine options, separated by commas (so none of them may
# hold a comma: write a range as 0-3). GO_P is how many packages Go builds and
# tests at once, and how many threads it runs. Nothing else of the caller's Go
# settings reaches the builder: GOFLAGS could narrow what the gates test.
BUILDER_LIMITS ?=
GO_P ?=
comma := ,

# The engine socket is passed through for targets that build images and, later,
# for testcontainers (ENGINE_SOCKET, above).
SOCKET_MOUNT := $(if $(wildcard $(ENGINE_SOCKET)),-v $(ENGINE_SOCKET):/var/run/docker.sock)
# The targets whose builder talks to the engine through that socket. Under
# ENGINE=podman a socket that is not there - podman.socket not started, or
# XDG_RUNTIME_DIR unset, which leaves /podman/podman.sock - would mount
# nothing and fail later, inside the builder, with a message about Docker; so
# naming one of them stops here instead. Other targets (help, fmt, lint, ...)
# do not need it.
ENGINE_SOCKET_TARGETS := check check-without-int test-int s3-compat s3-compat-record test-chaos test-rolling test-k8s \
	image image-binaries image-from-binaries sbom sign-verify verify-clone release
# test-deploy is not among them: its own image and LIFECYCLE_IMAGE paths use
# the podman CLI here, not the builder, and its binaries path runs `make
# image-binaries`, a make of its own that this guard checks.
#
# Off Linux, Podman runs in a Podman machine (a VM), and systemctl here has
# nothing to start. The socket to name is the machine's API socket as this
# host sees it - podman machine inspect's ConnectionInfo.PodmanSocket.Path, a
# socket the machine forwards to this host (on macOS) - so the guard still
# asks that the path be there: SOCKET_MOUNT mounts only a path this host can
# see, and a path seen only inside the VM would be left out of the builder
# anyway, to fail later as the guard is there to prevent.
ifeq ($(ENGINE),podman)
ifneq (,$(filter $(ENGINE_SOCKET_TARGETS),$(MAKECMDGOALS)))
ifeq (,$(wildcard $(ENGINE_SOCKET)))
ifeq ($(UNAME_S),Linux)
$(error ENGINE=podman: Podman's API socket '$(ENGINE_SOCKET)' is not there$(if $(XDG_RUNTIME_DIR),, (XDG_RUNTIME_DIR is not set)), and the builder of '$(filter $(ENGINE_SOCKET_TARGETS),$(MAKECMDGOALS))' needs the engine: start it (systemctl --user start podman.socket, or as root systemctl start podman.socket) or name it with ENGINE_SOCKET=<path>)
else
$(error ENGINE=podman: Podman's API socket '$(ENGINE_SOCKET)' is not there, and the builder of '$(filter $(ENGINE_SOCKET_TARGETS),$(MAKECMDGOALS))' needs the engine: on $(UNAME_S) Podman runs in a Podman machine - start it (podman machine start) and name its socket with ENGINE_SOCKET=<path>, the path podman machine inspect --format '{{.ConnectionInfo.PodmanSocket.Path}}' prints)
endif
endif
endif
endif
# Podman's Docker-compatible API has no BuildKit, so use the classic builder.
# Podman applies SELinux labels where Docker does not: on an enforcing host the
# builder could not read the bind-mounted tree. The builder is a throwaway
# development container, so its labelling is turned off rather than the tree
# relabelled (":z" would change the files' contexts on the host for good).
ifeq ($(ENGINE),podman)
BUILDKIT_ENV := -e DOCKER_BUILDKIT=0
BUILDER_LABEL := --security-opt label=disable
endif

BUILDER_RUN = $(ENGINE) run --rm $(BUILDER_LABEL) \
	-v "$(CURDIR)":/src -w /src \
	-v $(CACHE_VOLUME):/cache \
	-v $(NODE_VOLUME):/src/web/node_modules \
	$(SOCKET_MOUNT) $(BUILDKIT_ENV) $(subst $(comma), ,$(BUILDER_LIMITS)) \
	-e VERSION=$(VERSION) -e BUILD=$(BUILD) -e COMMIT=$(COMMIT) -e IMAGE=$(IMAGE) \
	-e HOST_GOOS=$(HOST_GOOS) -e HOST_GOARCH=$(HOST_GOARCH) \
	-e CONTRACT_BASE -e CACTUSFS_TEST_IMAGE \
	-e ROLLING_FROM_COMMIT=$(ROLLING_FROM_COMMIT) -e ROLLING_TEST=$(ROLLING_TEST) \
	-e INT_RUN='$(INT_RUN)' -e INT_SHARD='$(INT_SHARD)' -e WEB_TESTS='$(WEB_TESTS)' -e CHAOS_RUN='$(CHAOS_RUN)' \
	-e WEB_P='$(WEB_P)' -e HUB_MIRROR='$(HUB_MIRROR)' \
	$(if $(GO_P),-e GOFLAGS=-p=$(GO_P) -e GOMAXPROCS=$(GO_P))

builder:
	@echo "builder: $(BUILDER_IMAGE) ($(ENGINE))"
	@$(ENGINE) build --quiet --target builder $(HUB_BUILD_ARGS) -t $(BUILDER_IMAGE) . >/dev/null

$(BUILDER_TARGETS): builder
	@$(BUILDER_RUN) $(BUILDER_IMAGE) make $@

# The binaries of the product image, as files, for an image made from a
# folder of binaries (PLAN 10.2): dist/image/; and the check that such an
# image is the product image. Targets of their own, out of BUILDER_TARGETS;
# the check is part of `make check`.
.PHONY: image-binaries image-from-binaries
image-binaries: builder
	@$(BUILDER_RUN) $(BUILDER_IMAGE) make $@ $(if $(IMAGE_BINARIES_ARCHES),IMAGE_BINARIES_ARCHES="$(IMAGE_BINARIES_ARCHES)")

# The check builds with a named build context, which Podman's Docker API -
# all the builder can reach - does not have. With Podman it runs here, with
# the podman CLI (4.4 or later), as up and down do, on the images `make
# image` and `make image-binaries` made in the builder; and `make check`
# runs it before the builder's gates (whose own list leaves it out when
# BuildKit is off). With Docker it runs in the builder, through BuildKit.
ifeq ($(ENGINE),podman)
# Podman's Docker API builds every stage for the target platform, so its
# image-binaries makes the native architecture only (as test-deploy asks),
# and the check covers what was made, saying which it did not.
image-binaries image-from-binaries: IMAGE_BINARIES_ARCHES ?= $(HOST_GOARCH)
image-from-binaries: image image-binaries
	@ENGINE=podman IMAGE=$(IMAGE) VERSION=$(VERSION) BUILD=$(BUILD) COMMIT=$(COMMIT) IMAGE_BINARIES_ARCHES="$(IMAGE_BINARIES_ARCHES)" scripts/image-from-binaries.sh
check: image-from-binaries
else
image-from-binaries: builder
	@$(BUILDER_RUN) $(BUILDER_IMAGE) make $@
endif

shell: builder
	$(BUILDER_RUN) -it $(BUILDER_IMAGE) bash

# A release (scripts/release.sh --publish; PLAN 7.9, ADR-0021), after
# `make build-all image sbom`. It is for .github/workflows/release.yml and
# refuses everywhere else. Only this target hands the builder what says which
# workflow runs, what an OIDC token is asked for with and the registry's token
# - by name, so that no value is on a command line; no gate is given them.
RELEASE_ENV := -e GITHUB_ACTIONS -e GITHUB_REPOSITORY -e GITHUB_REF_TYPE -e GITHUB_REF_NAME \
	-e GITHUB_WORKFLOW_REF -e ACTIONS_ID_TOKEN_REQUEST_URL -e ACTIONS_ID_TOKEN_REQUEST_TOKEN \
	-e RELEASE_REGISTRY_USER -e RELEASE_REGISTRY_TOKEN

release: builder
	@$(BUILDER_RUN) $(RELEASE_ENV) $(BUILDER_IMAGE) make $@

# A development node on ./.data. The KMS passphrase comes from the environment:
#   CACTUSFS_KMS_PASSPHRASE='...' make run
run: build
	./bin/cactusfs$(EXE) server --dev-plaintext --data ./.data --kms local

# The four-node development cluster of deploy/compose/compose.yaml, with the
# engine's own compose (docker compose, or podman compose). The KMS passphrase
# comes from the environment and must be the same at every start:
#   export CACTUSFS_KMS_PASSPHRASE='...'; make up
# scripts/compose-secrets.sh writes it, and the root credentials when they are
# exported, into the files compose hands to the nodes as secrets.
# What else the cluster can be told is listed in deploy/compose/.env.example.
# A copy of it named deploy/compose/.env (git ignores it) is handed to compose
# when it exists, and only then: the cluster starts without one. A variable of
# the shell wins over the file.
# A share behind the backup volume (ADR-0058) is opt-in: with
# CACTUSFS_BACKUP_SHARE_TYPE set, in the shell or in that file,
# deploy/compose/compose.backup-share.yaml is given after compose.yaml.
COMPOSE_ENV_FILE := deploy/compose/.env
compose_env_value = $(or $($(1)),$(shell sed -n 's/^$(1)=\(..*\)/\1/p' $(COMPOSE_ENV_FILE) 2>/dev/null))
COMPOSE_BACKUP_SHARE := $(call compose_env_value,CACTUSFS_BACKUP_SHARE_TYPE)
COMPOSE := $(ENGINE) compose $(if $(wildcard $(COMPOSE_ENV_FILE)),--env-file $(COMPOSE_ENV_FILE)) -f deploy/compose/compose.yaml \
	$(if $(COMPOSE_BACKUP_SHARE),-f deploy/compose/compose.backup-share.yaml)

up:
	@scripts/compose-secrets.sh
	CACTUSFS_BUILD=$(BUILD) CACTUSFS_COMMIT=$(COMMIT) $(COMPOSE) up -d --build
	@echo "make up: S3 on https://localhost:9000 (node1), :9010, :9020, :9030 - see deploy/compose/compose.yaml"

# Stops the cluster and keeps its volumes. To delete the data as well:
#   $(ENGINE) compose -f deploy/compose/compose.yaml down --volumes
down:
	$(COMPOSE) down

# The lifecycle of a standalone deployment made by deploy/deploy.sh, against
# this host's engine (PLAN 10.5, test/deploy/lifecycle.sh): install, an
# object put and read back over TLS, an upgrade, status, uninstall,
# reinstall and purge. Host-side, as up and down are, and no part of `make
# check` (the harness of `make deploy-check` covers the script's logic with
# fakes). It builds the image of this host's architecture with the engine,
# unless LIFECYCLE_IMAGE names one that is there:
#   make test-deploy ENGINE=podman
#   make test-deploy LIFECYCLE_IMAGE=cactusfs:0.7.0-348-amd64
#   make test-deploy LIFECYCLE_SOURCE=binaries   (make image-binaries, then
#     the script builds the image from them: IMAGE_SOURCE=binaries)
# DEPLOY_MODE=cluster runs the lifecycle of a compose cluster of four nodes
# (PLAN 10.8): install, the round trip, an upgrade one node at a time with
# the object read all through it, uninstall, reinstall and purge:
#   make test-deploy DEPLOY_MODE=cluster ENGINE=podman
# What the lifecycle makes it removes again (the deployment by the script's
# own purge); see the script for its other settings (LIFECYCLE_*). The image
# this target builds, cactusfs-lifecycle:<version>-<build>, it removes when
# the run ends - and refuses to start when that tag is there already, so it
# never removes an image it did not build; with LIFECYCLE_KEEP=yes and a
# failed run it is kept with the deployment that uses it.
LIFECYCLE_IMAGE ?=
LIFECYCLE_BUILD_TAG := cactusfs-lifecycle:$(VERSION)-$(BUILD)
# The engine the image is built on, inspected and removed is the one
# lifecycle.sh deploys to: Docker through LIFECYCLE_CONTEXT (default:
# default), handed on to it, with the shell's DOCKER_HOST and DOCKER_CONTEXT
# left out, as lifecycle.sh leaves them out; or Podman.
LIFECYCLE_CONTEXT ?= default
ifeq ($(ENGINE),podman)
LIFECYCLE_ENGINE := podman
else
LIFECYCLE_ENGINE := env -u DOCKER_HOST -u DOCKER_CONTEXT docker --context $(LIFECYCLE_CONTEXT)
endif
DEPLOY_MODE ?= standalone
LIFECYCLE_RUN := ENGINE=$(ENGINE) LIFECYCLE_CONTEXT=$(LIFECYCLE_CONTEXT) LIFECYCLE_MODE=$(DEPLOY_MODE)
.PHONY: test-deploy
test-deploy:
ifeq ($(LIFECYCLE_SOURCE),binaries)
	@$(MAKE) --no-print-directory image-binaries ENGINE=$(ENGINE) $(if $(filter podman,$(ENGINE)),IMAGE_BINARIES_ARCHES=$(HOST_GOARCH))
	@$(LIFECYCLE_RUN) LIFECYCLE_SOURCE=binaries test/deploy/lifecycle.sh
else ifeq ($(strip $(LIFECYCLE_IMAGE)),)
	@if $(LIFECYCLE_ENGINE) image inspect $(LIFECYCLE_BUILD_TAG) >/dev/null 2>&1; then \
		echo "test-deploy: FAIL - $(LIFECYCLE_BUILD_TAG) is there already, and this target removes only an image it built: remove it, or name it with LIFECYCLE_IMAGE" >&2; \
		exit 1; \
	fi
	@echo "test-deploy: building $(LIFECYCLE_BUILD_TAG) for this host ($(ENGINE))"
	@$(LIFECYCLE_ENGINE) build --quiet $(HUB_BUILD_ARGS) --build-arg VERSION=$(VERSION) --build-arg BUILD=$(BUILD) --build-arg COMMIT=$(COMMIT) \
		-t $(LIFECYCLE_BUILD_TAG) . >/dev/null
	@status=0; \
	$(LIFECYCLE_RUN) LIFECYCLE_IMAGE=$(LIFECYCLE_BUILD_TAG) test/deploy/lifecycle.sh || status=$$?; \
	if [ "$$status" != 0 ] && [ "$${LIFECYCLE_KEEP:-no}" = yes ]; then \
		echo "test-deploy: LIFECYCLE_KEEP=yes: $(LIFECYCLE_BUILD_TAG) is kept"; \
	elif $(LIFECYCLE_ENGINE) image rm $(LIFECYCLE_BUILD_TAG) >/dev/null; then \
		echo "test-deploy: removed $(LIFECYCLE_BUILD_TAG), the image it built"; \
	else \
		echo "test-deploy: FAIL - could not remove $(LIFECYCLE_BUILD_TAG), the image it built" >&2; \
		status=1; \
	fi; \
	exit $$status
else
	@$(LIFECYCLE_RUN) LIFECYCLE_IMAGE=$(LIFECYCLE_IMAGE) test/deploy/lifecycle.sh
endif

clean: builder
	@$(BUILDER_RUN) $(BUILDER_IMAGE) rm -rf bin dist web/dist .cache

# The same targets on another machine, for when this one must not run
# containers (see scripts/remote.sh):
#   make remote-check REMOTE=user@host
# REMOTE_DIR is where the tree is copied to; REMOTE_VARS are make variables
# for that side, such as directories to keep the builder's caches in:
#   REMOTE_VARS="CACHE_VOLUME=/data/x/cache NODE_VOLUME=/data/x/node_modules"
remote-%:
	@REMOTE="$(REMOTE)" REMOTE_DIR="$(REMOTE_DIR)" scripts/remote.sh $* ENGINE=$(ENGINE) $(REMOTE_VARS)

else
# ------------------------------------------------------------------------------
# Builder side: the real recipes.
# ------------------------------------------------------------------------------

HOST_GOOS   ?= $(shell go env GOOS)
HOST_GOARCH ?= $(shell go env GOARCH)
PLATFORMS   := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64
GO_BUILD    := CGO_ENABLED=0 go build -trimpath -tags console \
	-ldflags "-s -w -X $(BUILDINFO).version=$(VERSION) -X $(BUILDINFO).build=$(BUILD) -X $(BUILDINFO).commit=$(COMMIT)"
GO_FILES     = $$(git ls-files -co --exclude-standard -- '*.go')
PNPM        := pnpm -C web

builder:
	@true

CHECK_GATES := fmt-check lint vet cover test-int s3-compat vuln contracts licences \
	web-check build-all image sbom sign-verify helm-lint deploy-check observability-check verify-clone

check: $(CHECK_GATES)
	@echo "make check: PASS"

# The quality bar of the job "make check" of CI and of the release workflow:
# every gate of check but test-int, which those workflows run in its shards,
# as jobs of their own (make test-int INT_SHARD=<shard>, PLAN BJ.1) - in one
# run it passes the 30 minutes a run of go test is given on GitHub's runners.
# In its place, int-shards: the shards hold every test, each once. Not a gate
# to run by hand in place of check.
check-without-int: $(filter-out test-int,$(CHECK_GATES)) int-shards
	@echo "make check-without-int: PASS (test-int: its shards are jobs of their own)"

# The web client is generated with a package of web/, so those are installed.
gen: web-install
	@scripts/gen.sh
	@scripts/settings-docs.sh

# The documents that list the settings, printed by the binary itself. Go is
# all it needs: scripts/settings-docs.sh runs outside the builder as well.
settings-docs:
	@scripts/settings-docs.sh

tidy:
	go mod tidy

# The corpus of the console's policy reader and writer (PLAN 9.7): the
# documents the API's parsers accept, from their fuzz seeds and a generator
# with a fixed seed. TestBuilderCorpusIsCurrent fails when it is stale.
policy-corpus:
	CACTUSFS_WRITE_CORPUS=1 go test -count=1 -run '^TestWriteBuilderCorpus$$' ./web/

# The trusted root of Sigstore's public-good instance that the verifier of
# releases embeds (internal/adapters/releases/sigstore/trusted_root.json;
# PLAN P.4, ADR-0029), fetched through Sigstore's TUF repository from the TUF
# root sigstore-go embeds, and checked by it. It asks the network, so it is no
# part of `make check`; run it when Sigstore rotates a key, and commit the file.
trusted-root:
	go run -tags tools ./internal/tools/trustedroot -out internal/adapters/releases/sigstore/trusted_root.json

# The PNG of the brand's icon that the emails carry inline (PLAN AT.4,
# ADR-0051): docs/brand/favicon.svg rendered, not redrawn, by a renderer of
# the standard library, at 96 x 96. Gmail and Outlook show no SVG in a
# message. Go is all it needs; run it when the master changes, and commit
# both copies (TestTheMarkIsTheCommittedRendering holds them equal).
brand-png:
	go run -tags tools ./internal/tools/brandpng -in docs/brand/favicon.svg -size 96 \
		-out docs/brand/cactusfs-mail-mark.png -out internal/adapters/mail/brand/mark.png

fmt:
	go tool gofumpt -w $(GO_FILES)
	go tool goimports -w -local $(MODULE) $(GO_FILES)

fmt-check:
	@scripts/fmt-check.sh

lint: web-build
	@scripts/no-bypass.sh
	golangci-lint run ./...
	@echo "lint: PASS"

# With the console tag the built console is embedded, so it must be built.
vet: web-build
	go vet ./...
	go vet -tags=integration,fixturegen,s3compat,s3tools,chaos,console,rollingupgrade,k8s,deployscript,deployrender ./...
	@echo "vet: PASS"

test:
	go test -race -count=1 -timeout 30m ./...

cover:
	@scripts/coverage.sh

# The cluster tests run containers of the product image; they build it
# themselves, from this tree, unless CACTUSFS_TEST_IMAGE names one.
# INT_RUN narrows the run to the tests of test/integration whose names match
# it (go test -run), verbosely, and fails when none does:
#   make test-int INT_RUN=TestBucketNotifications
# INT_SHARD runs one shard (PLAN BJ.1): the tests test/integration/shards.txt
# puts in it, verbosely, so that a run records what each test took; or, with
# INT_SHARD=others, the integration build of every other package. CI and the
# release workflow run each shard as a job of their own; together the shards
# run what the run without INT_SHARD runs:
#   make test-int INT_SHARD=2
# Without INT_RUN and INT_SHARD - and so in `make check`, which refuses both -
# test-int runs the same shards one after another (PLAN BJ.10), each a run of
# go test with its own 30 minutes, every shard even when one before it failed,
# and fails at the end when any did, naming them: every test still runs once,
# and no run nears the limit the one run over ./... reached. It fails at once
# when the list of shards names none of test/integration, only "others" or
# nothing. int-shards (scripts/int-shards.sh) fails when a test of test/integration is in no
# shard or in two, or a workflow's job "int" does
# not run every shard as it is, or the release's publish does not need it;
# every form of test-int runs it first, after scripts/int-shards-test.sh, which
# tries each way it must fail (PLAN BJ.4). The packages of INT_SHARD=others
# are scripts/int-shards.sh others, which fails when go list does.
ifneq ($(and $(INT_RUN),$(filter check check-without-int,$(MAKECMDGOALS))),)
$(error INT_RUN narrows test-int to some tests; make check runs every one - unset it)
endif
ifneq ($(and $(INT_SHARD),$(filter check check-without-int,$(MAKECMDGOALS))),)
$(error INT_SHARD narrows test-int to one shard; make check runs every one - unset it)
endif
ifneq ($(and $(INT_RUN),$(INT_SHARD)),)
$(error INT_RUN and INT_SHARD both narrow test-int - name one of them)
endif
int-shards:
	@scripts/int-shards-test.sh
	@scripts/int-shards.sh check

# The reaper image of testcontainers-go, through HUB_MIRROR, before the
# targets whose tests start containers (scripts/tc-reaper.sh; it never fails).
.PHONY: tc-reaper
tc-reaper:
	@scripts/tc-reaper.sh

test-int: int-shards tc-reaper
ifneq ($(INT_RUN),)
	@go test -tags=integration -list '$(INT_RUN)' ./test/integration/ | grep -q '^Test' || \
		{ echo "test-int: FAIL - no test of test/integration matches $(INT_RUN): nothing would run" >&2; exit 1; }
	go test -race -count=1 -timeout 30m -v -tags=integration -run '$(INT_RUN)' ./test/integration/
	@echo "test-int: PASS ($(INT_RUN) only)"
else ifeq ($(INT_SHARD),others)
	pkgs=$$(scripts/int-shards.sh others) && \
		go test -race -count=1 -timeout 30m -tags=integration $$pkgs
	@echo "test-int: PASS (shard others: every package but test/integration)"
else ifneq ($(INT_SHARD),)
	@scripts/int-shards.sh regex '$(INT_SHARD)' >/dev/null
	go test -race -count=1 -timeout 30m -v -tags=integration \
		-run "$$(scripts/int-shards.sh regex '$(INT_SHARD)')" ./test/integration/
	@echo "test-int: PASS (shard $(INT_SHARD) of test/integration)"
else
	@failed=; shards=$$(scripts/int-shards.sh shards) || exit 1; \
	named=$$(printf '%s\n' $$shards | grep -cvx -e others -e ''); \
	if [ "$$named" -eq 0 ]; then \
		echo "test-int: FAIL - scripts/int-shards.sh shards names no shard of test/integration (got: '$$shards'): nothing of it would run" >&2; \
		exit 1; \
	fi; \
	for s in $$shards; do \
		echo "test-int: shard $$s"; \
		if [ "$$s" = others ]; then \
			pkgs=$$(scripts/int-shards.sh others) && \
			go test -race -count=1 -timeout 30m -tags=integration $$pkgs || \
				failed="$$failed $$s"; \
		else \
			re=$$(scripts/int-shards.sh regex "$$s") && \
			go test -race -count=1 -timeout 30m -tags=integration -run "$$re" ./test/integration/ || \
				failed="$$failed $$s"; \
		fi; \
	done; \
	if [ -n "$$failed" ]; then echo "test-int: FAIL - shards:$$failed" >&2; exit 1; fi
	@echo "test-int: PASS (every shard, one after another)"
endif

s3-compat: tc-reaper
	@scripts/s3compat.sh check

s3-compat-record:
	@scripts/s3compat.sh record

# Fault injection. Against the built binary: corrupt and delete shards, wipe
# drives, kill the process during writes. Against a cluster of containers:
# kill nodes during writes, kill the leader, partition the network, take two
# nodes away, corrupt and delete shards on other nodes. Must pass before a
# milestone that touches the write path, quorum, Raft or healing is marked done.
# CHAOS_RUN, when set, runs only the tests it matches (go test -run), verbosely,
# for working on one; it is not the gate, which runs them all:
#   make test-chaos CHAOS_RUN=TestBackupsUnderFaults
test-chaos: tc-reaper
	go test -count=1 -tags=chaos -timeout 40m $(if $(CHAOS_RUN),-v -run '$(CHAOS_RUN)') ./test/chaos/...
	@echo "test-chaos: PASS$(if $(CHAOS_RUN), (only $(CHAOS_RUN)))"

# A rolling upgrade with the binaries themselves: three voters of the release
# before this entry schema - built here from the history of the repository,
# which is why this is not part of `make check`: a clean export has none -
# and a fourth node of this tree, upgraded one at a time (ADR-0019, ADR-0023).
# Must pass before a release that raises the entry schema is rolled out.
# Which release, and which test upgrades it: ROLLING_FROM_COMMIT and
# ROLLING_TEST, above. The test is run by its name as a prefix, so that a test
# that bears the name of an upgrade and says more of it runs with it; that the
# test of the name itself is there is asked first.
# It says `docker`, as the gates' own scripts do: inside the builder image that
# is the client of whichever engine's socket was passed through.
test-rolling: tc-reaper
	@go test -tags=integration,rollingupgrade -list '^$(ROLLING_TEST)$$' ./test/integration/ | \
		grep -qx '$(ROLLING_TEST)' || \
		{ echo "test-rolling: FAIL - no test $(ROLLING_TEST) in test/integration: nothing would run" >&2; exit 1; }
	git archive $(ROLLING_FROM_COMMIT) | docker build --quiet \
		$$(git show $(ROLLING_FROM_COMMIT):Dockerfile | scripts/hub-mirror-args.sh) \
		-t cactusfs-test:rolling-from - >/dev/null
	CACTUSFS_TEST_IMAGE_ROLLING_FROM=cactusfs-test:rolling-from CACTUSFS_TEST_ROLLING_FROM_COMMIT=$(ROLLING_FROM_COMMIT) \
		go test -race -count=1 -timeout 40m \
		-tags=integration,rollingupgrade -run '$(ROLLING_TEST)' ./test/integration/
	@echo "test-rolling: PASS ($(ROLLING_FROM_COMMIT) to this tree, $(ROLLING_TEST))"

# The Helm chart on a real Kubernetes: k3s in one container, the chart
# installed with the image this tree builds, in a namespace that enforces the
# restricted Pod Security Standard. No part of `make check`: k3s needs a
# privileged container, which a rootless engine does not give. The image is
# built first and four nodes start on one machine; the upgrade from the
# console (TestUpgradeOnK3s) builds a second image and waits out the
# upgrader's ten minutes for a node that does not come up: 100 minutes, and
# the CI job is given 120. Verbose: what each step saw and how long it took
# is the record of a run.
test-k8s: tc-reaper
	go test -v -count=1 -tags=k8s -timeout 100m ./test/k8s/...
	@echo "test-k8s: PASS"

vuln:
	go tool govulncheck ./...
	@echo "vuln: PASS"

contracts: web-install
	@scripts/contracts.sh

# After the console is built: its notices file (web/dist/notices.txt, PLAN
# X.5) must be what notices.mjs gives for the installed tree - it is
# generated deterministically, so this holds the build's plugin and the gate
# to one output - and must be in what a binary built with the console embeds.
licences: web-build
	@scripts/licences.sh

web-install:
	@$(PNPM) install --frozen-lockfile --store-dir /cache/pnpm

# Rewrites web/pnpm-lock.yaml after a change to web/package.json.
web-lock:
	$(PNPM) install --lockfile-only --store-dir /cache/pnpm

# WEB_P, when set, is how many test files vitest runs at once (its
# --maxWorkers); unset, vitest picks (CPUs - 1). On a host whose builder VM is
# busy with other work, fewer workers keep each test within its own timeout:
# every test still runs, and no timeout changes (PLAN BJ.9).
#   make check GO_P=2 WEB_P=3
WEB_P ?=
WEB_P_VALID := $(shell printf '%s\n' '$(subst ','',$(WEB_P))' | grep -Ex '[1-9][0-9]*%?')
ifneq ($(WEB_P),)
ifneq ($(WEB_P_VALID),$(WEB_P))
$(error WEB_P must be a positive whole number of workers, or a percentage such as 50%)
endif
endif
WEB_WORKERS = $(if $(WEB_P),--maxWorkers=$(WEB_P))

web-check: web-install
	$(PNPM) lint
	$(PNPM) typecheck
	$(PNPM) test $(WEB_WORKERS)
	@echo "web-check: PASS"

# The console's tests alone, without lint and typecheck - all of them, or the
# files WEB_TESTS names, for working on a test (PLAN BJ.9). Not a gate:
# web-check runs every test.
#   make web-test WEB_TESTS='src/preview/malicious.test.ts'
web-test: web-install
	$(PNPM) test $(WEB_WORKERS) $(WEB_TESTS)

web-build: web-install
	$(PNPM) build

build: web-build
	GOOS=$(HOST_GOOS) GOARCH=$(HOST_GOARCH) $(GO_BUILD) \
		-o bin/cactusfs$(if $(filter windows,$(HOST_GOOS)),.exe) ./cmd/cactusfs

build-all: web-build
	@set -e; for platform in $(PLATFORMS); do \
		os=$${platform%/*}; arch=$${platform#*/}; ext=; \
		if [ "$$os" = windows ]; then ext=.exe; fi; \
		echo "build-all: $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch $(GO_BUILD) -o "dist/cactusfs-$$os-$$arch$$ext" ./cmd/cactusfs; \
	done; \
	echo "build-all: PASS"

image:
	@VERSION=$(VERSION) BUILD=$(BUILD) COMMIT=$(COMMIT) scripts/image.sh

# dist/image/linux-{amd64,arm64}/cactusfs, SHA256SUMS and BUILDINFO, exported
# from the Dockerfile's image-binaries stage: the product image's binaries,
# never those of build-all (ADR-0033 section 5). Any engine.
.PHONY: image-binaries image-from-binaries
image-binaries:
	@VERSION=$(VERSION) BUILD=$(BUILD) COMMIT=$(COMMIT) IMAGE_BINARIES_ARCHES="$(IMAGE_BINARIES_ARCHES)" scripts/image-binaries.sh

# An image made of dist/image by the Dockerfile's from-binaries stage is the
# product image that `make image` made (scripts/image-from-binaries.sh),
# through BuildKit. With ENGINE=podman the builder gets DOCKER_BUILDKIT=0 and
# the host runs the check with the podman CLI instead (see the host side);
# here it would fail, saying so - it is never passed over.
image-from-binaries: image image-binaries
	@ENGINE=docker VERSION=$(VERSION) BUILD=$(BUILD) COMMIT=$(COMMIT) scripts/image-from-binaries.sh

# A gate of `make check`, added here rather than on the line of check; with
# Podman the host side runs it.
ifneq ($(DOCKER_BUILDKIT),0)
check: image-from-binaries
endif

# The SBOMs of the images `make image` made, and of web/pnpm-lock.yaml, as
# SPDX JSON in dist/sbom/ (ADR-0021). Run `make image` first.
sbom:
	@VERSION=$(VERSION) BUILD=$(BUILD) scripts/sbom.sh

# Signing and verifying, offline: a throw-away registry, a key pair made for
# the run, signatures and SBOM attestations by digest, the refusals that must
# be refusals, and the rehearsal of a release (scripts/release.sh --dry-run).
sign-verify: sbom
	@VERSION=$(VERSION) BUILD=$(BUILD) scripts/sign-verify.sh

# See the host side: the release workflow, and nobody else.
release:
	@VERSION=$(VERSION) BUILD=$(BUILD) COMMIT=$(COMMIT) scripts/release.sh --publish

helm-lint:
	@scripts/helm-lint.sh
	@CACTUSFS_KMS_PASSPHRASE=only-to-render-the-file docker compose -f deploy/compose/compose.yaml config --quiet
	@CACTUSFS_KMS_PASSPHRASE=only-to-render-the-file CACTUSFS_BACKUP_SHARE_TYPE=nfs CACTUSFS_BACKUP_SHARE_DEVICE=:/exports/backup \
		docker compose -f deploy/compose/compose.yaml -f deploy/compose/compose.backup-share.yaml config --quiet
	@echo "compose: deploy/compose/compose.yaml is valid, alone and with compose.backup-share.yaml"

# The deployment script, deploy/deploy.sh (PLAN 10.1, 10.9): shfmt's POSIX
# format, dash -n and bash -n on every shell file of deploy/, and the harness
# of test/deploy, which runs the real script under dash and bash against
# recording fakes of docker, podman, nerdctl, kubectl, ssh, k3s, curl and
# helm - no engine, cluster or network - and renders every Kubernetes profile
# of test/deploy/testdata/k8s with the builder's helm, judged by kubeconform
# -strict against the builder's schemas (tag deployrender).
deploy-check:
	@scripts/deploy-check.sh

# The observability pack of deploy/observability and the chart's templates for
# the Prometheus Operator: promtool on the rules and their tests, the
# dashboards, and a Go test that holds every metric they name to the registry.
observability-check:
	@scripts/observability.sh

verify-clone:
	@scripts/verify-clone.sh

endif
