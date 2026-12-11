#!/usr/bin/env bash
set -euo pipefail

# builds the manager image, loads it into the cluster, applies the install
# kustomization with that image, and waits until a pod of the new rollout
# leads and has reconciled the GatewayClass

# shellcheck source-path=SCRIPTDIR
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

: "${KUSTOMIZE:?}" "${CONFORMANCE_IMG:?}" "${CONFORMANCE_INSTALL:?}" "${CONFORMANCE_MANAGER_IMAGE:?}"
: "${CONFORMANCE_MANAGER_NAMESPACE:?}" "${CONFORMANCE_MANAGER_DEPLOYMENT:?}" "${CONFORMANCE_MANAGER_LEASE:?}"
: "${CONFORMANCE_GATEWAY_CLASS:?}" "${CONFORMANCE_CONTROLLER_NAME:?}"

case "${CONFORMANCE_INSTALL}" in
    /*) INSTALL_DIR="${CONFORMANCE_INSTALL}" ;;
    *) INSTALL_DIR="${REPO_ROOT}/${CONFORMANCE_INSTALL}" ;;
esac

WORK_DIR=""
cleanup() {
    [ -z "${WORK_DIR}" ] || rm -rf "${WORK_DIR}"
}
trap cleanup EXIT

# the image is set in an overlay outside the tree, so the tracked
# kustomizations are never edited; kustomize refuses an absolute base, hence
# the link
render() {
    local overlay="${WORK_DIR}/overlay"
    mkdir "${overlay}"
    ln -s "${INSTALL_DIR}" "${overlay}/install"
    cat > "${overlay}/kustomization.yaml" <<EOF
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources:
  - install
images:
  - name: ${CONFORMANCE_MANAGER_IMAGE}
    newName: ${CONFORMANCE_IMG%:*}
    newTag: ${CONFORMANCE_IMG##*:}
EOF
    "${KUSTOMIZE}" build "${overlay}" > "${WORK_DIR}/install.yaml"

    # an override that matched nothing would leave the cluster pulling the
    # published image instead of the one built here
    if ! grep -qF "image: ${CONFORMANCE_IMG}" "${WORK_DIR}/install.yaml"; then
        echo "ERROR: ${CONFORMANCE_INSTALL} renders no ${CONFORMANCE_MANAGER_IMAGE} image to replace;" \
            "set CONFORMANCE_MANAGER_IMAGE to the manager image it does render" >&2
        exit 1
    fi
}

build_image() {
    echo "==> Building ${CONFORMANCE_IMG}..."
    make -C "${REPO_ROOT}" docker-build IMG="${CONFORMANCE_IMG}" CONTAINER_ENGINE="${CONTAINER_ENGINE}"
}

load_image() {
    echo "==> Loading ${CONFORMANCE_IMG} into the cluster..."

    # kind reads docker's images directly; podman has to hand over an archive,
    # and prefixes local images with localhost/
    if [ "${KIND_PROVIDER}" = "podman" ]; then
        local save_ref="${CONFORMANCE_IMG}"
        if [[ "${CONFORMANCE_IMG}" != */* ]]; then
            save_ref="docker.io/library/${CONFORMANCE_IMG}"
            "${CONTAINER_ENGINE}" tag "localhost/${CONFORMANCE_IMG}" "${save_ref}"
        fi
        "${CONTAINER_ENGINE}" save -o "${WORK_DIR}/image.tar" "${save_ref}"
        kind_cmd load image-archive "${WORK_DIR}/image.tar" --name "${CONFORMANCE_CLUSTER_NAME}"
    else
        kind_cmd load docker-image "${CONFORMANCE_IMG}" --name "${CONFORMANCE_CLUSTER_NAME}"
    fi
}

deploy_manager() {
    echo "==> Applying ${CONFORMANCE_INSTALL}..."
    kube apply -f "${WORK_DIR}/install.yaml"

    # the tag is fixed, so a repeat run needs a rollout to pick up the image
    kube -n "${CONFORMANCE_MANAGER_NAMESPACE}" rollout restart "deployment/${CONFORMANCE_MANAGER_DEPLOYMENT}"
    kube -n "${CONFORMANCE_MANAGER_NAMESPACE}" rollout status "deployment/${CONFORMANCE_MANAGER_DEPLOYMENT}" \
        --timeout=180s
}

