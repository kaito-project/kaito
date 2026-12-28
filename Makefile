
# Image URL to use all building/pushing image targets
REGISTRY ?= YOUR_REGISTRY
IMG_NAME ?= workspace
VERSION ?= v0.13.0
GPU_PROVISIONER_VERSION ?= 0.4.5
RAGENGINE_IMG_NAME ?= ragengine
IMG_TAG ?= $(subst v,,$(VERSION))

# injection variables
INJECTION_ROOT := github.com/kaito-project/kaito/internal/version
BUILD_DATE := $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
GIT_VERSION := $(shell git describe --tags --always --dirty)
LDFLAGS := -X '$(INJECTION_ROOT).Version=$(GIT_VERSION)' \
		   -X '$(INJECTION_ROOT).BuildDate=$(BUILD_DATE)'

# Base images that a development install of the Workspace chart points the
# controller at: the images that main publishes to GHCR for the current build
# inputs. The chart itself defaults to the release images.
BASE_IMAGE_REGISTRY ?= ghcr.io/kaito-project/kaito
BASE_IMAGE_TAG ?= $(shell hack/base-image-hash.sh base)
BASE_CPU_IMAGE_TAG ?= $(shell hack/base-image-hash.sh base-cpu)

ROOT_DIR := $(shell dirname $(realpath $(firstword $(MAKEFILE_LIST))))
BIN_DIR := $(abspath $(ROOT_DIR)/bin)

TOOLS_DIR := hack/tools
TOOLS_BIN_DIR := $(abspath $(TOOLS_DIR)/bin)

GOLANGCI_LINT_VER := latest
GOLANGCI_LINT_BIN := golangci-lint
GOLANGCI_LINT := $(abspath $(TOOLS_BIN_DIR)/$(GOLANGCI_LINT_BIN)-$(GOLANGCI_LINT_VER))

E2E_TEST_BIN := e2e.test
E2E_TEST := $(BIN_DIR)/$(E2E_TEST_BIN)

RAGENGINE_E2E_TEST_BIN := rage2e.test
RAGENGINE_E2E_TEST := $(BIN_DIR)/$(RAGENGINE_E2E_TEST_BIN)

GINKGO_VER := v2.19.0
GINKGO_BIN := ginkgo
GINKGO := $(TOOLS_BIN_DIR)/$(GINKGO_BIN)-$(GINKGO_VER)
TEST_SUITE ?= gpuprovisioner

AZURE_SUBSCRIPTION_ID ?= $(AZURE_SUBSCRIPTION_ID)
AZURE_LOCATION ?= eastus
AKS_K8S_VERSION ?= 1.33.5
AZURE_CLUSTER_NAME ?= kaito-demo
AZURE_RESOURCE_GROUP ?= demo
AZURE_RESOURCE_GROUP_MC=MC_$(AZURE_RESOURCE_GROUP)_$(AZURE_CLUSTER_NAME)_$(AZURE_LOCATION)
GPU_PROVISIONER_NAMESPACE ?= gpu-provisioner
GPU_PROVISIONER_NAME ?= gpu-provisioner
KAITO_NAMESPACE ?= kaito-workspace
KAITO_RAGENGINE_NAMESPACE ?= kaito-ragengine
GPU_PROVISIONER_MSI_NAME ?= gpuprovisionerIdentity
# Set to true where an Azure Policy requires Microsoft Entra ID on AKS clusters (for example,
# CloudGov_KubernAuthN_AAD in Microsoft-internal subscriptions). The create-aks-cluster* targets
# then pass --enable-aad and fetch the local admin kubeconfig, because Entra ID user credentials
# need kubelogin and a Kubernetes role.
AKS_ENABLE_AAD ?= false

## Azure Karpenter parameters
KARPENTER_NAMESPACE ?= karpenter
KARPENTER_SA_NAME ?= karpenter-sa
KARPENTER_VERSION ?= 1.12.0
AZURE_KARPENTER_MSI_NAME ?= azkarpenterIdentity

AI_MODELS_REGISTRY ?= modelregistry.azurecr.io
AI_MODELS_REGISTRY_SECRET ?= modelregistry

## AWS parameters
CLUSTER_CONFIG_FILE ?= ./examples/aws/clusterconfig.yaml.template
RENDERED_CLUSTER_CONFIG_FILE ?= ./examples/aws/clusterconfig.yaml
AWS_KARPENTER_VERSION ?=1.13.0

# Scripts
GO_INSTALL := ./hack/go-install.sh

BUILD_FLAGS ?=

# Extra arguments for commands
HELM_INSTALL_EXTRA_ARGS ?=

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

## --------------------------------------
## Tooling Binaries
## --------------------------------------

##@ Tooling Binaries

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT) ## Download and install golangci-lint locally.

.PHONY: ginkgo
ginkgo: $(GINKGO) ## Download and install ginkgo locally.

$(GOLANGCI_LINT): ## Download and install golangci-lint locally.
	GOBIN=$(TOOLS_BIN_DIR) $(GO_INSTALL) github.com/golangci/golangci-lint/cmd/golangci-lint $(GOLANGCI_LINT_BIN) $(GOLANGCI_LINT_VER)

