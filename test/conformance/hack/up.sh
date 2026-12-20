#!/usr/bin/env bash
set -euo pipefail

# creates the conformance cluster: stock kind, the gateway api crds of the
# module the suite is built from, and metallb for LoadBalancer addresses

# shellcheck source-path=SCRIPTDIR
source "$(dirname "${BASH_SOURCE[0]}")/lib/common.sh"

: "${METALLB_VERSION:?}" "${CONFORMANCE_CRD_CHANNEL:?}"

create_cluster() {
    if cluster_exists; then
        echo "==> Cluster '${CONFORMANCE_CLUSTER_NAME}' already exists, reusing."
        write_kubeconfig
        return
    fi

    echo "==> Creating kind cluster '${CONFORMANCE_CLUSTER_NAME}'..."
    kind_cmd create cluster \
        --name "${CONFORMANCE_CLUSTER_NAME}" \
        --config "${CONFORMANCE_DIR}/kind-config.yaml" \
        --kubeconfig "${CONFORMANCE_KUBECONFIG}" \
        --wait 120s
}

# from the module cache, so the crds are the version go.mod pins and the suite expects
install_gateway_api() {
    local dir
    GATEWAY_API_VERSION="$(cd "${CONFORMANCE_DIR}" && go list -m -f '{{.Version}}' sigs.k8s.io/gateway-api)"
    (cd "${CONFORMANCE_DIR}" && go mod download sigs.k8s.io/gateway-api)
    dir="$(cd "${CONFORMANCE_DIR}" && go list -m -f '{{.Dir}}' sigs.k8s.io/gateway-api)"

    # gateway api refuses experimental crds over standard ones, so a cluster
    # keeps the channel it was created with
    case "${CONFORMANCE_CRD_CHANNEL}" in
        standard) dir="${dir}/config/crd" ;;
        experimental) dir="${dir}/config/crd/experimental" ;;
        *)
            echo "ERROR: CONFORMANCE_CRD_CHANNEL is '${CONFORMANCE_CRD_CHANNEL}', want standard or experimental" >&2
            exit 1
            ;;
    esac

    echo "==> Installing Gateway API ${GATEWAY_API_VERSION} ${CONFORMANCE_CRD_CHANNEL}-channel CRDs..."
    kube apply --server-side -k "${dir}"
    kube wait --for=condition=Established crd --all --timeout=60s
}

install_metallb() {
    echo "==> Installing MetalLB ${METALLB_VERSION}..."
    kube apply -f \
        "https://raw.githubusercontent.com/metallb/metallb/${METALLB_VERSION}/config/manifests/metallb-native.yaml"
    kube -n metallb-system rollout status deployment/controller --timeout=300s
    kube -n metallb-system rollout status daemonset/speaker --timeout=300s
}

