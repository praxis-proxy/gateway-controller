# Control Plane for Praxis Gateways

This controller manages the Kubernetes control plane API for Gateway
implementations such as AI Gateway: it translates `praxis.io/v1alpha1` Proxy
and Policy resources into the ConfigMap, Deployment and Service the Praxis
gateway runtime needs.

## Documentation

- [Getting started](docs/getting-started.md) — from install to serving traffic,
  and the status progression a Proxy goes through as it converges.
- [API reference](docs/api-reference.md) — Proxy and Policy fields, defaults,
  constraints, and the validation split between admission and the controller.
- [Status reference](docs/status-reference.md) — every condition type and
  reason, and what status does and does not claim.
- [Observability](docs/observability.md) — the conditions, metrics and logs the
  controller emits, and how to access them.
- [Operations](docs/operations.md) — the reload/rollout/scale matrix, rollback,
  unresolved-reference polling, RBAC and security posture, known limitations.
- [File dependencies](docs/guides/file-dependencies.md) — Secrets, ConfigMaps
  and ServiceAccount tokens for filters and Policies.
- [Guides](docs/guides/) — worked examples: file dependencies for filters and
  Policies, and listener TLS certificates and their rotation.
- [Ollama model routing](docs/guides/ollama-model-routing.md) — route to two
  CPU-only model backends with API-key authentication and group authorization.
- [Design docs](docs/design/) — the AI Gateway layer and forward-looking
  proposals.

## Operator metrics

The manager serves Prometheus metrics on plain HTTP, port 8080, controlled by
`--metrics-bind-address` (default `0`, disabled; the shipped Deployment passes
`:8080` and exposes it as the named `metrics` container port). The endpoint is
served by the manager process itself, so it needs no RBAC, and it carries
aggregate counters and gauges — no object names, namespaces, or spec content appear
in any label, so the number of series is fixed. HTTP on a cluster-local port
is a deliberate choice: the metrics carry no secrets, and self-signed TLS
would force scrapers to disable certificate verification, which protects
nothing. Every pod in the cluster can reach the endpoint; restrict it with a
NetworkPolicy if your environment requires it, and use `kubectl port-forward`
for authenticated human access.

Custom metrics, registered alongside controller-runtime's built-ins:

| Metric | Labels | What it claims |
|---|---|---|
| `gateway_controller_reconcile_outcomes_total` | `controller` (`proxy`, `policy`), `outcome` | Reconciles by outcome. Unlike the built-in reconcile counter, this counts terminal-in-status failures that return no error — `validation_error`, `render_error`, `service_family_conflict`, `unresolved_refs`, `invalid_document` — which the built-in records as success. `succeeded`, `error`, and `not_found` (the no-op reconcile of a deleted object) complete the vocabulary. |
| `gateway_controller_unresolved_reference_proxies` | — | Proxies whose references are unresolved, each requeued to poll every 30s: the apiserver load that poll represents. Process state, so it reads empty until the first reconcile after a restart repopulates it. |
| `gateway_controller_publication_failures_total` | `stage` (`configmap`, `policydocuments`, `serviceaccount`, `deployment`, `service`) | Failed child-resource publications by stage, for a Proxy or a Gateway; the reconcile returns an error and the workqueue retries. |
| `gateway_controller_publication_failed_proxies` | — | Number of Proxies whose last observed publication attempt failed. Repeated failures count once per Proxy. A successful publication or deletion removes the Proxy from the gauge. |
| `gateway_controller_policy_status_conflicts_total` | `writer` (`policy`, `proxy`) | Optimistic-lock conflicts while patching policy status — the two-writer contention on shared policies that is otherwise silent; the workqueue retries from a fresh read. |

A labelled series appears once its first event occurs, per Prometheus
semantics: `gateway_controller_policy_status_conflicts_total` exists only
after the first conflict, for example.

