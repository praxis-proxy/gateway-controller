# shellcheck shell=bash
# sourced by the conformance scripts; the Makefile sets every variable read here

: "${CONFORMANCE_CLUSTER_NAME:?}" "${CONFORMANCE_KUBECONFIG:?}" "${KIND:?}" "${KUBECTL:?}"
: "${CONTAINER_ENGINE:?no container engine found (install podman or docker)}"

CONFORMANCE_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
REPO_ROOT="$(cd "${CONFORMANCE_DIR}/../.." && pwd)"
# honour an explicit provider and network, as kind does
KIND_PROVIDER="${KIND_EXPERIMENTAL_PROVIDER:-$(basename "${CONTAINER_ENGINE}")}"
KIND_NETWORK="${KIND_EXPERIMENTAL_DOCKER_NETWORK:-kind}"

kind_cmd() {
    KIND_EXPERIMENTAL_PROVIDER="${KIND_PROVIDER}" "${KIND}" "$@"
}

# the cluster has its own kubeconfig, so the user's file and current context stay untouched
kube() {
    "${KUBECTL}" --kubeconfig "${CONFORMANCE_KUBECONFIG}" --context "kind-${CONFORMANCE_CLUSTER_NAME}" "$@"
}

cluster_exists() {
    local clusters
    clusters="$(kind_cmd get clusters 2>/dev/null)" || return 1
    grep -Fqx -- "${CONFORMANCE_CLUSTER_NAME}" <<< "${clusters}"
}

# merged rather than overwritten, in case the file holds other clusters
write_kubeconfig() {
    kind_cmd export kubeconfig --name "${CONFORMANCE_CLUSTER_NAME}" --kubeconfig "${CONFORMANCE_KUBECONFIG}"
}

require_cluster() {
    if ! cluster_exists; then
        echo "ERROR: no kind cluster '${CONFORMANCE_CLUSTER_NAME}'; run 'make conformance-up' first" >&2
        exit 1
    fi
    write_kubeconfig
}

# retry ATTEMPTS DELAY COMMAND...
retry() {
    local attempts="$1" delay="$2" attempt
    shift 2
    for ((attempt = 1; attempt <= attempts; attempt++)); do
        if "$@"; then
            return 0
        fi
        [ "${attempt}" -eq "${attempts}" ] || sleep "${delay}"
    done
    return 1
}