kind_ipv4_subnet() {
    local subnets subnet
    if [ "${KIND_PROVIDER}" = "podman" ]; then
        # podman lists .Subnets; an ipv4 address is four bytes long
        subnets="$("${CONTAINER_ENGINE}" network inspect \
            -f '{{range .Subnets}}{{if eq (len .Subnet.IP) 4}}{{.Subnet}} {{end}}{{end}}' \
            "${KIND_NETWORK}")"
    else
        subnets="$("${CONTAINER_ENGINE}" network inspect \
            -f '{{range .IPAM.Config}}{{.Subnet}} {{end}}' "${KIND_NETWORK}")"
    fi

    for subnet in ${subnets}; do
        case "${subnet}" in
            *.*.*.*/*)
                echo "${subnet}"
                return
                ;;
        esac
    done
}

ip_to_int() {
    local a b c d
    IFS='.' read -r a b c d <<< "$1"
    echo $(((a << 24) | (b << 16) | (c << 8) | d))
}

int_to_ip() {
    echo "$((($1 >> 24) & 255)).$((($1 >> 16) & 255)).$((($1 >> 8) & 255)).$(($1 & 255))"
}

# "first last" of an IPv4 range, CIDR or address as metallb takes them;
# nothing for IPv6
ipv4_bounds() {
    local spec="${1// /}" first size
    case "${spec}" in
        *:*) ;;
        *-*) echo "$(ip_to_int "${spec%%-*}") $(ip_to_int "${spec#*-}")" ;;
        */*)
            size=$((1 << (32 - ${spec#*/})))
            first=$(($(ip_to_int "${spec%/*}") & ~(size - 1)))
            echo "${first} $((first + size - 1))"
            ;;
        *)
            first="$(ip_to_int "${spec}")"
            echo "${first} ${first}"
            ;;
    esac
}

# the pool hack/setup-kind.sh gives the dev cluster on a subnet
dev_lb_pool() {
    local a b c
    IFS='.' read -r a b c _ <<< "${1%%/*}"
    if [ "${1#*/}" -le 16 ]; then
        echo "${a}.${b}.255.200-${a}.${b}.255.210"
    else
        echo "${a}.${b}.${c}.200-${a}.${b}.${c}.210"
    fi
}

# the addresses of a kind cluster's metallb pools, asked of its api server
cluster_pools() {
    local kubeconfig="${WORK_DIR}/$1.kubeconfig" resources
    (umask 077 && kind_cmd get kubeconfig --name "$1" > "${kubeconfig}") || return 1
    local other=("${KUBECTL}" --kubeconfig "${kubeconfig}" --request-timeout=10s)
    resources="$("${other[@]}" api-resources --api-group=metallb.io -o name)" || return 1
    grep -Fqx 'ipaddresspools.metallb.io' <<< "${resources}" || return 0
    "${other[@]}" get ipaddresspools.metallb.io -A \
        -o jsonpath='{range .items[*]}{range .spec.addresses[*]}{@}{"\n"}{end}{end}'
}

# what the kind network already holds, one "first last kind name what" line
# each: the containers' own addresses, and the metallb pools of the other kind
# clusters on it. a cluster that cannot be asked fails the run, as its pools
# are unknown
network_claims() {
    local ids name cluster ip clusters=" " pools address bounds
    ids="$("${CONTAINER_ENGINE}" ps -aq --filter "network=${KIND_NETWORK}")"
    [ -n "${ids}" ] || return 0

    # shellcheck disable=SC2086 # one argument per id
    while IFS='|' read -r name cluster ip; do
        # a stopped container has none, which docker may print as "invalid IP"
        case "${ip}" in
            *.*.*.*) echo "$(ip_to_int "${ip}") $(ip_to_int "${ip}") container ${name#/} ${ip}" ;;
        esac
        if [ -n "${cluster}" ] && [ "${cluster}" != "${CONFORMANCE_CLUSTER_NAME}" ]; then
            case "${clusters}" in
                *" ${cluster} "*) ;;
                *) clusters="${clusters}${cluster} " ;;
            esac
        fi
    done <<< "$("${CONTAINER_ENGINE}" inspect -f "{{.Name}}|{{index .Config.Labels \"io.x-k8s.kind.cluster\"}}|{{with index .NetworkSettings.Networks \"${KIND_NETWORK}\"}}{{.IPAddress}}{{end}}" ${ids})"

    for cluster in ${clusters}; do
        if ! pools="$(cluster_pools "${cluster}")"; then
            echo "ERROR: cannot read the MetalLB pools of kind cluster '${cluster}' on the" \
                "'${KIND_NETWORK}' network, so cannot tell which addresses it announces; start or delete it" >&2
            return 1
        fi
        while read -r address; do
            [ -n "${address}" ] || continue
            bounds="$(ipv4_bounds "${address}")"
            [ -z "${bounds}" ] || echo "${bounds} cluster ${cluster} ${address// /}"
        done <<< "${pools}"
    done
}

# a cluster being created or deleted alongside cannot be asked for a moment
scan_network() {
    CLAIMS="$(network_claims 2> "${WORK_DIR}/scan.err")"
}

