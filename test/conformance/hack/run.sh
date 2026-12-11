#!/usr/bin/env bash
set -euo pipefail

# runs the suite from a container on the kind network, where the cluster's
# LoadBalancer addresses are reachable whatever the host; the binary and
# kubeconfig are copied in and the report out, so nothing depends on bind mounts

# shellcheck source-path=SCRIPTDIR
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

: "${CONFORMANCE_GATEWAY_CLASS:?}" "${CONFORMANCE_PROFILES:?}" "${CONFORMANCE_REPORT_DIR:?}"
: "${CONFORMANCE_VERSION:?}" "${CONFORMANCE_RUNNER_IMAGE:?}"

# the suite is upstream's own TestConformance, so the implementation the
# report names is given here; it refuses to write a report without a contact
PROJECT_URL="https://github.com/praxis-proxy/gateway-controller"

NAME="$(date -u +%Y%m%dT%H%M%SZ)-${CONFORMANCE_GATEWAY_CLASS}${CONFORMANCE_RUN_TEST:+-${CONFORMANCE_RUN_TEST}}"
REPORT="${CONFORMANCE_REPORT_DIR}/${NAME}.yaml"
LOG="${CONFORMANCE_REPORT_DIR}/${NAME}.log"

STAGE=""
CONTAINER=""
cleanup() {
    [ -z "${CONTAINER}" ] || "${CONTAINER_ENGINE}" rm -f "${CONTAINER}" > /dev/null 2>&1 || true
    [ -z "${STAGE}" ] || rm -rf "${STAGE}"
}
trap cleanup EXIT

build() {
    local arch
    arch="$(kube get nodes -o jsonpath='{.items[0].status.nodeInfo.architecture}')"

    echo "==> Building the suite for linux/${arch}..."
    # trimpath keeps this machine's paths out of the failure traces in the log
    (cd "${CONFORMANCE_DIR}" && CGO_ENABLED=0 GOOS=linux GOARCH="${arch}" \
        go test -c -trimpath -o "${STAGE}/conformance.test" sigs.k8s.io/gateway-api/conformance)
    # the in-cluster api server address: the runner sits on the kind network
    (umask 077 && kind_cmd get kubeconfig --internal --name "${CONFORMANCE_CLUSTER_NAME}" > "${STAGE}/kubeconfig")
}

run() {
    local args=(
        -test.v
        '-test.run=^TestConformance$'
        "--gateway-class=${CONFORMANCE_GATEWAY_CLASS}"
        "--conformance-profiles=${CONFORMANCE_PROFILES}"
        --organization=praxis-proxy
        --project=gateway-controller
        "--url=${PROJECT_URL}"
        "--contact=${PROJECT_URL}/issues/new/choose"
        "--version=${CONFORMANCE_VERSION}"
        "--report-output=/conformance/${NAME}.yaml"
    )
    [ -z "${CONFORMANCE_RUN_TEST:-}" ] || args+=("--run-test=${CONFORMANCE_RUN_TEST}")
    [ -z "${CONFORMANCE_SKIP_TESTS:-}" ] || args+=("--skip-tests=${CONFORMANCE_SKIP_TESTS}")
    [ -z "${CONFORMANCE_SUPPORTED_FEATURES:-}" ] || args+=("--supported-features=${CONFORMANCE_SUPPORTED_FEATURES}")
    local extra=()
    read -r -a extra <<< "${CONFORMANCE_FLAGS:-}"
    # bash 3.2 treats an empty array as unset
    [ "${#extra[@]}" -eq 0 ] || args+=("${extra[@]}")

    # root, so the copied kubeconfig is readable and the report writable under
    # either engine's ownership rules for cp
    CONTAINER="$("${CONTAINER_ENGINE}" create \
        --network "${KIND_NETWORK}" \
        --user 0:0 \
        --workdir /conformance \
        --env KUBECONFIG=/conformance/kubeconfig \
        "${CONFORMANCE_RUNNER_IMAGE}" /conformance/conformance.test "${args[@]}")"
    "${CONTAINER_ENGINE}" cp "${STAGE}/." "${CONTAINER}:/conformance"

    # a failing suite is a result, not a reason to stop before the report
    {
        echo "==> conformance.test ${args[*]}"
        "${CONTAINER_ENGINE}" start --attach "${CONTAINER}" 2>&1
    } | tee "${LOG}" || true
    STATUS="$("${CONTAINER_ENGINE}" wait "${CONTAINER}")"
}

summarise() {
    echo ""
    if [ "${STATUS}" -ne 0 ]; then
        echo "==> FAILED (exit ${STATUS})"
        grep -E '^[[:space:]]*--- FAIL: ' "${LOG}" | sed 's/^[[:space:]]*/    /' | sort -u || true
    fi
    if "${CONTAINER_ENGINE}" cp "${CONTAINER}:/conformance/${NAME}.yaml" "${REPORT}" 2> /dev/null; then
        echo "==> Report: ${REPORT}"
    else
        echo "==> No report was written."
        # an exit code without a report is not a result
        if [ "${STATUS}" -eq 0 ]; then
            echo "==> FAILED: the test binary exited 0 without a report"
            STATUS=1
        fi
    fi
    echo "==> Log:    ${LOG}"
}

main() {
    require_cluster
    mkdir -p "${CONFORMANCE_REPORT_DIR}"
    STAGE="$(mktemp -d)"

    build
    run
    summarise

    return "${STATUS}"
}

main
