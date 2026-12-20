# Publishing KServe and llm-d models through AI Gateway

Status: Draft. Findings from [spike #86](https://github.com/praxis-proxy/gateway-controller/issues/86)
for [model publication and canary support #85](https://github.com/praxis-proxy/gateway-controller/issues/85).

## What KServe does

KServe runs model-serving workloads. In this example, the model owner
deploys two versions of `assistant`: the current version (**stable**) and
the version being tried out (**canary**). Each `LLMInferenceService`
describes one deployment. KServe manages its workers and, in this setup,
its `InferencePool`. The pool describes a set of workers and points to
its llm-d endpoint picker (EPP). The picker selects a worker **within that
pool**; it does not choose between stable and canary.

For a [managed rollout](https://kserve.github.io/website/docs/0.20/model-serving/generative-inference/llmisvc/canary-rollout),
the owner puts both services in the same `spec.router.route.group` and sets
a relative `weight` on each. KServe creates one HTTPRoute per service.
Once both versions are eligible, each route's rollout rule lists **both**
pools and their weights. With stable at 4 and canary at 1, the canary
gets roughly 1 in 5 requests. Changing only canary to 16 gives it roughly
4 in 5. Clients keep using the same model name and endpoint.

## How MaaS works today

The model publisher references one LLMInferenceService in
`MaaSModelRef.spec.modelRef`. The [MaaS resolver](https://github.com/opendatahub-io/models-as-a-service/blob/main/maas-controller/pkg/controller/maas/providers_llmisvc.go#L442)
lists HTTPRoutes in the service's namespace and takes the first match
for these labels (here the publisher chose `assistant-stable`):

```yaml
app.kubernetes.io/name: assistant-stable
app.kubernetes.io/component: llminferenceservice-router
app.kubernetes.io/part-of: llminferenceservice
```

[MaaS validates the selected route](https://github.com/opendatahub-io/models-as-a-service/blob/main/maas-controller/pkg/controller/maas/providers_llmisvc.go#L50)
against the expected Gateway and checks whether it is ready. In the Istio
setup, Istio reports the status and its Envoy proxy serves the request.
With [Praxis payload processing](https://github.com/opendatahub-io/models-as-a-service/pull/1879),
Envoy calls `praxis-extproc` for payload processing, then uses a separate
[`ext_proc` filter to call the endpoint picker](https://github.com/opendatahub-io/praxis-extproc/pull/124).
MaaS attaches policies to the route; Envoy applies the matching route's
weights and forwards the request. MaaS does not compare the two revisions'
routes or combine their weights.

## What Praxis needs

Use the same route lookup and the same KServe rollout controls. The
difference is where Praxis runs: **the client calls the Praxis proxy
directly**, rather than calling an Envoy Gateway that uses Praxis for
payload processing. Praxis enforces model policy, chooses a pool, calls
that pool's picker, and sends the request to the worker it returns.

### 1. Reference the pools and the rollout source

Add `backend.inferencePoolRef` as an alternative to the existing
[ModelProvider Service and URL backends](api-v1alpha1.md#modelprovider).
A worker Service would bypass the picker. The picker Service itself
speaks the scheduling protocol rather than serving inference requests.

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: ModelProvider
metadata:
  name: assistant-stable
  namespace: team-alpha
spec:
  tenantRef:
    name: team-alpha
  format: OpenAI
  backend:
    inferencePoolRef:
      name: assistant-stable-inference-pool
```

Register the canary pool with a second provider:

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: ModelProvider
metadata:
  name: assistant-canary
  namespace: team-alpha
spec:
  tenantRef:
    name: team-alpha
  format: OpenAI
  backend:
    inferencePoolRef:
      name: assistant-canary-inference-pool
```

For each provider, resolve the picker Service and port from
[`InferencePool.spec.endpointPickerRef`](https://gateway-api-inference-extension.sigs.k8s.io/api-types/inferencepool/).
Start with same-namespace references and enforce tenant access. A single
pool can work without KServe or a route; it still needs a working picker.

For a managed rollout, the publisher also references one source
LLMInferenceService, just as in MaaS. Set rollout weights on the KServe
services. Praxis finds the published service's route with the MaaS lookup
above and reads the split KServe wrote there. Users do not have to name
the generated HTTPRoute or set weights on Model. **Model's provider
mappings authorize pools; KServe controls the split.**

### 2. Render and update the routing overlay

The controller watches the selected route and translates the published
endpoint's rollout rule into a small file containing pool weights.
Match each backend to a configured pool by API group, kind, namespace
and name. Report a missing route or ambiguous rule as unresolved, and
reject unauthorized backends. Do not compare the two revisions' routes
or guess weights that aren't present.

Praxis reads `overlay.json` from a mounted ConfigMap, following
[Grid's overlay pattern](https://github.com/praxis-proxy/grid/blob/c7efc368f47001c62a61c7941759634008d2ad35/crates/operator/src/resources/routing_overlay.rs)
without depending on Grid. Keep the picker addresses in the proxy
configuration. When weights change from `4:1` to `4:16`, update only the
overlay. At `4:0`, leave canary out of the overlay because Praxis accepts
only positive candidate weights. Its picker and workers stay running,
but it receives no new traffic. If no eligible pools remain, the proposed
behavior is to reject new requests.

Watch referenced pools and picker Services separately from route changes.
Reconcile affected models when permissions change and withdraw revoked
pools. Use indexed references to target reconciles. Report missing,
ambiguous or forbidden dependencies in status. A ConfigMap update is
not proof that all replicas have reloaded it:
[file projection](core-file-dependencies.md) is asynchronous.

### 3. Route each request through the proxy

```text
Client → Praxis → ask the selected pool's picker for a worker
                → forward the request to that worker → return the completion
```

The [MaaS payload-processing chain](https://github.com/opendatahub-io/praxis-extproc/pull/124)
sets the model header before Envoy calls the endpoint picker. The
standalone Praxis chain keeps that ordering, but it also chooses the pool
and forwards the request itself.

For example, if the overlay selects canary, Praxis calls only the
canary picker. The endpoint selector requires the returned worker
address; if the picker fails or supplies no usable address, fail the
request rather than silently switching pools. Weight changes should
affect new requests, not move streams in progress.

## Optional data-plane improvement: one picker filter

MaaS lets Envoy select the picker after payload processing. In the
standalone Praxis chain, the proxy needs to select the picker itself.
The existing Praxis filters can do this with a placeholder load balancer
that exposes the selected pool as upstream metadata, followed by one
conditional picker filter per pool. The examples below omit shared
settings.

```yaml
filters:
  - inlineFilter: {type: model_to_header}
  - inlineFilter: {type: intelligent_route}
  - inlineFilter:
      type: load_balancer
      config:
        clusters:
          - name: stable
            endpoints: [stable.invalid:8000]
            http: {application_provider: stable}
          - name: canary
            endpoints: [canary.invalid:8000]
            http: {application_provider: canary}
  - inlineFilter:
      type: ext_proc
      config: {endpoint_picker_protocol: true, target: "http://stable-epp:9002"}
    conditions:
      - when: {selectedUpstream: {applicationProvider: stable}}
  - inlineFilter:
      type: ext_proc
      config: {endpoint_picker_protocol: true, target: "http://canary-epp:9002"}
    conditions:
      - when: {selectedUpstream: {applicationProvider: canary}}
  - inlineFilter: {type: endpoint_selector}
```

If routing picks canary, the load balancer exposes the canary label so
only the canary picker filter runs. The `.invalid` addresses are
placeholders, not workers. The endpoint selector requires the real worker
address returned by the picker.

**Possible improvement:** One picker filter could read the
[selected cluster](https://github.com/praxis-proxy/ai/blob/0d9545db21faa9d8c1b6ddc3e54802b0d1f5be95/filters/src/routing/intelligent_route.rs#L1107)
and look up its picker directly:

```yaml
filters:
  - inlineFilter: {type: model_to_header}
  - inlineFilter: {type: intelligent_route}
  - inlineFilter:
      type: ext_proc
      config:
        endpoint_picker_protocol: true
        targets_by_cluster: # Proposed field; not supported today.
          stable: http://stable-epp:9002
          canary: http://canary-epp:9002
  - inlineFilter: {type: endpoint_selector}
```

Both chains call only one picker per request. With the map, adding a pool
adds one entry instead of another filter and condition. The overlay still
controls the weights, and a missing picker entry should fail the request.

Add the map first and keep the load balancer in place. The shorter chain
above is the end state: remove the placeholder step only after verifying
that worker forwarding still gets the protocol and other upstream settings
it needs. The current chain works without either runtime change.

## Gateway readiness comes later

**First version:** Read the selected HTTPRoute spec without checking or
writing Gateway readiness. A manually authored route works as input too.
KServe needs the referenced Gateway to exist in the managed setup, but
can [create a route before readiness is reported](https://github.com/kserve/kserve/blob/v0.20.0/pkg/controller/v1alpha2/llmisvc/router.go#L89).
It [excludes peers that aren't ready](https://github.com/kserve/kserve/blob/v0.20.0/pkg/controller/v1alpha2/llmisvc/router_group.go#L279),
so a route may list only stable until canary becomes eligible. Skipping
the check in Praxis doesn't recover weights KServe hasn't written.

**With Praxis Gateway API support:** Point the inference services at a
Praxis-managed Gateway. Support InferencePool backends, report Gateway,
route and pool status, and add the readiness check. KServe still sets
`RouterReady` and writes the weights; Praxis still reads one route.
Verify the full rollout without a separate controller supplying status.
[Gateway API Inference Extension spike #99](https://github.com/praxis-proxy/gateway-controller/issues/99)
investigates the native single-model path, including real readiness and
endpoint selection. It excludes canary rollouts. The direct Praxis
rollout in this spike does not depend on #99; the later Gateway-managed
rollout can reuse what #99 establishes.

## What the spike proved and how to run it

The maintained [overlay test](../../test/llmd/overlay_test.go) runs the
[standalone proxy chain](../../test/llmd/fixtures/single-proxy.yaml.tmpl) with real
KServe-managed pools, llm-d pickers, and vLLM workers. It creates one
HTTPRoute by hand, with no parent Gateway, and edits its weights. A
test-only watcher updates the overlay. The test checks that Praxis
reloads it and matches request IDs against picker decisions and worker
logs. It verifies the traffic path, not production route discovery or
controller rendering.

We also tried a setup with Istio manually to check the KServe-managed
rollout. Istio reported Gateway readiness, KServe updated the generated
route when we changed the canary LLMInferenceService weight, and Praxis
read the new split from the stable service's route.

The maintained overlay test took 10m 41s including setup and teardown:

| Stable / canary weights | Expected canary share | Requests served by stable / canary |
| --- | --- | --- |
| 4:1 | 20% | 86 / 14 |
| 4:16 | 80% | 18 / 82 |
| 4:0 | 0% | 20 / 0 |

The same Praxis pod served all three stages without restarting. The canary
stayed running at weight zero. These counts are observations, not exact
quotas. Neither run verifies policy enforcement, multi-replica convergence,
uninterrupted streams or upgrades.

The maintained test provisions and tears down a Vind cluster. Use Docker
with its containerd image store, the vcluster CLI (0.38.0 in the spike),
Helm, and the repository's Go toolchain. From the repository root:

```sh
make docker-build CONTAINER_ENGINE=docker IMG=gateway-controller:dev
cd test/llmd
go test -run '^TestLLMDOverlay$' -count=1 -v -timeout 25m
```

## Work to complete the feature

Track the implementation under [#85](https://github.com/praxis-proxy/gateway-controller/issues/85).

1. **Add the source inference service and pool references.** Reference
   one LLMInferenceService as in MaaS, and leave the rollout weights in
   KServe. Add the pool reference and verify picker discovery,
   authorization and resource replacement. Existing URL and Service
   providers must still work without Inference Extension CRDs.
2. **Publish a governed model.** Render the working filter chain. Verify
   that denied requests never reach a worker and a missing picker fails
   the request.
3. **Implement route lookup and overlay reconciliation.** Use the MaaS
   label lookup without readiness checks. Define how to handle ambiguous
   rules, temporarily missing pools, all-disabled splits and unsupported
   weights. Verify live changes, rollback and revocation without restarts,
   and verify reload across replicas and during streams.
4. **Simplify the filter chain separately.** Add cluster-based picker
   targets while retaining the existing fixed target mode. Remove the
   placeholder step only once worker forwarding is verified without it.
5. **Add native Gateway readiness.** Once Gateway API and InferencePool
   backend support are available, repeat the rollout with Praxis as the
   only Gateway controller.
6. **Verify MaaS migration.** Policies attached to the old route do not
   protect direct Praxis traffic. An upgrade must not redirect existing
   clients or rewrite routes, policies or credentials. Verify the endpoint,
   discovery, access, quotas and weights before an explicit cutover; keep
   the old path available for rollback.