# fills CLAIMS, or fails the run when the network cannot be read
read_claims() {
    if ! retry 10 3 scan_network; then
        cat "${WORK_DIR}/scan.err" >&2
        return 1
    fi
}

# "kind name what" of the first claim that the range FIRST LAST overlaps
claim_overlapping() {
    local first last rest
    while read -r first last rest; do
        if [ -n "${first}" ] && [ "${first}" -le "$2" ] && [ "${last}" -ge "$1" ]; then
            echo "${rest}"
            return 0
        fi
    done <<< "${CLAIMS}"
    return 1
}

# a block of 32 addresses of the kind subnet, room for the Gateways that
# parallel tests hold at once. never the bottom eighth, where the engine puts
# containers, nor the range hack/setup-kind.sh gives the dev cluster. the
# cluster name picks the block, so it survives re-creation, and the blocks
# after it are tried in turn while something else on the network holds it
default_lb_pool() {
    local subnet base prefix blocks reserved dev_first dev_last block first last start i
    local candidates=()
    subnet="$(kind_ipv4_subnet)"
    if [ -z "${subnet}" ]; then
        echo "ERROR: no IPv4 subnet on the '${KIND_NETWORK}' network" >&2
        return 1
    fi
    prefix="${subnet#*/}"
    if [ "${prefix}" -gt 26 ]; then
        echo "ERROR: ${subnet} is too small for a LoadBalancer pool; set CONFORMANCE_LB_POOL" >&2
        return 1
    fi

    blocks=$((1 << (27 - prefix)))
    base=$(($(ip_to_int "${subnet%/*}") & ~(blocks * 32 - 1)))
    reserved=$((blocks > 8 ? blocks / 8 : 1))
    read -r dev_first dev_last <<< "$(ipv4_bounds "$(dev_lb_pool "${subnet}")")"
    for ((block = reserved; block < blocks; block++)); do
        first=$((base + block * 32))
        last=$((first + 31))
        # the subnet's last address is its broadcast
        [ "${block}" -lt $((blocks - 1)) ] || last=$((last - 1))
        [ "${first}" -gt "${dev_last}" ] || [ "${last}" -lt "${dev_first}" ] || continue
        candidates+=("${first} ${last}")
    done

    if [ "${#candidates[@]}" -eq 0 ]; then
        echo "ERROR: ${subnet} has no room for a LoadBalancer pool; set CONFORMANCE_LB_POOL" >&2
        return 1
    fi
    start=$(($(printf '%s' "${CONFORMANCE_CLUSTER_NAME}" | cksum | cut -d ' ' -f 1) % ${#candidates[@]}))
    for ((i = 0; i < ${#candidates[@]}; i++)); do
        read -r first last <<< "${candidates[$(((start + i) % ${#candidates[@]}))]}"
        if ! claim_overlapping "${first}" "${last}" > /dev/null; then
            echo "$(int_to_ip "${first}")-$(int_to_ip "${last}")"
            return 0
        fi
    done
    echo "ERROR: other clusters or containers hold every block of ${subnet}; set CONFORMANCE_LB_POOL" >&2
    return 1
}

apply_lb_pool() {
    kube apply -f - <<EOF
apiVersion: metallb.io/v1beta1
kind: IPAddressPool
metadata:
  name: conformance
  namespace: metallb-system
spec:
  addresses:
    - ${CONFORMANCE_LB_POOL}
---
apiVersion: metallb.io/v1beta1
kind: L2Advertisement
metadata:
  name: conformance
  namespace: metallb-system
EOF
}

remove_lb_pool() {
    kube -n metallb-system delete ipaddresspool conformance --ignore-not-found > /dev/null
}

# the pool an earlier up gave this cluster, while nothing else holds it, so
# that running up again moves no address
kept_lb_pool() {
    local pool bounds
    pool="$(kube -n metallb-system get ipaddresspool conformance -o jsonpath='{.spec.addresses[0]}' 2> /dev/null)" ||
        return 1
    bounds="$(ipv4_bounds "${pool}")"
    [ -n "${bounds}" ] || return 1
    # shellcheck disable=SC2086 # first and last
    if claim_overlapping ${bounds} > /dev/null; then
        return 1
    fi
    echo "${pool}"
}

# whether $1 sorts after $2 byte by byte, so two clusters agree whatever
# their locales
sorts_after() {
    [ "$1" != "$2" ] && [ "$(printf '%s\n%s\n' "$1" "$2" | LC_ALL=C sort | head -n 1)" = "$2" ]
}

# two clusters announcing one address split its traffic between them, so a
# run could reach another cluster's Gateway: a pool must be the cluster's own.
# clusters coming up side by side can still pick the same block, so each looks
# again once its pool is in place: of two that overlap, the one with the later
# name picks again, and the other waits for it to
configure_lb_pool() {
    local explicit="${CONFORMANCE_LB_POOL:-}" attempt waited bounds what kind name
    for ((attempt = 1; attempt <= 5; attempt++)); do
        read_claims || exit 1
        if [ -n "${explicit}" ]; then
            CONFORMANCE_LB_POOL="${explicit}"
        elif ! CONFORMANCE_LB_POOL="$(kept_lb_pool)"; then
            CONFORMANCE_LB_POOL="$(default_lb_pool)"
        fi
        bounds="$(ipv4_bounds "${CONFORMANCE_LB_POOL}")"
        if [ -z "${bounds}" ]; then
            echo "ERROR: CONFORMANCE_LB_POOL '${CONFORMANCE_LB_POOL}' is not an IPv4 range or CIDR" >&2
            exit 1
        fi
        # shellcheck disable=SC2086 # first and last
        if what="$(claim_overlapping ${bounds})"; then
            echo "ERROR: LB pool ${CONFORMANCE_LB_POOL} overlaps ${what} on the '${KIND_NETWORK}' network" >&2
            exit 1
        fi

        echo "==> Configuring MetalLB pool ${CONFORMANCE_LB_POOL}..."
        # metallb's validating webhook can lag its controller's readiness
        retry 30 2 apply_lb_pool

        for ((waited = 0; waited < 120; waited++)); do
            if ! read_claims; then
                remove_lb_pool
                exit 1
            fi
            # shellcheck disable=SC2086 # first and last
            what="$(claim_overlapping ${bounds})" || return 0
            read -r kind name _ <<< "${what}"
            if [ "${kind}" != cluster ] || [ -n "${explicit}" ]; then
                break
            fi
            if sorts_after "${CONFORMANCE_CLUSTER_NAME}" "${name}"; then
                echo "==> Cluster '${name}' took an overlapping pool meanwhile; picking again..."
                remove_lb_pool
                continue 2
            fi
            sleep 1
        done
        remove_lb_pool
        echo "ERROR: LB pool ${CONFORMANCE_LB_POOL} overlaps ${what} on the '${KIND_NETWORK}' network;" \
            "removed this cluster's pool" >&2
        exit 1
    done
    echo "ERROR: no LB pool held in 5 attempts; other clusters keep taking overlapping ones" >&2
    exit 1
}

WORK_DIR="$(mktemp -d)"
cleanup() {
    rm -rf "${WORK_DIR}"
}
trap cleanup EXIT

create_cluster
install_gateway_api
install_metallb
configure_lb_pool

echo "==> Conformance cluster ready."
echo ""
echo "    Cluster:      ${CONFORMANCE_CLUSTER_NAME}"
echo "    Kubeconfig:   ${CONFORMANCE_KUBECONFIG}"
echo "    Gateway API:  ${GATEWAY_API_VERSION} (${CONFORMANCE_CRD_CHANNEL} channel)"
echo "    LB pool:      ${CONFORMANCE_LB_POOL}"