Both gauges start at zero and rebuild as the manager reconciles Proxies.
During a manager rollout, individual pods can temporarily report different
values. A failure and recovery between scrapes can leave the gauge unchanged.
The failure counter still records each failed attempt. For a specific Proxy,
check [the Programmed condition and revisions](docs/status-reference.md#status-fields).

Operators also get controller-runtime's built-ins on the same endpoint:
`controller_runtime_reconcile_total` (per controller and result),
`controller_runtime_reconcile_errors_total`,
`controller_runtime_reconcile_time_seconds`,
`controller_runtime_active_workers`, and the `workqueue_*` family (depth,
adds, latency, retries).

### Inspecting the metrics

Forward the manager's metrics port (verified against a `make kind-up`
cluster):

```console
kubectl -n gateway-controller-system port-forward \
  pod/$(kubectl -n gateway-controller-system get pods -l control-plane=controller-manager \
    -o jsonpath='{.items[0].metadata.name}') 18080:8080
```

Then, in another terminal:

```console
curl -s http://127.0.0.1:18080/metrics | grep '^gateway_controller'
```

```text
gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="succeeded"} 80
gateway_controller_reconcile_outcomes_total{controller="proxy",outcome="unresolved_refs"} 12
gateway_controller_unresolved_reference_proxies 0
gateway_controller_publication_failed_proxies 0
```

Values depend on cluster activity; the series names and label sets are the
contract.

### Prometheus scrape example

The endpoint needs no Service — pod discovery on the wired port suffices:

```yaml
scrape_configs:
  - job_name: gateway-controller
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels: [__meta_kubernetes_namespace]
        regex: gateway-controller-system
        action: keep
      - source_labels: [__meta_kubernetes_pod_label_control_plane]
        regex: controller-manager
        action: keep
      - source_labels: [__meta_kubernetes_pod_container_port_number]
        regex: "8080"
        action: keep
```

## Gateway API

Gateway API support is opt-in. `--enable-gateway-api` starts its controllers.
Gateways run the digest-pinned Praxis image the AIGateway controller renders,
which `--praxis-image` or `RELATED_IMAGE_PRAXIS` overrides.

A GatewayClass whose `spec.controllerName` is `praxis.io/gateway-controller`
gets `Accepted=True` and the supported features in its status. A class that
sets `parametersRef` is refused with `InvalidParameters`, and its Gateways are
not served.

Each Gateway of an accepted class runs Praxis in a Deployment behind a
LoadBalancer Service, as a ServiceAccount of its own, all named
`<gateway>-<class>` (shortened, with a hash, where that is not a valid Service
name), with its config in a ConfigMap. The Gateway owns all four. Its
`spec.infrastructure` labels and annotations are copied onto all four and onto
its pods, leaving out keys under `gateway.networking.k8s.io/` and `praxis.io/`,
where the controller sets its own, and under `deployment.kubernetes.io/`,
which the Deployment controller writes. The ServiceAccount mounts no API
token, and what others add to it, annotations and image pull secrets for
example, is kept. HTTPRoutes attach to its listeners and get a parent status
entry for it; a rule Praxis cannot serve is left out and reported there.
A listener certificate from another namespace is served from a copy, as
described below. The Gateway is `Programmed` once its Deployment has rolled
out and has a ready pod, every ready pod serves its current config and its
Service has a load balancer address, which becomes the Gateway's. A Gateway
starts with one pod, and the manager sets the replica count only when it
creates the Deployment, so `kubectl scale` and a HorizontalPodAutoscaler
hold. A scale leaves the Gateway `Programmed` as long as a pod is ready;
scaled to zero, it is not. Route status waits for the pods too, for
up to 30 seconds. The manager asks each pod which config it serves on port
19902, or the first free port above it when a listener takes it, so it has to
be able to reach the pods. A stopping pod goes on accepting connections for 5
seconds before Praxis stops, so the Service drops it first and a rollout
refuses no connection. A name some other owner holds, a Proxy's workload for
one, is not taken over: the Gateway reports `Programmed=False` with
`NoResources`.