$(GINKGO): ## Download and install ginkgo locally.
	GOBIN=$(TOOLS_BIN_DIR) $(GO_INSTALL) github.com/onsi/ginkgo/v2/ginkgo $(GINKGO_BIN) $(GINKGO_VER)

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

## --------------------------------------
## Development
## --------------------------------------

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate WebhookConfiguration, ClusterRole, and CustomResourceDefinition objects.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd webhook paths="./..." output:crd:artifacts:config=config/crd/bases
	cp config/crd/bases/kaito.sh_workspaces.yaml charts/kaito/workspace/templates/
	cp config/crd/bases/kaito.sh_inferencesets.yaml charts/kaito/workspace/templates/
	cp config/crd/bases/kaito.sh_modelmirrors.yaml charts/kaito/workspace/templates/
	cp config/crd/bases/kaito.sh_ragengines.yaml charts/kaito/ragengine/templates/

.PHONY: generate
generate: controller-gen ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: generate-base-image-metadata
generate-base-image-metadata: ## Regenerate base_images.yaml and its Helm ConfigMap from the pinned runtime versions.
	@./hack/generate_base_image_metadata.sh

.PHONY: verify-base-image-metadata
verify-base-image-metadata: ## Check that base_images.yaml and its Helm ConfigMap are up to date.
	@./hack/generate_base_image_metadata.sh --check

.PHONY: generate-vllm-arch-list
generate-vllm-arch-list: ## Regenerate pkg/catalog/vllm_model_arch_list.txt.
	@./hack/generate_vllm_arch_list.sh

## --------------------------------------
## Unit Tests
## --------------------------------------

##@ Unit Tests

.PHONY: unit-test
unit-test: ## Run unit tests.
	go test -v $(shell go list ./pkg/... ./internal/... ./api/... | \
	grep -v -e /vendor -e /api/v1alpha1/zz_generated.deepcopy.go -e /api/v1beta1/zz_generated.deepcopy.go -e /internal/testutil) \
	-race -coverprofile=coverage.txt -covermode=atomic
	go tool cover -func=coverage.txt

.PHONY: rag-service-test
rag-service-test: ## Run RAG Engine service tests with pytest.
	pip install -r presets/ragengine/requirements-test.txt
	pip install pytest-cov
	pytest --cov -o log_cli=true -o log_cli_level=INFO presets/ragengine/tests

.PHONY: tuning-metrics-server-test
tuning-metrics-server-test: ## Run Tuning Metrics Server tests with pytest.
	pip install -r ./presets/workspace/dependencies/requirements-test.txt
	pip install pytest-cov
	pytest --cov -o log_cli=true -o log_cli_level=INFO presets/workspace/tuning/text-generation/metrics

.PHONY: guardrail-streaming-test
guardrail-streaming-test: ## Run streaming output-guardrail (issue #2358) unit tests with pytest.
	pip install -r ./examples/gateway-api-inference-extension/output-guardrail-streaming/extproc/requirements.txt
	pip install pytest-cov
	pytest -o log_cli=true -o log_cli_level=INFO \
		examples/gateway-api-inference-extension/output-guardrail-streaming/extproc/test_stream_guard.py

.PHONY: guardrail-streaming-experiments
guardrail-streaming-experiments: ## Run the streaming guardrail experiments (needs the compose stack up).
	python ./examples/gateway-api-inference-extension/output-guardrail-streaming/scripts/run_experiments.py

## --------------------------------------
## E2E Tests
## --------------------------------------

##@ E2E Tests

.PHONY: inference-api-e2e
inference-api-e2e: ## Run inference API e2e tests with pytest.
	pip install --no-cache-dir -r ./presets/workspace/dependencies/requirements-test.txt --upgrade
	pip install --no-cache-dir --force-reinstall --no-deps huggingface-hub==1.31.0
	python -c "import importlib.metadata; assert importlib.metadata.version('huggingface-hub') == '1.31.0'"
	pip install pytest-cov
	pytest --cov -o log_cli=true -o log_cli_level=INFO presets/workspace/inference/vllm
	pytest --cov -o log_cli=true -o log_cli_level=INFO presets/workspace/inference/text-generation
	pytest --cov -o log_cli=true -o log_cli_level=INFO presets/workspace/tuning/text-generation/test_parser.py

# Ginkgo configurations
GINKGO_FOCUS ?=
GINKGO_SKIP ?=
GINKGO_LABEL ?= !A100Required && !AzureLinux
GINKGO_NODES ?= 2
GINKGO_NO_COLOR ?= false
GINKGO_TIMEOUT ?= 120m
GINKGO_ARGS ?= --label-filter="$(GINKGO_LABEL)" -focus="$(GINKGO_FOCUS)" -skip="$(GINKGO_SKIP)" -nodes=$(GINKGO_NODES) -no-color=$(GINKGO_NO_COLOR) -timeout=$(GINKGO_TIMEOUT) --fail-fast

.PHONY: $(E2E_TEST)
$(E2E_TEST): ## Build the e2e test binary without running it.
	(cd test/e2e && go test -c . -o $(E2E_TEST))

.PHONY: $(RAGENGINE_E2E_TEST)
$(RAGENGINE_E2E_TEST): ## Build the RAG Engine e2e test binary without running it.
	(cd test/rage2e && go test -c . -o $(RAGENGINE_E2E_TEST))

