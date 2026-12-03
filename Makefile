IMAGE ?= ghcr.io/weftplane/weftplane-operator
TAG   ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GO    ?= go
# TODO(pin): controller-tools version is pinned via tools.go + go.mod (v0.23.0).
CONTROLLER_GEN ?= $(GO) run sigs.k8s.io/controller-tools/cmd/controller-gen

.PHONY: build vet test fmt manifests generate run chart-crds diff-chart-crds test-envtest docker-build docker-push help

help: ## Show this help.
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*?## "}; {printf "  %-14s %s\n", $$1, $$2}'

build: ## Build the manager binary.
	$(GO) build -o bin/manager ./cmd

vet: ## Run go vet.
	$(GO) vet ./...

fmt: ## Format code.
	$(GO) fmt ./...

test: ## Run tests.
	$(GO) test ./... -race -cover

manifests: ## Generate CRDs and RBAC from kubebuilder markers.
	$(CONTROLLER_GEN) \
		paths=./api/... \
		paths=./internal/controller/... \
		crd:crdVersions=v1 \
		rbac:roleName=manager-role \
		output:crd:artifacts:config=config/crd/bases \
		output:rbac:artifacts:config=config/rbac

generate: ## Generate deepcopy for api types.
	$(CONTROLLER_GEN) object:headerFile=hack/boilerplate.go.txt paths=./api/...

run: ## Run the manager locally.
	$(GO) run ./cmd

docker-build: ## Build the container image.
	docker build -t $(IMAGE):$(TAG) .

chart-crds: ## Sync config/crd/bases into chart/crds (helm installs but never upgrades them — CRD upgrades are explicit, §9.5).
	mkdir -p chart/crds
	for f in config/crd/bases/*.yaml; do \
		awk '{ print } /^  annotations:$$/ { print "    helm.sh/resource-policy: keep" }' "$$f" > "chart/crds/$$(basename $$f)"; \
	done

diff-chart-crds: ## Fail when chart/crds has drifted from config/crd/bases (keep-annotation stamped, §9.5).
	@tmp=$$(mktemp -d); for f in config/crd/bases/*.yaml; do \
		awk '{ print } /^  annotations:$$/ { print "    helm.sh/resource-policy: keep" }' "$$f" > "$$tmp/$$(basename $$f)"; \
	done; diff -r "$$tmp" chart/crds; rc=$$?; rm -rf "$$tmp"; exit $$rc

ENVTEST_K8S_VERSION ?= 1.37.0

test-envtest: ## Run envtest integration tests (-tags envtest); downloads kube-apiserver binaries into .envtest.
	@mkdir -p .envtest
	$(GO) run sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.25 use $(ENVTEST_K8S_VERSION) --bin-dir $(CURDIR)/.envtest -p path > .envtest/assets-path
	KUBEBUILDER_ASSETS=$$(cat .envtest/assets-path) $(GO) test -tags envtest ./internal/controller/...

docker-push: ## Push the container image.
	docker push $(IMAGE):$(TAG)
