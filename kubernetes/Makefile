# SPDX-FileCopyrightText: SAP SE or an SAP affiliate company and IronCore contributors
# SPDX-License-Identifier: Apache-2.0

# The control plane of sandboxes on Kubernetes (ADR 0070): its Go module,
# the admin UI that feos-admin embeds, the CRDs and the images. Run it here,
# or from the repository's root as make -C kubernetes <target>.

# The toolchain go.mod names; go downloads it when it is not there.
GO ?= go
NPM ?= npm
# The tools build with that toolchain too, instead of go fetching the
# newest one their own go.mod allows.
GO_TOOLCHAIN = $(shell $(GO) env GOVERSION)

# The images live with FeOS's others, as feos-node's (deploy/gardener),
# tagged with the commit's sha7, which is the programs' version too.
REGISTRY ?= ghcr.io/gardenlinux/feos
TAG ?= $(shell git rev-parse --short=7 HEAD)
# The programs .ko.yaml builds into images, each named after its directory:
# $(REGISTRY)/<name>:$(TAG).
IMAGES := feos-controller-manager feos-admin mesh-demo
KO_ENV = KO_DOCKER_REPO=$(REGISTRY) VERSION=$(TAG)
# The source label links a new package to the repository, whose workflow
# token then may push it.
KO_FLAGS = --base-import-paths --tags $(TAG) \
	--image-label org.opencontainers.image.source=https://github.com/gardenlinux/FeOS

# The tools, in bin/, each under its version's name, so that a new version
# is installed.
LOCALBIN ?= $(CURDIR)/bin
CONTROLLER_GEN_VERSION ?= v0.23.0
KO_VERSION ?= v0.19.1
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen-$(CONTROLLER_GEN_VERSION)
KO ?= $(LOCALBIN)/ko-$(KO_VERSION)

##@ General

.PHONY: help
help: ## Show this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: build test lint crds openapi apidocs

build: ## Build every package of the module.
	$(GO) build ./...

test: ## All Go tests, with the race detector.
	$(GO) test -race ./...

lint: ## gofmt and go vet.
	@out=$$(gofmt -l api cmd hack internal); \
	if [ -n "$$out" ]; then echo "gofmt: $$out"; exit 1; fi
	$(GO) vet ./...

crds: $(CONTROLLER_GEN) ## Generate the CRDs (deploy/crds) and the deepcopy functions from api/.
	$(CONTROLLER_GEN) object crd paths=./api/... output:crd:artifacts:config=deploy/crds

apidocs: ## Write the field tables of docs/architecture/api.html from the CRDs (make crds first).
	$(GO) run ./hack/apidocs docs/architecture/api.html deploy/crds

openapi: ## Write the sandbox API's OpenAPI document, docs/architecture/sandbox-api.openapi.json, from its routes.
	$(GO) run ./hack/openapi docs/architecture/sandbox-api.openapi.json

##@ Admin UI

.PHONY: ui ui-test

# npm ci again whenever the lock file changes; it writes this file last.
admin/node_modules/.package-lock.json: admin/package-lock.json
	cd admin && $(NPM) ci --no-audit --no-fund

ui: admin/node_modules/.package-lock.json ## Build the admin UI into internal/admin/ui/dist, which feos-admin embeds, with the architecture pages at /docs/.
	cd admin && $(NPM) run build

ui-test: admin/node_modules/.package-lock.json ## The admin UI's tests.
	cd admin && $(NPM) test

##@ Images

.PHONY: images push-images

images: ui $(KO) ## Build the images with ko, without pushing them.
	$(KO_ENV) $(KO) build --push=false $(KO_FLAGS) $(addprefix ./cmd/,$(IMAGES))

# Only from a clean tree: the tag names a commit, so the images must hold
# that commit and nothing else. Needs a login at REGISTRY (docker login).
push-images: ui $(KO) ## Build the images with ko and push them to REGISTRY, tagged with the commit's sha7 (TAG).
	@if [ -n "$$(git status --porcelain -- . ../go ../proto)" ]; then \
	  echo "push-images: the tree has changes, which the tag $(TAG) would not name" >&2; exit 1; fi
	$(KO_ENV) $(KO) build $(KO_FLAGS) $(addprefix ./cmd/,$(IMAGES))

# The tools.

$(LOCALBIN):
	mkdir -p $(LOCALBIN)

$(CONTROLLER_GEN): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) GOTOOLCHAIN=$(GO_TOOLCHAIN) $(GO) install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)
	mv $(LOCALBIN)/controller-gen $@

$(KO): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) GOTOOLCHAIN=$(GO_TOOLCHAIN) $(GO) install github.com/google/ko@$(KO_VERSION)
	mv $(LOCALBIN)/ko $@
