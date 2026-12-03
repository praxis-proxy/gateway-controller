# Checks that the praxis core layer can be consumed the way a downstream
# controller consumes it: imported as a Go module, with its CRDs and RBAC
# generated from the markers in the imported packages.
#
# Run from the repository root with `make verify-praxis-core-consumer`,
# which builds controller-gen first. Running make here does the same.
# POSIX sh only: the root Makefile sets no SHELL, so
# recipes run under /bin/sh and process substitution is unavailable.

CONTROLLER_GEN ?= $(CURDIR)/../../bin/controller-gen
CORE ?= github.com/praxis-proxy/gateway-controller
OUT := $(CURDIR)/.generated
UPSTREAM := $(CURDIR)/../..

.PHONY: all
all: build generate compare ## Build the example and check generated manifests.

.PHONY: build
build: ## Compile against the praxis packages.
	go build -o /dev/null ./...

# Build controller-gen through the root Makefile if it is not there yet, so
# that running make from this directory works on its own. When the root
# invokes this Makefile it passes CONTROLLER_GEN for a binary it has already
# built, and this rule does nothing.
$(CONTROLLER_GEN):
	$(MAKE) -C $(UPSTREAM) controller-gen

.PHONY: generate
generate: $(CONTROLLER_GEN) ## Generate praxis CRDs and RBAC from the imported module.
	@rm -rf $(OUT) && mkdir -p $(OUT)/crd $(OUT)/rbac
	$(CONTROLLER_GEN) crd \
		paths=$(CORE)/api/praxis/... \
		output:crd:artifacts:config=$(OUT)/crd
	$(CONTROLLER_GEN) rbac:roleName=praxis-core-role \
		paths=$(CORE)/pkg/controller/praxis/... \
		output:rbac:artifacts:config=$(OUT)/rbac

# The CRD comparison ignores the controller-gen version annotation: a
# consumer pins its own controller-gen, and that annotation is the only line
# that differs across versions. The role comparison ignores metadata.name,
# because the consumer names the role itself.
.PHONY: compare
compare: ## Diff generated manifests against the ones this repo ships.
	@status=0; \
	for f in praxis.io_proxies.yaml praxis.io_policies.yaml; do \
		sed '/controller-gen.kubebuilder.io\/version/d' $(UPSTREAM)/config/crd/bases/$$f > $(OUT)/want.yaml; \
		sed '/controller-gen.kubebuilder.io\/version/d' $(OUT)/crd/$$f > $(OUT)/got.yaml; \
		if diff -u $(OUT)/want.yaml $(OUT)/got.yaml; then \
			echo "ok   $$f"; \
		else \
			echo "FAIL $$f differs from config/crd/bases"; status=1; \
		fi; \
	done; \
	sed 's/^  name: .*/  name: ROLE/' $(UPSTREAM)/config/rbac/role.yaml > $(OUT)/want.yaml; \
	sed 's/^  name: .*/  name: ROLE/' $(OUT)/rbac/role.yaml > $(OUT)/got.yaml; \
	if diff -u $(OUT)/want.yaml $(OUT)/got.yaml; then \
		echo "ok   praxis core role"; \
	else \
		echo "FAIL generated core role differs from config/rbac/role.yaml"; status=1; \
	fi; \
	rm -f $(OUT)/want.yaml $(OUT)/got.yaml; \
	exit $$status

.PHONY: clean
clean:
	rm -rf $(OUT)