# the suite expects its GatewayClass to exist and never creates it
ensure_gateway_class() {
    if ! kube get gatewayclass "${CONFORMANCE_GATEWAY_CLASS}" > /dev/null 2>&1; then
        echo "==> Creating GatewayClass '${CONFORMANCE_GATEWAY_CLASS}'..."
        kube create -f - <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: ${CONFORMANCE_GATEWAY_CLASS}
spec:
  controllerName: ${CONFORMANCE_CONTROLLER_NAME}
EOF
    fi
}

# controller-runtime names a lease holder <hostname>_<uuid>, and a pod's
# hostname is its name; once the rollout is done, a pod that is not being
# deleted belongs to it
leader_is_new() {
    local holder pod
    holder="$(kube -n "${CONFORMANCE_MANAGER_NAMESPACE}" get lease "${CONFORMANCE_MANAGER_LEASE}" \
        -o jsonpath='{.spec.holderIdentity}' 2> /dev/null)" || return 1
    [ -n "${holder}" ] || return 1
    pod="$(kube -n "${CONFORMANCE_MANAGER_NAMESPACE}" get pod "${holder%%_*}" \
        -o go-template='{{if not .metadata.deletionTimestamp}}{{.metadata.name}}{{end}}' 2> /dev/null)" || return 1
    [ -n "${pod}" ] || return 1
    LEADER="${holder}"
}

# the rollout can finish before the new pod leads: the old one releases the
# lease only once its manager has stopped. until then the class status is
# the old manager's
wait_for_leader() {
    echo "==> Waiting for a pod of the new rollout to take lease ${CONFORMANCE_MANAGER_LEASE}..."
    if ! retry 120 1 leader_is_new; then
        echo "ERROR: no pod of the new rollout took lease" \
            "${CONFORMANCE_MANAGER_NAMESPACE}/${CONFORMANCE_MANAGER_LEASE};" \
            "set CONFORMANCE_MANAGER_LEASE to the manager's leader election lease" >&2
        exit 1
    fi
}

# a reconcile that changes nothing writes nothing, so it leaves nothing to
# wait for. a new generation has to be recorded, though, and only the leader
# can record it: change the description, put it back, and wait for the class
# to record the resulting generation
wait_for_reconcile() {
    local class="gatewayclass/${CONFORMANCE_GATEWAY_CLASS}" restore generation accepted
    local condition='{.status.conditions[?(@.type=="Accepted")]'

    if [ -n "$(kube get "${class}" -o jsonpath='{.spec.description}')" ]; then
        restore="{\"spec\":$(kube get "${class}" -o jsonpath='{.spec}')}"
    else
        restore='{"spec":{"description":null}}'
    fi

    echo "==> Waiting for ${LEADER%%_*} to reconcile GatewayClass '${CONFORMANCE_GATEWAY_CLASS}'..."
    # the api caps a description at 64 bytes; the holder's uuid is unique to the process
    kube patch "${class}" --type=merge -p "{\"spec\":{\"description\":\"deploy check ${LEADER##*_}\"}}" > /dev/null
    generation="$(kube patch "${class}" --type=merge -p "${restore}" -o jsonpath='{.metadata.generation}')"
    if ! kube wait "${class}" --for=jsonpath="${condition}.observedGeneration}=${generation}" --timeout=120s; then
        echo "ERROR: GatewayClass '${CONFORMANCE_GATEWAY_CLASS}' was not reconciled at generation ${generation};" \
            "is the manager running its Gateway API controllers?" >&2
        exit 1
    fi

    accepted="$(kube get "${class}" -o jsonpath="${condition}.status}")"
    if [ "${accepted}" != "True" ]; then
        echo "ERROR: GatewayClass '${CONFORMANCE_GATEWAY_CLASS}' was not accepted:" \
            "$(kube get "${class}" -o jsonpath="${condition}.message}")" >&2
        exit 1
    fi
}

if [ ! -d "${INSTALL_DIR}" ]; then
    echo "ERROR: install kustomization ${INSTALL_DIR} not found; set CONFORMANCE_INSTALL" >&2
    exit 1
fi
case "${CONFORMANCE_IMG##*/}" in
    *:*) ;;
    *)
        echo "ERROR: CONFORMANCE_IMG '${CONFORMANCE_IMG}' needs a tag" >&2
        exit 1
        ;;
esac

require_cluster
WORK_DIR="$(mktemp -d)"
LEADER=""

render
build_image
load_image
deploy_manager
ensure_gateway_class
wait_for_leader
wait_for_reconcile

echo "==> Manager deployed; ${LEADER%%_*} leads and has reconciled GatewayClass '${CONFORMANCE_GATEWAY_CLASS}'."
