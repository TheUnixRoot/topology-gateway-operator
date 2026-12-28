SHELL := /usr/bin/env bash
.SHELLFLAGS := -euo pipefail -c

LOCALBIN ?= $(CURDIR)/bin
export PATH := $(LOCALBIN):$(PATH)

CONTROLLER_GEN_VERSION ?= v0.23.0
SETUP_ENVTEST_VERSION ?= v0.25.3
HELM_VERSION ?= v3.22.2
KIND_VERSION ?= v0.33.0
ENVTEST_K8S_VERSION ?= 1.38.0

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
GATEWAY_IMG ?= ghcr.io/theunixroot/topology-gateway:latest
OPERATOR_IMG ?= ghcr.io/theunixroot/topology-gateway-operator:latest
CHART := charts/topology-gateway-operator

.PHONY: help
help: ## Show this help.
	@grep -hE '^[a-zA-Z0-9_-]+:.*## ' $(MAKEFILE_LIST) | sort | awk -F':.*## ' '{printf "%-18s %s\n", $$1, $$2}'

.PHONY: all
all: verify build ## Verify and build everything.

##@ Tools
$(LOCALBIN):
	mkdir -p $@

.PHONY: controller-gen
controller-gen: | $(LOCALBIN) ## Install controller-gen in ./bin.
	@test -x $(LOCALBIN)/controller-gen || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_GEN_VERSION)

.PHONY: setup-envtest
setup-envtest: | $(LOCALBIN) ## Install setup-envtest and the control-plane binaries in ./bin.
	@test -x $(LOCALBIN)/setup-envtest || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(SETUP_ENVTEST_VERSION)
	@$(LOCALBIN)/setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN)/envtest -p path >/dev/null

.PHONY: helm
helm: | $(LOCALBIN) ## Install helm in ./bin.
	@test -x $(LOCALBIN)/helm || GOBIN=$(LOCALBIN) go install helm.sh/helm/v3/cmd/helm@$(HELM_VERSION)

.PHONY: kind
kind: | $(LOCALBIN) ## Install kind in ./bin.
	@test -x $(LOCALBIN)/kind || GOBIN=$(LOCALBIN) go install sigs.k8s.io/kind@$(KIND_VERSION)

##@ Development
.PHONY: generate
generate: controller-gen ## Generate the deepcopy code.
	controller-gen object:headerFile=hack/boilerplate.go.txt paths=./api/...

.PHONY: manifests
manifests: controller-gen ## Generate CRDs, RBAC and webhook manifests, and sync them into the chart.
	controller-gen crd:allowDangerousTypes=true,maxDescLen=300 paths=./api/... output:crd:dir=config/crd/bases
	controller-gen rbac:roleName=topology-gateway-operator paths=./internal/controller/... output:rbac:dir=config/rbac
	controller-gen webhook paths=./internal/webhook/... output:webhook:dir=config/webhook
	cp config/crd/bases/*.yaml $(CHART)/crds/
	cp config/rbac/role.yaml $(CHART)/files/role.yaml
	cp config/webhook/manifests.yaml $(CHART)/files/webhooks.yaml

.PHONY: fmt
fmt: ## Format the code.
	gofmt -w $$(git ls-files -co --exclude-standard '*.go')

.PHONY: vet
vet: ## Run go vet.
	go vet ./...

.PHONY: test
test: setup-envtest ## Run every test with the race detector, envtest included.
	KUBEBUILDER_ASSETS="$$($(LOCALBIN)/setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN)/envtest -p path)" go test -race ./...

.PHONY: cover
cover: setup-envtest ## Print the statement coverage. Never together with -race: the scanners of internal/guard get some 40 times slower.
	KUBEBUILDER_ASSETS="$$($(LOCALBIN)/setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN)/envtest -p path)" go test -coverprofile=coverage.out ./cmd/... ./internal/...
	go tool cover -func=coverage.out | tail -n 1

.PHONY: check-fmt
check-fmt: ## Fail when a file is not formatted.
	@out=$$(gofmt -l $$(git ls-files -co --exclude-standard '*.go')); test -z "$$out" || { echo "not formatted:"; echo "$$out"; exit 1; }

.PHONY: check-drift
check-drift: manifests generate ## Fail when the generated files are not committed.
	git diff --exit-code -- api config $(CHART)

.PHONY: check-leaks
check-leaks: ## Fail when private identifiers slip into the tree.
	./scripts/check-leaks.sh

.PHONY: helm-lint
helm-lint: helm ## Lint and render the chart.
	helm lint $(CHART)
	helm template test $(CHART) >/dev/null

.PHONY: verify
verify: check-fmt vet check-drift check-leaks helm-lint test ## Run every local check.

##@ Build
.PHONY: build
build: ## Build the gateway, the operator and the command-line tool in ./bin.
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(LOCALBIN)/gateway ./cmd/gateway
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(LOCALBIN)/operator ./cmd/operator
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o $(LOCALBIN)/topology ./cmd/topology

DIST ?= dist
CLI_PLATFORMS ?= linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64 windows/arm64

.PHONY: cli-dist
cli-dist: ## Cross-compile the command-line tool for every platform into ./dist, with checksums.
	mkdir -p $(DIST)
	for p in $(CLI_PLATFORMS); do \
	  out=topology_$${p%/*}_$${p#*/}; [[ $$p != windows/* ]] || out=$$out.exe; \
	  CGO_ENABLED=0 GOOS=$${p%/*} GOARCH=$${p#*/} go build -trimpath -ldflags '$(LDFLAGS)' -o "$(DIST)/$$out" ./cmd/topology; \
	done
	cd $(DIST) && sha256sum topology_*_* > topology-checksums.txt

.PHONY: bench-build
bench-build: ## Build the load generator and the mock upstream in ./bin.
	CGO_ENABLED=0 go build -trimpath -o $(LOCALBIN)/ ./bench/cmd/...

.PHONY: bench
bench: ## Measure the gateway on this machine and write bench/RESULTS_LOCAL.md.
	./bench/run-local.sh

.PHONY: docker-build
docker-build: ## Build both images.
	docker build -f Dockerfile.gateway --build-arg VERSION=$(VERSION) -t $(GATEWAY_IMG) .
	docker build -f Dockerfile.operator --build-arg VERSION=$(VERSION) -t $(OPERATOR_IMG) .

.PHONY: e2e
e2e: helm kind ## Run the end-to-end test on an ephemeral kind cluster.
	./scripts/e2e-kind.sh

##@ Deployment
.PHONY: install
install: manifests ## Install the CRDs in the current cluster.
	kubectl apply --server-side --force-conflicts -f config/crd/bases

.PHONY: uninstall
uninstall: ## Remove the CRDs from the current cluster.
	kubectl delete --ignore-not-found -f config/crd/bases
