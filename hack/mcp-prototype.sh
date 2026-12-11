#!/usr/bin/env bash
# Render, start, and check discovery in an isolated Docker network namespace.
# The pinned GHCR image must be pullable for linux/amd64.
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

image=ghcr.io/praxis-proxy/ai@sha256:b480b63c39d1818ca126c33e4454d9fd50ca128042487454e0c9343c39bdb995
output=${1:-$(mktemp -d)}
mkdir -p -- "$output/fixture"
output=$(cd -- "$output" && pwd)
container=
backends=
key=$(mktemp)
cleanup() {
  if [[ -n $container ]]; then
    docker rm -f "$container" >/dev/null
  fi
  if [[ -n $backends ]]; then
    docker rm -f "$backends" >/dev/null
  fi
  rm -f -- "$key"
}
trap cleanup EXIT

openssl genrsa 2048 > "$key"
openssl rsa -in "$key" -pubout > "$output/fixture/jwt.pem"
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -o "$output/fixture/mcp-fixture" \
  ./pkg/controller/aigateway/testdata/mcp-fixture
MCP_PROTOTYPE_OUTPUT="$output" go test ./pkg/controller/aigateway -run '^TestMCPPrototypeConfig$' -count=1
printf 'Generated configuration: %s\n' "$output"

backends=$(docker run -d --platform linux/amd64 --network none \
  -v "$output/fixture:/etc/praxis/fixture:ro" --entrypoint /etc/praxis/fixture/mcp-fixture "$image" serve)

failed=0

for variant in default override; do
  args=(--platform linux/amd64 --network "container:$backends"
    -e MCP_PROTOTYPE_EXCHANGE_SECRET=exchange-fixture
    -v "$output/fixture:/etc/praxis/fixture:ro"
    -v "$output/$variant/policies:/etc/praxis/policies:ro"
    -v "$output/$variant/config.yaml:/etc/praxis/config/config.yaml:ro")
  docker run --rm "${args[@]}" "$image" -t -c /etc/praxis/config/config.yaml
  container=$(docker run -d "${args[@]}" "$image" -c /etc/praxis/config/config.yaml)
  ready=false
  for ((attempt = 0; attempt < 20; attempt++)); do
    if docker exec "$container" wget -qO /dev/null -T 1 'http://[::1]:19902/ready'; then
      ready=true
      break
    fi
    if [[ $(docker inspect --format '{{.State.Running}}' "$container") != true ]]; then
      break
    fi
    sleep 0.25
  done
  if [[ $ready != true ]]; then
    docker logs "$container" >&2
    exit 1
  fi
  printf '%s: native config validated, runtime started, readiness responded\n' "$variant"
  audience=it-support-gateway
  if [[ $variant == override ]]; then
    audience=it-support-publication
  fi
  if ! docker exec -i "$container" /etc/praxis/fixture/mcp-fixture probe "$audience" < "$key"; then
    docker logs "$container" >&2
    docker logs "$backends" >&2
    failed=1
  fi
  docker rm -f "$container" >/dev/null
  container=
done
exit "$failed"