A write the API server refuses is reported as a `Proxy` reports its own:
`Programmed=False` with a reason that names the object, such as
`DeploymentPublicationFailed`, and a message that leaves the API error to the
manager's log. It is retried, and when it is one of the proxy's own objects
it is counted in `gateway_controller_publication_failures_total`. Writes
before it in the same pass may have gone through, so the pods can come to
serve a new configuration while the Gateway reports the failure. A
configuration too large for its ConfigMap is reported with
`ConfigMapSizeLimitExceeded` before any of the proxy's objects is written,
and what was published before goes on serving. A rollout its Deployment gave
up on is named in the `Programmed` message. The
[status reference](docs/status-reference.md#gateway-api-status) lists the
reasons. A name another owner holds and a write that lost a race are not
counted as failures. Gateway reconciles are not in
`gateway_controller_reconcile_outcomes_total`: a Gateway or route the
controller refuses shows in its status and, in the built-in reconcile
counter, as a success.

A Gateway's pods roll only for what Praxis cannot apply without restarting:
a listener's port or certificates change, one of a listener's several
certificates gets new content, which Praxis does not reread, or the image
changes. Anything else reloads in place, including a route change that
changes which chains a listener runs, which would roll a `Proxy`'s pods.
`kubectl rollout restart` rolls a Gateway's pods as it would any
Deployment's, and so does a change to its infrastructure labels or
annotations, which the pods carry. A `Proxy` keeps the
[reload matrix](docs/operations.md#configuration-changes-the-reload-matrix).

A listener's request filters (`spec.listeners[].filters.requests`, in the
experimental channel of Gateway API v1.7.0) can name a `Policy` in the
Gateway's namespace, as an `ExtensionRef` of group `praxis.io` and kind
`Policy`. Every request to the listener passes the Policies it names, in
order, before it is routed, and one that answers a request ends it there. A
Policy's document, and the files it reads from Secrets and ConfigMaps, reach
the pods as a `Proxy`'s do. A change to the document needs no restart and
takes effect when the kubelet next syncs the ConfigMap, which status does not
wait for; naming another Policy, or one fewer, rolls the pods.

A listener is served with every filter it asks for or not at all, and one
that is not served keeps its hostname: a less specific listener on its port
answers 404 there. `ResolvedRefs=False` with `InvalidListenerFilterRef` is
for a filter that names a Policy that does not exist, anything but a
`Policy`, a Policy that cannot be run (its document does not render, or a
Secret or ConfigMap it reads is missing) or one that reads a service account
token, which a Gateway's pods are not given. What a Policy reads is not
watched: it is read again every minute while the listener is served, and
every 5 seconds while something is missing. `Accepted=False` with
`UnsupportedValue` is for an `ExternalAuth` filter, and for listeners that
ask for filters on a port where another valid listener, served or not, does
not ask for the same ones: Praxis takes no condition on a policy filter, so
a port's filters run on every request to it. While a new config cannot be
published at all, the last one goes on serving, with the filters it had, and
the Gateway is not `Programmed`. A Policy's status lists the `Proxy` objects
that use it, not the Gateways. Nothing stops a Policy changing the `Host`
header, which Gateway API forbids a request filter to do, and
`GatewayListenerFilters` is not among the supported features, as Gateway API
has no conformance tests for it yet.

The controller is built against the Gateway API version in `go.mod`. Newer
CRDs can give an object fields that version does not have, and such an object
is refused rather than acted on in part, with a message naming the fields: a
GatewayClass is not accepted (`UnsupportedVersion`) and none of its Gateways
are served, a Gateway gets `Accepted=False` and is not served, and an
HTTPRoute is not attached and gets `Accepted=False` (`UnsupportedValue`) on
its parent. A ReferenceGrant with such a field grants nothing, which the
manager logs. Fields under `status` and `metadata` are not counted, and a
listener's request filters are read although that version does not have them.

The default install leaves the layer off and grants no Gateway API permissions.
`config/gateway-api` is the default install plus the layer's ClusterRole and
binding, `--enable-gateway-api` and a GatewayClass named `praxis`, with the
manager's memory limit raised from 128 Mi to 384 Mi: rendering a config near
the 1 MiB a ConfigMap holds took it past 128 Mi. The role lets the manager
patch pods, to prompt their kubelet to sync the config at once, and a
ValidatingAdmissionPolicy in the overlay holds it to that: the manager's
service account may change only the `praxis.io/config-revision`,
`praxis.io/config-prompted-at` and `praxis.io/config-prompts` annotations, and
only on pods labelled `app.kubernetes.io/managed-by=gateway-controller`. The
policy, and the sleep that keeps a stopping pod accepting, need Kubernetes 1.30
or newer. Install the Gateway API CRDs first: standard channel, v1.5 or newer.
Listener request filters need the experimental channel of v1.7.0.

A pod mounts only Secrets of its own namespace, so a listener certificate
that a ReferenceGrant lets a Gateway take from another namespace is copied
into the Gateway's, as a `kubernetes.io/tls` Secret the Gateway owns, read
again from its source every minute. This is a stopgap: the private key then
also sits in the Gateway's namespace, and the proper fix is to deliver
certificates from the control plane to the proxy, which Praxis has no API for
yet. A second ValidatingAdmissionPolicy holds the manager to writing only
these copies, and a name another Secret holds is never written: the listener
reports `Programmed=False`.

```console
kubectl apply -k config/gateway-api
```

If the cluster does not serve those CRDs when the manager starts, or the
manager is not allowed to watch them, it logs what is missing and runs the
others. It checks again every 30 seconds and starts the Gateway API
controllers once that is put right, without a restart.

## Development

Run `make help` for the full target list. The common ones:

```console
make build             # build the manager binary
make test              # comprehensive test suite (verify, lint, test-unit, test-integration, kind-up, test-e2e)
make test-unit         # unit tests (hermetic, no cluster)
make test-integration  # integration tests against envtest
make test-e2e          # e2e tests (requires kind cluster)
make kind-up           # create a kind cluster and deploy the manager into it
make kind-down         # delete the cluster
make lint              # golangci-lint
make verify            # fail if generated or derived output is uncommitted
```

The e2e suite runs a real Proxy and checks initial HTTP traffic, filter reload
without pod replacement or container restart, and a listener-port rollout. It uses
the Kubernetes API Service proxy to reach the workload, so it does not test
ClusterIP routing through kube-proxy on the default cluster. The IPv6-primary
spec drives ClusterIP traffic with a pinned client image; create the dual-stack
cluster it needs with `make kind-up-ipv6`, which makes Services default to IPv6,
then run `make test-e2e`.

To run locally with Docker:

```console
make kind-up CONTAINER_ENGINE=docker
kubectl config use-context kind-gateway-controller-dev
make test-e2e
```

The suite runs against the digest-pinned Linux/amd64 Praxis image in
`pkg/controller/aigateway`, which is also the runtime the AIGateway controller
renders, so the tests and the product cannot drift apart. ARM hosts need
emulation support or a native image override. For a local runtime build, load
the image into the kind cluster and set `PRAXIS_IMAGE` — as a Make argument, an
environment variable, or directly for Ginkgo or `go test`:

```console
make test-e2e PRAXIS_IMAGE=localhost/praxis:dev
```

`PRAXIS_IMAGE` reaches only the Proxy resources the suite authors directly. The
deployed manager is installed without an image override, so a Proxy rendered
from an AIGateway always runs the pinned default; the specs that exercise that
path still need the pinned image to be pullable.

The test allows up to four minutes for ConfigMap projection and reload, and fails
if prerequisites are unavailable.

The runtime's config watcher also needs headroom in the host's inotify instance
budget; if the hot-reload spec times out in its propagation phase, see the
[host requirements](test/README.md#host-requirements-for-the-hot-reload-scenario)
in the test guide.

Development follows the praxis-proxy [development conventions].

See [CONTRIBUTING.md](CONTRIBUTING.md) for setup and pull request requirements.

[development conventions]: https://github.com/praxis-proxy/conventions/blob/main/docs/conventions.md
