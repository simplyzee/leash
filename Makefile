IMG ?= ghcr.io/simplyzee/leash:dev

LOCALBIN ?= $(shell pwd)/bin
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_TOOLS_VERSION ?= v0.23.0
KUSTOMIZE_VERSION ?= v5.6.0
ENVTEST ?= $(LOCALBIN)/setup-envtest
ENVTEST_VERSION ?= release-0.25
ENVTEST_K8S_VERSION ?= 1.37.0

.PHONY: all
all: build

##@ General

.PHONY: help
help: ## Show this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

.PHONY: bootstrap
bootstrap: ## First run after cloning: resolve modules, generate code, CRDs, RBAC and chart files.
	go mod tidy
	$(MAKE) generate manifests chart-sync

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate CRDs and RBAC from kubebuilder markers.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: chart-sync
chart-sync: manifests ## Copy generated CRDs and controller RBAC into the Helm chart.
	rm -f charts/leash/crds/*.yaml
	cp config/crd/bases/*.yaml charts/leash/crds/
	cp config/rbac/role.yaml charts/leash/files/controller-role.yaml

.PHONY: generate
generate: controller-gen ## Generate DeepCopy methods.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt: ## Run go fmt.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet.
	go vet ./...

.PHONY: test
test: manifests generate fmt vet ## Run unit tests.
	go test ./... -coverprofile cover.out

.PHONY: test-envtest
test-envtest: manifests setup-envtest ## Run CRD validation and controller tests against a real API server.
	KUBEBUILDER_ASSETS="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)" go test -tags envtest -count=1 -v ./internal/envtest/...

##@ Build

.PHONY: build
build: generate fmt vet ## Build the manager, gateway, web UI and kubectl-leash binaries.
	go build -o bin/manager ./cmd
	go build -o bin/gateway ./cmd/gateway
	go build -o bin/webui ./cmd/webui
	go build -o bin/kubectl-leash ./cmd/kubectl-leash

.PHONY: run
run: manifests generate fmt vet ## Run the controller against the current kubeconfig.
	go run ./cmd

.PHONY: run-gateway
run-gateway: ## Run the gateway locally (needs --config and a kubeconfig).
	go run ./cmd/gateway --config config/gateway/gateway.yaml

.PHONY: docker-build
docker-build: ## Build the manager image.
	docker build -t $(IMG) .

.PHONY: docker-push
docker-push: ## Push the manager image.
	docker push $(IMG)

##@ Demo

.PHONY: demo-up
demo-up: ## Create the kind demo cluster (Cilium, Vault, Leash, mock upstreams).
	hack/demo/up.sh

.PHONY: demo
demo: ## Run the narrated demo against the demo cluster.
	hack/demo/run.sh

.PHONY: demo-down
demo-down: ## Delete the demo cluster.
	hack/demo/down.sh

##@ Deployment

.PHONY: install
install: manifests kustomize ## Install CRDs into the current cluster.
	$(KUSTOMIZE) build config/crd | kubectl apply -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Remove CRDs from the current cluster.
	$(KUSTOMIZE) build config/crd | kubectl delete --ignore-not-found -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy the controller to the current cluster.
	cd config/default && $(KUSTOMIZE) edit set image controller=$(IMG)
	$(KUSTOMIZE) build config/default | kubectl apply -f -

.PHONY: undeploy
undeploy: kustomize ## Remove the controller from the current cluster.
	$(KUSTOMIZE) build config/default | kubectl delete --ignore-not-found -f -

##@ Tools

$(LOCALBIN):
	mkdir -p $(LOCALBIN)

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN)
$(CONTROLLER_GEN): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

.PHONY: kustomize
kustomize: $(KUSTOMIZE)
$(KUSTOMIZE): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/kustomize/kustomize/v5@$(KUSTOMIZE_VERSION)

.PHONY: setup-envtest
setup-envtest: $(ENVTEST)
$(ENVTEST): | $(LOCALBIN)
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@$(ENVTEST_VERSION)