.PHONY: kaito-workspace-e2e-test
kaito-workspace-e2e-test: $(E2E_TEST) $(GINKGO) ## Run e2e tests for KAITO Workspace.
	AI_MODELS_REGISTRY_SECRET=$(AI_MODELS_REGISTRY_SECRET) \
 	AI_MODELS_REGISTRY=$(AI_MODELS_REGISTRY) GPU_PROVISIONER_NAMESPACE=$(GPU_PROVISIONER_NAMESPACE) GPU_PROVISIONER_NAME=$(GPU_PROVISIONER_NAME) \
 	KARPENTER_NAMESPACE=$(KARPENTER_NAMESPACE) KAITO_NAMESPACE=$(KAITO_NAMESPACE) TEST_SUITE=$(TEST_SUITE) \
 	$(GINKGO) -v -trace $(GINKGO_ARGS) $(E2E_TEST)

.PHONY: kaito-ragengine-e2e-test
kaito-ragengine-e2e-test: $(RAGENGINE_E2E_TEST) $(GINKGO) ## Run e2e tests for KAITO RAG Engine.
	AI_MODELS_REGISTRY_SECRET=$(AI_MODELS_REGISTRY_SECRET) \
	AI_MODELS_REGISTRY=$(AI_MODELS_REGISTRY) GPU_PROVISIONER_NAMESPACE=$(GPU_PROVISIONER_NAMESPACE)  GPU_PROVISIONER_NAME=$(GPU_PROVISIONER_NAME) KAITO_NAMESPACE=$(KAITO_NAMESPACE) \
	KARPENTER_NAMESPACE=$(KARPENTER_NAMESPACE) KAITO_RAGENGINE_NAMESPACE=$(KAITO_RAGENGINE_NAMESPACE) TEST_SUITE=$(TEST_SUITE) \
	$(GINKGO) -v -trace $(GINKGO_ARGS) $(RAGENGINE_E2E_TEST)

## --------------------------------------
## Azure Setup
## --------------------------------------

##@ Azure Setup

.PHONY: create-rg
create-rg: ## Create Azure resource group.
	az group create --name $(AZURE_RESOURCE_GROUP) --location $(AZURE_LOCATION) -o none

ifeq ($(AKS_ENABLE_AAD),true)
AKS_CREATE_AAD_ARGS := --enable-aad
AKS_CREDENTIALS_AAD_ARGS := --admin
endif

.PHONY: create-aks-cluster
create-aks-cluster: ## Create an AKS cluster with MSI, OIDC, and workload identity enabled; AKS_ENABLE_AAD=true adds Microsoft Entra ID.
	az aks create  --name $(AZURE_CLUSTER_NAME) --resource-group $(AZURE_RESOURCE_GROUP) \
	--location $(AZURE_LOCATION) --attach-acr $(AZURE_ACR_NAME) \
	--kubernetes-version $(AKS_K8S_VERSION) --generate-ssh-keys  \
	--enable-managed-identity --enable-workload-identity --enable-oidc-issuer $(AKS_CREATE_AAD_ARGS) --node-vm-size Standard_D4d_v4 -o none
	az aks get-credentials --name $(AZURE_CLUSTER_NAME) --resource-group $(AZURE_RESOURCE_GROUP) $(AKS_CREDENTIALS_AAD_ARGS) --overwrite-existing

.PHONY: create-aks-cluster-for-karpenter
create-aks-cluster-for-karpenter: ## Create an AKS cluster with MSI, Cilium, OIDC, and workload identity enabled; AKS_ENABLE_AAD=true adds Microsoft Entra ID.
	az aks create --name $(AZURE_CLUSTER_NAME) --resource-group $(AZURE_RESOURCE_GROUP) \
    --location $(AZURE_LOCATION) --attach-acr $(AZURE_ACR_NAME) --node-vm-size "Standard_D4d_v4" \
    --kubernetes-version $(AKS_K8S_VERSION) --generate-ssh-keys \
    --network-plugin azure --network-plugin-mode overlay --network-dataplane cilium \
    --enable-managed-identity --enable-oidc-issuer --enable-workload-identity $(AKS_CREATE_AAD_ARGS) -o none
	az aks get-credentials --name $(AZURE_CLUSTER_NAME) --resource-group $(AZURE_RESOURCE_GROUP) $(AKS_CREDENTIALS_AAD_ARGS) --overwrite-existing

## --------------------------------------
## AWS Setup
## --------------------------------------

##@ AWS Setup

.PHONY: mktemp
mktemp: ## Create a temporary file.
	$(eval TEMPOUT := $(shell mktemp))

.PHONY: deploy-aws-cloudformation
deploy-aws-cloudformation: mktemp ## Deploy AWS CloudFormation stack.
	curl -fsSL https://raw.githubusercontent.com/aws/karpenter-provider-aws/v"${AWS_KARPENTER_VERSION}"/website/content/en/preview/getting-started/getting-started-with-karpenter/cloudformation.yaml  > "${TEMPOUT}"

	aws cloudformation deploy \
	--stack-name "Karpenter-${AWS_CLUSTER_NAME}" \
	--template-file "${TEMPOUT}" \
	--capabilities CAPABILITY_NAMED_IAM \
	--parameter-overrides "ClusterName=${AWS_CLUSTER_NAME}"

.PHONY: create-eks-cluster
create-eks-cluster: ## Create an EKS cluster.
	@envsubst < $(CLUSTER_CONFIG_FILE) > $(RENDERED_CLUSTER_CONFIG_FILE)

	eksctl create cluster -f $(RENDERED_CLUSTER_CONFIG_FILE)

## --------------------------------------
## Docker
## --------------------------------------

##@ Docker

BUILDX_BUILDER_NAME ?= img-builder
OUTPUT_TYPE ?= type=registry
QEMU_VERSION ?= 7.2.0-1
ARCH ?= amd64
BUILDKIT_VERSION ?= v0.18.1

RAGENGINE_IMAGE_NAME ?= ragengine
RAGENGINE_IMAGE_TAG ?= v0.0.1

RAGENGINE_SERVICE_IMG_NAME ?= kaito-rag-service
RAGENGINE_SERVICE_IMG_TAG ?= v0.0.1
RAGENGINE_SERVICE_APP_VERSION := $(subst v,,$(RAGENGINE_SERVICE_IMG_TAG))

KAITO_BASE_IMG_NAME ?= kaito-base
KAITO_BASE_IMG_TAG ?= v0.0.1
KAITO_CPU_IMG_NAME ?= kaito-base-cpu
# CPU runtime releases are versioned independently from the GPU base image.
KAITO_CPU_IMG_TAG ?= 0.0.2

MT_BENCH_IMG_NAME ?= mt-bench-eval
MT_BENCH_IMG_TAG ?= v0.0.1

E2E_IMAGE_NAME ?= kaito-e2e
E2E_IMAGE_TAG ?= v0.0.1


.PHONY: docker-buildx
docker-buildx: ## Build and push docker image for the manager for cross-platform support.
	@if ! docker buildx ls | grep $(BUILDX_BUILDER_NAME); then \
		docker run --rm --privileged mcr.microsoft.com/mirror/docker/multiarch/qemu-user-static:$(QEMU_VERSION) --reset -p yes; \
		docker buildx create --name $(BUILDX_BUILDER_NAME) --driver-opt image=mcr.microsoft.com/oss/v2/moby/buildkit:$(BUILDKIT_VERSION) --use; \
		docker buildx inspect $(BUILDX_BUILDER_NAME) --bootstrap; \
	else \
		docker buildx use $(BUILDX_BUILDER_NAME); \
	fi

.PHONY: base-image-tags
base-image-tags: ## Fail when the base image tags of a development install are not set.
	@test -n "$(BASE_IMAGE_TAG)" -a -n "$(BASE_CPU_IMAGE_TAG)" || \
		{ echo "ERROR: BASE_IMAGE_TAG or BASE_CPU_IMAGE_TAG is empty: hack/base-image-hash.sh failed and neither was set" >&2; exit 1; }

.PHONY: docker-build-workspace
docker-build-workspace: ARCH = amd64,linux/arm64
docker-build-workspace: docker-buildx ## Build Docker image for workspace.
	docker buildx build \
		--file ./build/workspace/Dockerfile \
		--output=$(OUTPUT_TYPE) \
		--platform="linux/$(ARCH)" \
		--build-arg VERSION=$(GIT_VERSION) \
		--build-arg BUILD_DATE=$(BUILD_DATE) \
		--pull \
		$(BUILD_FLAGS) \
		--tag $(REGISTRY)/$(IMG_NAME):$(IMG_TAG) .

.PHONY: docker-build-ragengine
docker-build-ragengine: docker-buildx ## Build Docker image for RAG Engine.
	docker buildx build \
		--file ./build/ragengine/Dockerfile \
		--output=$(OUTPUT_TYPE) \
		--platform="linux/$(ARCH)" \
		--build-arg VERSION=$(GIT_VERSION) \
		--build-arg BUILD_DATE=$(BUILD_DATE) \
		--pull \
		$(BUILD_FLAGS) \
		--tag $(REGISTRY)/$(RAGENGINE_IMAGE_NAME):$(IMG_TAG) .

.PHONY: docker-build-kaito-base
docker-build-kaito-base: docker-buildx ## Build Docker image for KAITO base.
	docker buildx build \
        --build-arg VERSION=$(KAITO_BASE_IMG_TAG) \
		--build-arg MODEL_TYPE=text-generation \
        --platform="linux/$(ARCH)" \
        --output=$(OUTPUT_TYPE) \
        --file ./docker/presets/models/tfs/Dockerfile \
        --pull \
		$(BUILD_FLAGS) \
        --tag $(REGISTRY)/$(KAITO_BASE_IMG_NAME):$(KAITO_BASE_IMG_TAG) .

.PHONY: docker-build-kaito-base-cpu
docker-build-kaito-base-cpu: docker-buildx ## Build Docker image for KAITO vLLM CPU base (amd64 only).
	docker buildx build \
		--build-arg VERSION=$(KAITO_CPU_IMG_TAG) \
		--platform=linux/amd64 \
		--output=$(OUTPUT_TYPE) \
		--file ./docker/presets/models/cpu/Dockerfile \
		--pull \
		$(BUILD_FLAGS) \
		--tag $(REGISTRY)/$(KAITO_CPU_IMG_NAME):$(KAITO_CPU_IMG_TAG) .


.PHONY: docker-build-ragservice
docker-build-ragservice: docker-buildx ## Build Docker image for RAG Engine service.
	docker buildx build \
        --build-arg VERSION=$(RAGENGINE_SERVICE_APP_VERSION) \
        --platform="linux/$(ARCH)" \
        --output=$(OUTPUT_TYPE) \
        --file ./docker/ragengine/service/Dockerfile \
        --pull \
		$(BUILD_FLAGS) \
        --tag $(REGISTRY)/$(RAGENGINE_SERVICE_IMG_NAME):$(RAGENGINE_SERVICE_IMG_TAG) .

.PHONY: docker-build-adapter
docker-build-adapter: docker-buildx ## Build Docker images for adapters.
	docker buildx build \
		--build-arg ADAPTER_PATH=test/fixtures/adapters/adapter1 \
		--file ./test/fixtures/adapters/Dockerfile \
		--output=$(OUTPUT_TYPE) \
		--platform="linux/$(ARCH)" \
		--pull \
		$(BUILD_FLAGS) \
		--tag $(REGISTRY)/e2e-adapter:0.0.1 .
	docker buildx build \
		--build-arg ADAPTER_PATH=test/fixtures/adapters/adapter2 \
		--file ./test/fixtures/adapters/Dockerfile \
		--output=$(OUTPUT_TYPE) \
		--platform="linux/$(ARCH)" \
		--pull \
		$(BUILD_FLAGS) \
		--tag $(REGISTRY)/e2e-adapter2:0.0.1 .
	docker buildx build \
		--build-arg ADAPTER_PATH=test/fixtures/adapters/adapter-phi-3-mini-pycoder \
		--file ./test/fixtures/adapters/Dockerfile \
		--output=$(OUTPUT_TYPE) \
		--platform="linux/$(ARCH)" \
		--pull \
		$(BUILD_FLAGS) \
		--tag $(REGISTRY)/adapter-phi-3-mini-pycoder:0.0.1 .

.PHONY: docker-build-dataset
docker-build-dataset: docker-buildx ## Build Docker images for datasets.
	docker buildx build \
		--build-arg DATASET_PATH=test/fixtures/datasets/dataset1 \
		--file ./test/fixtures/datasets/Dockerfile \
		--output=$(OUTPUT_TYPE) \
		--platform="linux/$(ARCH)" \
		--pull \
		$(BUILD_FLAGS) \
		--tag $(REGISTRY)/e2e-dataset:0.0.1 .
	docker buildx build \
		--build-arg DATASET_PATH=test/fixtures/datasets/dataset2 \
		--file ./test/fixtures/datasets/Dockerfile \
		--output=$(OUTPUT_TYPE) \
		--platform="linux/$(ARCH)" \
		--pull \
		--tag $(REGISTRY)/e2e-dataset2:0.0.1 .

.PHONY: docker-build-mt-bench
docker-build-mt-bench: docker-buildx ## Build Docker image for MT-Bench evaluation.
	docker buildx build \
		--file ./test/benchmarks/mt_bench/Dockerfile \
		--output=$(OUTPUT_TYPE) \
		--platform="linux/$(ARCH)" \
		--pull \
		$(BUILD_FLAGS) \
		--tag $(REGISTRY)/$(MT_BENCH_IMG_NAME):$(MT_BENCH_IMG_TAG) .

## --------------------------------------
## Helm
## --------------------------------------

##@ Helm

.PHONY: helm-package-workspace
helm-package-workspace: ## Build Helm chart for workspace.
	cd ./charts/kaito/workspace && helm package .
	helm push ./charts/kaito/workspace/$(IMG_NAME)-$(IMG_TAG).tgz oci://$(REGISTRY)

.PHONY: helm-package-ragengine
helm-package-ragengine: ## Build Helm chart for RAG Engine.
	cd ./charts/kaito/ragengine && helm package .
	helm push ./charts/kaito/ragengine/$(RAGENGINE_IMAGE_NAME)-$(IMG_TAG).tgz oci://$(REGISTRY)

## --------------------------------------
## KAITO Installation
## --------------------------------------

##@ KAITO Installation

.PHONY: prepare-kaito-addon-identity
prepare-kaito-addon-identity: ## Create Azure identity and federated credential for KAITO addon.
	IDENTITY_PRINCIPAL_ID=$(shell az identity show --name "ai-toolchain-operator-$(AZURE_CLUSTER_NAME)" -g "$(AZURE_RESOURCE_GROUP_MC)"  --query 'principalId');\
	az role assignment create --assignee $$IDENTITY_PRINCIPAL_ID --scope "/subscriptions/$(AZURE_SUBSCRIPTION_ID)/resourceGroups/$(AZURE_RESOURCE_GROUP_MC)"  --role "Contributor"

	AKS_OIDC_ISSUER=$(shell az aks show -n "$(AZURE_CLUSTER_NAME)" -g "$(AZURE_RESOURCE_GROUP_MC)" --query 'oidcIssuerProfile.issuerUrl');\
	az identity federated-credential create --name gpu-federated-cred --identity-name "ai-toolchain-operator-$(AZURE_CLUSTER_NAME)" \
    -g "$(AZURE_RESOURCE_GROUP)" --issuer $$AKS_OIDC_ISSUER \
    --subject system:serviceaccount:"$(KAITO_NAMESPACE):kaito-gpu-provisioner" --audience api://AzureADTokenExchange

# --admin: the e2e clusters have Microsoft Entra ID enabled, whose user credentials
# need kubelogin and a Kubernetes role; the local admin account needs neither.
.PHONY: az-patch-install-helm
az-patch-install-helm: base-image-tags ## Install KAITO workspace Helm chart and set Azure client env vars and settings in Helm values.
	az aks get-credentials --name $(AZURE_CLUSTER_NAME) --resource-group $(AZURE_RESOURCE_GROUP) --admin

	yq -i '(.image.repository)                                              = "$(REGISTRY)/workspace"'                    ./charts/kaito/workspace/values.yaml
	yq -i '(.image.tag)                                                     = "$(IMG_TAG)"'                               ./charts/kaito/workspace/values.yaml
	yq -i '(.clusterName)                                                   = "$(AZURE_CLUSTER_NAME)"'                    ./charts/kaito/workspace/values.yaml
	yq -i '(.baseImageRegistry)                                             = "$(BASE_IMAGE_REGISTRY)"'                   ./charts/kaito/workspace/values.yaml
	yq -i '(.baseImageTag)                                                  = "$(BASE_IMAGE_TAG)"'                        ./charts/kaito/workspace/values.yaml
	yq -i '(.baseCPUImageTag)                                               = "$(BASE_CPU_IMAGE_TAG)"'                    ./charts/kaito/workspace/values.yaml

	helm install kaito-workspace ./charts/kaito/workspace --namespace $(KAITO_NAMESPACE) --create-namespace $(HELM_INSTALL_EXTRA_ARGS)


.PHONY: az-patch-install-ragengine-helm
az-patch-install-ragengine-helm: ## Install KAITO RAG Engine Helm chart and set Azure client env vars and settings in Helm values.
	az aks get-credentials --name $(AZURE_CLUSTER_NAME) --resource-group $(AZURE_RESOURCE_GROUP) --admin

	yq -i '(.image.repository)                                              = "$(REGISTRY)/ragengine"'                    ./charts/kaito/ragengine/values.yaml
	yq -i '(.image.tag)                                                     = "$(IMG_TAG)"'                               ./charts/kaito/ragengine/values.yaml
	yq -i '(.clusterName)                                                   = "$(AZURE_CLUSTER_NAME)"'                    ./charts/kaito/ragengine/values.yaml

	helm install kaito-ragengine ./charts/kaito/ragengine --namespace $(KAITO_RAGENGINE_NAMESPACE) --create-namespace $(HELM_INSTALL_EXTRA_ARGS)

.PHONY: az-patch-install-ragengine-helm-e2e
az-patch-install-ragengine-helm-e2e: ## Install KAITO RAG Engine Helm chart for e2e tests and set Azure client env vars and settings in Helm values.
	az aks get-credentials --name $(AZURE_CLUSTER_NAME) --resource-group $(AZURE_RESOURCE_GROUP) --admin

	yq -i '(.image.repository)                                              = "$(REGISTRY)/ragengine"'                    ./charts/kaito/ragengine/values.yaml
	yq -i '(.image.tag)                                                     = "$(IMG_TAG)"'                               ./charts/kaito/ragengine/values.yaml
	yq -i '(.clusterName)                                                   = "$(AZURE_CLUSTER_NAME)"'                    ./charts/kaito/ragengine/values.yaml
	yq -i '(.presetRagRegistryName)                                         = "$(REGISTRY)"'                              ./charts/kaito/ragengine/values.yaml
	yq -i '(.presetRagImageName)                                         	= "$(RAGENGINE_SERVICE_IMG_NAME)"'            ./charts/kaito/ragengine/values.yaml
	yq -i '(.presetRagImageTag)                                         	= "$(RAGENGINE_SERVICE_IMG_TAG)"'             ./charts/kaito/ragengine/values.yaml

	helm install kaito-ragengine ./charts/kaito/ragengine --namespace $(KAITO_RAGENGINE_NAMESPACE) --create-namespace $(HELM_INSTALL_EXTRA_ARGS)

.PHONY: aws-patch-install-helm
aws-patch-install-helm: base-image-tags ## Install KAITO workspace Helm chart and set AWS env vars and settings in Helm values.
	yq -i '(.image.repository)                                              = "$(REGISTRY)/workspace"'                    	./charts/kaito/workspace/values.yaml
	yq -i '(.image.tag)                                                     = "$(IMG_TAG)"'                               	./charts/kaito/workspace/values.yaml
	yq -i '(.clusterName)                                                   = "$(AWS_CLUSTER_NAME)"'                    		./charts/kaito/workspace/values.yaml
	yq -i '(.cloudProviderName)                                             = "aws"'                                        ./charts/kaito/workspace/values.yaml
	yq -i '(.baseImageRegistry)                                             = "$(BASE_IMAGE_REGISTRY)"'                     ./charts/kaito/workspace/values.yaml
	yq -i '(.baseImageTag)                                                  = "$(BASE_IMAGE_TAG)"'                          ./charts/kaito/workspace/values.yaml
	yq -i '(.baseCPUImageTag)                                               = "$(BASE_CPU_IMAGE_TAG)"'                      ./charts/kaito/workspace/values.yaml

	helm install kaito-workspace ./charts/kaito/workspace --namespace $(KAITO_NAMESPACE) --create-namespace $(HELM_INSTALL_EXTRA_ARGS)

generate-identities: ## Create identities for the provisioner component.
	./hack/deploy/generate-identities.sh \
	$(AZURE_CLUSTER_NAME) $(AZURE_RESOURCE_GROUP) $(TEST_SUITE) $(AZURE_SUBSCRIPTION_ID)

## --------------------------------------
## GPU Provisioner Installation
## --------------------------------------

##@ GPU Provisioner Installation

.PHONY: gpu-provisioner-helm
gpu-provisioner-helm: ## Install GPU provisioner Helm chart for Azure cluster and set Azure client env vars and settings in Helm values.
	curl -sO https://raw.githubusercontent.com/Azure/gpu-provisioner/main/hack/deploy/configure-helm-values.sh
	chmod +x ./configure-helm-values.sh && ./configure-helm-values.sh $(AZURE_CLUSTER_NAME) \
	$(AZURE_RESOURCE_GROUP) $(GPU_PROVISIONER_MSI_NAME)

	helm install $(GPU_PROVISIONER_NAMESPACE) \
	--values gpu-provisioner-values.yaml \
	--set settings.azure.clusterName=$(AZURE_CLUSTER_NAME) \
	--namespace $(GPU_PROVISIONER_NAMESPACE) --create-namespace \
	https://github.com/Azure/gpu-provisioner/raw/gh-pages/charts/gpu-provisioner-$(GPU_PROVISIONER_VERSION).tgz $(HELM_INSTALL_EXTRA_ARGS)

	kubectl wait --for=condition=available deploy "gpu-provisioner" -n gpu-provisioner --timeout=300s

## --------------------------------------
## Karpenter Installation
## --------------------------------------

##@ Karpenter Installation

.PHONY: azure-karpenter-helm
azure-karpenter-helm: ## Install Azure Karpenter Helm chart and set Azure client env vars and settings in Helm values.
	curl -sO https://raw.githubusercontent.com/Azure/karpenter-provider-azure/main/hack/deploy/configure-values.sh
	chmod +x ./configure-values.sh && ./configure-values.sh $(AZURE_CLUSTER_NAME) \
	$(AZURE_RESOURCE_GROUP) $(KARPENTER_SA_NAME) $(AZURE_KARPENTER_MSI_NAME) false

	helm upgrade --install karpenter oci://mcr.microsoft.com/aks/karpenter/karpenter \
	--version "$(KARPENTER_VERSION)" \
    --namespace "$(KARPENTER_NAMESPACE)" --create-namespace \
    --values karpenter-values.yaml \
    --set controller.resources.requests.cpu=1 \
    --set controller.resources.requests.memory=1Gi \
    --set controller.resources.limits.cpu=1 \
    --set controller.resources.limits.memory=1Gi

	kubectl wait --for=condition=available deploy "karpenter" -n karpenter --timeout=300s

.PHONY: aws-karpenter-helm
aws-karpenter-helm: ## Install AWS Karpenter Helm chart and set AWS env vars and settings in Helm values.
	helm upgrade --install karpenter oci://public.ecr.aws/karpenter/karpenter \
	--version "${AWS_KARPENTER_VERSION}" \
	--namespace "${KARPENTER_NAMESPACE}" --create-namespace \
	--set "settings.clusterName=${AWS_CLUSTER_NAME}" \
	--set "settings.interruptionQueue=${AWS_CLUSTER_NAME}" \
	--set "settings.featureGates.staticCapacity=true" \
	--set controller.resources.requests.cpu=1 \
	--set controller.resources.requests.memory=1Gi \
	--set controller.resources.limits.cpu=1 \
	--set controller.resources.limits.memory=1Gi

	kubectl wait --for=condition=available deploy "karpenter" -n ${KARPENTER_NAMESPACE} --timeout=300s

## --------------------------------------
## Build
## --------------------------------------

##@ Build

.PHONY: build-workspace
build-workspace: manifests generate fmt vet ## Build manager binary.
	go build -ldflags "$(LDFLAGS)" -o bin/workspace-manager cmd/workspace/*.go

.PHONY: run-workspace
run-workspace: manifests generate fmt vet base-image-tags ## Run a controller from your host.
	BASE_IMAGE_REGISTRY="$(BASE_IMAGE_REGISTRY)" BASE_IMAGE_TAG="$(BASE_IMAGE_TAG)" BASE_CPU_IMAGE_TAG="$(BASE_CPU_IMAGE_TAG)" \
		go run -ldflags "$(LDFLAGS)" ./cmd/workspace/main.go

.PHONY: localbin
localbin: $(LOCALBIN) ## Create folder for installing local binaries.

LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN): ## Create folder for installing local binaries.
	mkdir -p $(LOCALBIN)

## --------------------------------------
## RAG Engine
## --------------------------------------

##@ RAG Engine

.PHONY: build-ragengine
build-ragengine: manifests generate fmt vet ## Build RAG Engine binary.
	go build -ldflags "$(LDFLAGS)" -o bin/rag-engine-manager cmd/ragengine/*.go

.PHONY: run-ragengine
run-ragengine: manifests generate fmt vet ## Run RAG Engine controller from command line.
	go run -ldflags "$(LDFLAGS)" ./cmd/ragengine/main.go


## --------------------------------------
## Deployment
## --------------------------------------

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

## Tool Binaries
KUBECTL ?= kubectl
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest

## Tool Versions
CONTROLLER_TOOLS_VERSION ?= v0.20.1

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary. If wrong version is installed, it will be overwritten.
$(CONTROLLER_GEN): $(LOCALBIN)
	test -s $(LOCALBIN)/controller-gen && $(LOCALBIN)/controller-gen --version | grep -q $(CONTROLLER_TOOLS_VERSION) || \
	GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

.PHONY: envtest
envtest: $(ENVTEST) ## Download envtest-setup locally if necessary.
$(ENVTEST): $(LOCALBIN)
	test -s $(LOCALBIN)/setup-envtest || GOBIN=$(LOCALBIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest

## --------------------------------------
## Linting
## --------------------------------------

##@ Linting

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

.PHONY: lint
lint: $(GOLANGCI_LINT) ## Run golangci-lint and layout checks against code.
	$(GOLANGCI_LINT) run -v
	./hack/verify-accelerator-strings.sh
	
.PHONY: lint-fix
lint-fix: $(GOLANGCI_LINT) ## Run golangci-lint against code.
	$(GOLANGCI_LINT) run --fix

.PHONY: fmt
fmt: ## Run go fmt against code.
	go fmt ./...

## --------------------------------------
## Release
## To create a release, run `make release VERSION=vx.y.z` or `make release VERSION=vx.y.z-rc.w`
## --------------------------------------

##@ Release

.PHONY: release-manifest
release-manifest: ## Update manifest and Helm charts for release.
	$(eval RELEASE_BRANCH := release-$(shell echo ${VERSION} | sed -E 's/^v([0-9]+\.[0-9]+).*/\1/'))
	@sed -i '' -e 's/^VERSION ?= .*/VERSION ?= ${VERSION}/' ./Makefile
	@sed -i '' -e "1,20s/version: .*/version: ${IMG_TAG}/" ./charts/kaito/workspace/Chart.yaml
	@sed -i '' -e "s/appVersion: .*/appVersion: ${IMG_TAG}/" ./charts/kaito/workspace/Chart.yaml
	@sed -i '' -e "1,30s/  tag: .*/  tag: ${IMG_TAG}/" ./charts/kaito/workspace/values.yaml
	@sed -i '' -e 's/IMG_TAG=.*/IMG_TAG=${IMG_TAG}/' ./charts/kaito/workspace/README.md
	@sed -i '' -e "s/version: .*/version: ${IMG_TAG}/" ./charts/kaito/ragengine/Chart.yaml
	@sed -i '' -e "s/appVersion: .*/appVersion: ${IMG_TAG}/" ./charts/kaito/ragengine/Chart.yaml
	@sed -i '' -e "s/tag: .*/tag: ${IMG_TAG}/" ./charts/kaito/ragengine/values.yaml
	@sed -i '' -e "s/presetRagImageTag: .*/presetRagImageTag: ${IMG_TAG}/" ./charts/kaito/ragengine/values.yaml
	@sed -i '' -e 's/IMG_TAG=.*/IMG_TAG=${IMG_TAG}/' ./charts/kaito/ragengine/README.md

	git checkout -b $(RELEASE_BRANCH)
	git add ./Makefile ./charts/kaito/workspace/Chart.yaml ./charts/kaito/workspace/values.yaml ./charts/kaito/workspace/README.md ./charts/kaito/ragengine/Chart.yaml ./charts/kaito/ragengine/values.yaml ./charts/kaito/ragengine/README.md
	git commit -s -m "release: update manifest and helm charts for ${VERSION}"

## --------------------------------------
## Post Release Doc Update
## To update documents after a release, run `make post-release-doc-update VERSION=vx.y.z`
## --------------------------------------

##@ Post Release Doc Update

.PHONY: post-release-doc-update
post-release-doc-update:
	@sed -i '' -e 's/export KAITO_WORKSPACE_VERSION=.*/export KAITO_WORKSPACE_VERSION=${IMG_TAG}/' ./website/docs/installation.md
	@sed -i '' -e 's/$(shell grep 'default' ./examples/terraform/variables.tf | sort | uniq -c | sort -nr | head -n1 | sed -E 's/^[ ]*[0-9]+[ ]+//')/default     = \"${IMG_TAG}\"/' ./examples/terraform/variables.tf


## --------------------------------------
## Cleanup
## --------------------------------------

##@ Cleanup

.PHONY: clean
clean: clean-bin ## Remove all generated and temporary files.

.PHONY: clean-bin
clean-bin: ## Remove all generated binaries.
	@rm -rf $(BIN_DIR)

## --------------------------------------
## Help
## --------------------------------------

##@ Help:

help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[0-9a-zA-Z_-]+:.*?##/ { printf "  \033[36m%-25s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)
