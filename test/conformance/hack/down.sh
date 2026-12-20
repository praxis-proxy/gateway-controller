#!/usr/bin/env bash
set -euo pipefail

# shellcheck source-path=SCRIPTDIR
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

echo "==> Deleting kind cluster '${CONFORMANCE_CLUSTER_NAME}'..."
kind_cmd delete cluster --name "${CONFORMANCE_CLUSTER_NAME}" --kubeconfig "${CONFORMANCE_KUBECONFIG}"

# kind has removed its own entries; the file goes only if nothing else is in it
if [ -f "${CONFORMANCE_KUBECONFIG}" ]; then
    contexts="$("${KUBECTL}" --kubeconfig "${CONFORMANCE_KUBECONFIG}" config get-contexts -o name)"
    [ -n "${contexts}" ] || rm -f "${CONFORMANCE_KUBECONFIG}"
fi
