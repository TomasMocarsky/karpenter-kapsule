SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

IMG ?= karpenter-kapsule:dev
CONTAINER_TOOL ?= docker
PLATFORMS ?= linux/amd64,linux/arm64
GO_IMAGE ?= golang:1.27.5
DOCKER_NETWORK ?= none

CONTROLLER_TOOLS_VERSION ?= v0.21.0
ENVTEST_K8S_VERSION ?= 1.36
GOLANGCI_LINT_VERSION ?= v2.16.0
GOVULNCHECK_VERSION ?= v1.11.0
HELM_VERSION ?= v4.3.3
ENVTEST_VERSION ?= $(shell go list -m -f '{{.Version}}' sigs.k8s.io/controller-runtime 2>/dev/null | sed -E 's/^v?([0-9]+)\.([0-9]+).*/release-\1.\2/')

LOCALBIN ?= $(shell pwd)/bin
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint
HELM ?= $(LOCALBIN)/helm

.DEFAULT_GOAL := build

##@ General

.PHONY: help
help: ## Show this list.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate the definitions.
	"$(CONTROLLER_GEN)" crd paths="./api/..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate the DeepCopy code.
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./api/..."

.PHONY: chart-crds
chart-crds: manifests ## Copy the definitions of this version into the chart.
	mkdir -p chart/crds
	install -m 0644 config/crd/bases/autoscaling.pepecloud.io_kapsulenodeclasses.yaml "$$(go list -m -f '{{.Dir}}' sigs.k8s.io/karpenter)"/pkg/apis/crds/*.yaml chart/crds/
	perl -0pi -e 's|\n  annotations:\n|\n  annotations:\n    argocd.argoproj.io/sync-options: Prune=false,Delete=false\n|' chart/crds/*.yaml

.PHONY: fmt
fmt: ## Format the code.
	go fmt ./...

.PHONY: vet
vet: ## Run go vet.
	go vet ./...

.PHONY: test
test: generate chart-crds fmt vet setup-envtest helm ## Run all tests.
	HELM="$(HELM)" KUBEBUILDER_ASSETS="$(shell "$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path)" go test ./... -race -count=1 -coverprofile cover.out

.PHONY: lint
lint: golangci-lint ## Run golangci-lint.
	"$(GOLANGCI_LINT)" run

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint and fix what it can.
	"$(GOLANGCI_LINT)" run --fix

.PHONY: lint-config
lint-config: golangci-lint ## Check the settings of golangci-lint.
	"$(GOLANGCI_LINT)" config verify

.PHONY: chart-lint
chart-lint: helm ## Lint the chart with the values of the install guide.
	awk '/^```/ { on = 0 } on { print } /^```yaml/ { on = ++n == 1 }' docs/install.md | sed -e "s/YOUR_REGION/fr-par/;s/YOUR_[A-Z]*_ID/11111111-1111-1111-1111-111111111111/;s/YOUR_CLUSTER_NAME/my-cluster/" | "$(HELM)" lint chart --strict -f -

.PHONY: mod-check
mod-check: ## Fail when go mod tidy would change something, then verify the modules.
	go mod tidy -diff
	go mod verify

.PHONY: licenses
licenses: ## Collect the licenses of all libraries in the program.
	UPDATE_LICENSES=1 go test -count=1 -run TestTheThirdPartyLicensesAreComplete ./internal/guard

.PHONY: vulncheck
vulncheck: ## Report known vulnerabilities that this code reaches.
	go run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) ./...

docker-%:
	$(CONTAINER_TOOL) run --rm --network $(DOCKER_NETWORK) $(if $(filter none,$(DOCKER_NETWORK)),-e GOPROXY=off) \
		--tmpfs /tmp:exec,size=2g -e GOCACHE=/tmp/gocache \
		-v "$(CURDIR)":/src -w /src -v ksc-mod:/go/pkg/mod $(GO_IMAGE) make $*

##@ Build

.PHONY: build
build: generate manifests fmt vet ## Build the program.
	go build -o bin/manager ./cmd/controller

.PHONY: docker-build
docker-build: ## Build the image for this computer.
	$(CONTAINER_TOOL) buildx build -t $(IMG) --load .

.PHONY: docker-push
docker-push: ## Build the image for all platforms and push it.
	$(CONTAINER_TOOL) buildx build --platform $(PLATFORMS) -t $(IMG) --push .

##@ Tools

$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

.PHONY: helm
helm: $(HELM) ## Download helm.
$(LOCALBIN)/helm: $(LOCALBIN)
	$(call go-install-tool,$(LOCALBIN)/helm,helm.sh/helm/v4/cmd/helm,$(HELM_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen.
$(LOCALBIN)/controller-gen: $(LOCALBIN)
	$(call go-install-tool,$(LOCALBIN)/controller-gen,sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: setup-envtest
setup-envtest: $(ENVTEST) ## Download the Kubernetes API server for the tests.
	@"$(ENVTEST)" use $(ENVTEST_K8S_VERSION) --bin-dir "$(LOCALBIN)" -p path
$(LOCALBIN)/setup-envtest: $(LOCALBIN)
	$(call go-install-tool,$(LOCALBIN)/setup-envtest,sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download golangci-lint.
$(LOCALBIN)/golangci-lint: $(LOCALBIN)
	$(call go-install-tool,$(LOCALBIN)/golangci-lint,github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

define go-install-tool
@[ -f "$(1)-$(3)" ] && [ "$$(readlink -- "$(1)" 2>/dev/null)" = "$(1)-$(3)" ] || { \
set -e; \
echo "Downloading $(2)@$(3)" ;\
rm -f "$(1)" ;\
GOBIN="$(LOCALBIN)" go install $(2)@$(3) ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef
