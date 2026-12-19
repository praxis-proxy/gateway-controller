# gateway api conformance, run on demand: see README.md
# run from here (make -C test/conformance <target>) or through the root
# Makefile's conformance-* targets

REPO_ROOT := $(shell cd ../.. && pwd)

# the pinned tools are the root Makefile's, and so are these names
LOCALBIN ?= $(REPO_ROOT)/bin
# a relative override resolves against the repository root, as it does there
override LOCALBIN := $(if $(filter /%,$(LOCALBIN)),$(LOCALBIN),$(REPO_ROOT)/$(LOCALBIN))
KIND ?= $(LOCALBIN)/kind
KUSTOMIZE ?= $(LOCALBIN)/kustomize
SHELLCHECK ?= $(LOCALBIN)/shellcheck
KUBECTL ?= kubectl
CONTAINER_ENGINE ?= $(shell command -v podman 2>/dev/null || command -v docker 2>/dev/null)
# the release hack/setup-kind.sh installs
METALLB_VERSION ?= v0.16.2

# everything else is prefixed, so a CLUSTER_NAME or VERSION already in the
# environment cannot steer a run

CONFORMANCE_CLUSTER_NAME ?= gwapi-conformance
# the cluster's own kubeconfig: the user's is left alone
CONFORMANCE_KUBECONFIG ?= $(CURDIR)/$(CONFORMANCE_CLUSTER_NAME).kubeconfig
# LoadBalancer address range; empty derives one from the kind network
CONFORMANCE_LB_POOL ?=
# the channel of the Gateway API CRDs: standard or experimental
CONFORMANCE_CRD_CHANNEL ?= standard

CONFORMANCE_IMG ?= gateway-controller:conformance
# relative to the repository root, or absolute
CONFORMANCE_INSTALL ?= config/gateway-api
# the manager image CONFORMANCE_INSTALL renders, replaced by CONFORMANCE_IMG
CONFORMANCE_MANAGER_IMAGE ?= ghcr.io/praxis-proxy/gateway-controller
CONFORMANCE_MANAGER_NAMESPACE ?= gateway-controller-system
CONFORMANCE_MANAGER_DEPLOYMENT ?= gateway-controller-controller-manager
# the manager's leader election lease, in CONFORMANCE_MANAGER_NAMESPACE
CONFORMANCE_MANAGER_LEASE ?= gateway-controller.praxis-proxy.io
# for creating CONFORMANCE_GATEWAY_CLASS when the install does not bring it
CONFORMANCE_CONTROLLER_NAME ?= praxis.io/gateway-controller

CONFORMANCE_GATEWAY_CLASS ?= praxis
CONFORMANCE_PROFILES ?= GATEWAY-HTTP
CONFORMANCE_RUN_TEST ?=
CONFORMANCE_SKIP_TESTS ?=
# empty lets the suite read them from the GatewayClass status
CONFORMANCE_SUPPORTED_FEATURES ?=
# further flags for the test binary
CONFORMANCE_FLAGS ?=
CONFORMANCE_REPORT_DIR ?= $(CURDIR)/reports
CONFORMANCE_VERSION ?= $(shell git describe --tags --always --dirty)
# gcr.io/distroless/static:nonroot; anything that can run a static linux binary will do
CONFORMANCE_RUNNER_IMAGE ?= gcr.io/distroless/static@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

export KIND KUSTOMIZE KUBECTL CONTAINER_ENGINE METALLB_VERSION
export CONFORMANCE_CLUSTER_NAME CONFORMANCE_KUBECONFIG CONFORMANCE_LB_POOL CONFORMANCE_CRD_CHANNEL
export CONFORMANCE_IMG CONFORMANCE_INSTALL CONFORMANCE_MANAGER_IMAGE CONFORMANCE_MANAGER_NAMESPACE
export CONFORMANCE_MANAGER_DEPLOYMENT CONFORMANCE_MANAGER_LEASE CONFORMANCE_CONTROLLER_NAME
export CONFORMANCE_GATEWAY_CLASS CONFORMANCE_PROFILES CONFORMANCE_RUN_TEST CONFORMANCE_SKIP_TESTS
export CONFORMANCE_SUPPORTED_FEATURES CONFORMANCE_FLAGS
export CONFORMANCE_REPORT_DIR CONFORMANCE_VERSION CONFORMANCE_RUNNER_IMAGE

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n\n"} \
		/^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-8s\033[0m %s\n", $$1, $$2 }' $(MAKEFILE_LIST)

.PHONY: up
up: kind ## Create the cluster: stock kind, Gateway API CRDs, MetalLB.
	bash hack/up.sh

.PHONY: deploy
deploy: kind kustomize ## Build the manager, load it and apply CONFORMANCE_INSTALL.
	bash hack/deploy.sh

.PHONY: run
run: kind ## Run the suite against CONFORMANCE_GATEWAY_CLASS and write a report.
	bash hack/run.sh

.PHONY: down
down: kind ## Delete the cluster.
	bash hack/down.sh

.PHONY: check
check: shellcheck ## Build the suite, check go.mod is tidy and lint the scripts.
	go vet ./...
	go test -c -o /dev/null sigs.k8s.io/gateway-api/conformance
	go mod tidy -diff
	$(SHELLCHECK) -x hack/*.sh

.PHONY: kind kustomize shellcheck
kind kustomize shellcheck:
	@$(MAKE) --no-print-directory -C $(REPO_ROOT) $@
