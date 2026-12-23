# AI Gateway API design — v1alpha1

Status: Draft.

> **Note:** The shapes of some APIs in this document are likely to change as we
> work through the features. They are intended to help us think about the API
> space as we implement, not to be definitive API contracts at this point.

API group/version: `aigateway.praxis.io/v1alpha1`.

Source: [AIGateway API proposal](api.md).

This document defines v1alpha1 scope. The source proposal provides broader
context; inclusion there does not imply inclusion here. Items marked **Out of
scope** may still be included by v1.

All `*Config` resource types, including `AIGatewayConfig`, `ModelProviderConfig`,
and `ModelConfig`, are out of scope for v1alpha1, along with their configuration
inheritance through `baseRef`. These types can be introduced later as an optional
composition layer without disrupting the core API resources.

`spec.tenantRef` and Model's `spec.publishedName` are immutable after creation.
Update validation must reject changes; changing either requires deleting and
recreating the resource. This preserves its isolation and authorization basis.

## Status and readiness

Tenant, AIGateway, ModelProvider, Model, MCPProvider, and MCPPublication expose one condition type in v1alpha1:
`Ready`. The controller writes `status.conditions` through the status subresource.
Conditions use the standard Kubernetes
[`metav1.Condition`](https://github.com/kubernetes/apimachinery/blob/master/pkg/apis/meta/v1/types.go)
shape, with one entry per condition `type`.

| Field | Meaning |
| --- | --- |
| `type` | `Ready`. |
| `status` | `"True"`, `"False"`, or `"Unknown"`. |
| `observedGeneration` | The resource's `metadata.generation` assessed by the controller. |
| `reason` | A machine-readable cause, such as `Ready`, `DependencyNotReady`, or `Conflict`. |
| `message` | A human-readable explanation identifying any blocking resource or configuration. |
| `lastTransitionTime` | When the condition's `status` last changed. |

`Ready=True` means the criteria below are met; `False` means a known requirement
is unmet; `Unknown` means readiness is undetermined. A missing condition or an
`observedGeneration` that differs from `metadata.generation` does not establish
readiness for the current specification.

### Readiness by resource

| Resource | Criteria for `Ready=True` |
| --- | --- |
| Tenant | Its configuration is valid and its namespace ownership is accepted without conflict. |
| AIGateway | Its Tenant is ready, gateway configuration and required references are valid, the generated configuration is applied, and the backing runtime reports ready for that configuration. |
| ModelProvider | Its Tenant is ready, its format and connection target are valid, any Service reference resolves, and configured credential references and Secret keys resolve and are authorized. |
| Model | Its Tenant and referenced ModelProviders are ready, its configuration is valid, it wins any published-name conflict, and it is configured on every inference-enabled gateway belonging to its Tenant, each of which must be ready. |
| MCPProvider | Required references resolve and the controller can generate valid backend and discovery settings. No publication or eligible gateway is required. |
| MCPPublication | All provider references resolve to ready MCPProviders in the same namespace and Tenant, the aggregate is valid, and the controller has written it into the Praxis configuration for every eligible gateway. At least one eligible gateway is required. |

A Model with no inference-enabled gateways has `Ready=False`, reason
`DependencyNotReady`, and a message explaining why. Tenant and ModelProvider
readiness require no consumers.

An eligible gateway is an MCP-enabled AIGateway in the Tenant whose Proxy the controller manages. For an MCPPublication, the gateway must also enable its match path. If no gateway is eligible, the publication reports `Ready=False` with reason `DependencyNotReady`. For MCPProvider and MCPPublication, `Ready=True` confirms configuration only. It does not confirm that Praxis loaded the files, that the backend is reachable, or that a request succeeded.

### Example

Controller-written AIGateway status after observing generation 1:

```yaml
status:
  conditions:
    - type: Ready
      status: "True"
      observedGeneration: 1
      reason: Ready
      message: Gateway configuration is applied and the runtime is ready.
      lastTransitionTime: "2026-11-06T12:00:00Z"
```

## Tenant

### Definition

A Tenant represents the organisation or team that owns and administers one or
more gateways. Its administrators configure those gateways and publish models
through them. It is the long-lived anchor for gateways and models, intended to
outlive individual, potentially ephemeral gateway definitions. A gateway cannot
be shared by multiple Tenants.

Users and clients accessing a Tenant's gateways may belong to many different
organisations or companies. Their access is governed by the Tenant's configured
authentication types and the gateway and Model authorization policies. Many
external organisations can access resources exposed through the gateway as long
as they meet the Tenant's access criteria.

- `authorizedIdentities` lists allowed authentication identities by `type`:
  `OIDC` or `APIKey`.
- `authorizedCredentials` lists credential Secrets the gateway may use to access
  upstream services.

In v1alpha1, identity validation checks only `type`. Future versions are intended
to add optional constraints, such as `issuerURL`, without changing the entry
shape.

### Namespace and isolation

Tenant is namespaced, and a namespace can only belong to a single Tenant. In v1alpha1,
its membership and isolation boundary are its own namespace. Tenant resources
and their Kubernetes references remain in that namespace, except for a
ModelProvider's backend Service reference.

Future namespace membership and cross-namespace `tenantRef` resolution are
intended as additive extensions, allowing a Tenant to span workload namespaces
and be defined outside them. They are out of scope for v1alpha1.

### Namespace ownership conflicts

Where several Tenants exist in one namespace, the earliest
`metadata.creationTimestamp` wins; ties use `metadata.name` in lexicographic
ascending order. Only the winner owns the namespace. Losing Tenants report
`Ready=False`, reason `Conflict`, and a message identifying the winner.

### Example

This Tenant allows OIDC and API key authentication. Its authorized upstream
credential Secret `model-provider-key` is in `team-alpha`.

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: Tenant
metadata:
  name: team-alpha
  namespace: team-alpha
spec:
  authorizedIdentities:
    - type: OIDC
    - type: APIKey
  authorizedCredentials:
    - secretRef:
        name: model-provider-key
```

### Out of scope

- Credential revocation, which is not yet supported in PPE.
- Specific validation of identity provider properties, such as `issuerURL`.
- A Tenant namespace field letting one Tenant span multiple namespaces.

## AIGatewayConfig

### Definition

A deferred composition resource for reusable gateway configuration.

## AIGateway

### Definition

An AIGateway declares a gateway that exposes AI services for one Tenant. A Tenant
may have multiple AIGateways. Each gateway declares its runtime, shared endpoint,
inference and MCP capabilities, and governance directly on the resource in v1alpha1.

| Field | Purpose |
| --- | --- |
| `tenantRef` | Required, immutable reference to the Tenant the gateway belongs to. |
| `runtime` | Gateway runtime settings, such as replica count. |
| `endpoint` | Shared gateway exposure settings: port and optional TLS certificate reference. |
| `inference` | Optional inference capability with explicitly selected inference APIs. |
| `mcp` | Optional MCP capability; `mcp: {}` enables MCP at `/mcp`. |
| `mcp.paths` | Nonempty list of exact public MCP paths on the shared listener. Defaults to `[/mcp]` when omitted. |
| `mcp.governance` | Optional default inbound authentication and authorization for MCP aggregates. |
| `governance` | Inline governance: authentication identities and guardrails applied on the shared listener. |

`mcp.governance` sets MCP defaults. An [MCPPublication](#mcppublication) can
override authentication and authorization independently. MCP caller
authentication does not fall back to the gateway-wide authentication block.

### Capability configuration

`spec.endpoint` configures the shared HTTP listener. It requires a `port` in the
range 1–65535, with no default. Optional `endpoint.tls.certificateRef` selects a
TLS certificate Secret in the gateway's namespace.

`spec.inference` and `spec.mcp` select capabilities served through that endpoint.
At least one must be configured; omission disables that capability. An empty
`mcp: {}` stanza enables stateless MCP at `/mcp`. Set `spec.mcp.paths` to enable
different or additional paths. An `MCPPublication` can attach only to an enabled path.
Backend endpoints are independent of these paths.

Under `inference`, `chatCompletions` and `responses` are named API configuration
stanzas. Omission disables that API; an empty stanza selects it without
additional settings. An `inference` block must select at least one API. API
stanzas can carry traffic-specific settings and dependency references, such as
`inference.responses.conversationState.secretRef`.

Selected inference APIs and HTTP-based MCP share the listener. The controller
generates request method/path dispatch to their processing chains. Port and TLS
settings belong to `endpoint`, not to either capability. Models and ModelProviders
supply model access and upstream configuration; enabling inference alone does
not publish a model.

### Namespace and tenancy

An AIGateway must reference its Tenant through `spec.tenantRef`, which resolves
by name in the gateway's namespace.

### Validation

- `tenantRef` is required, immutable after creation, and must resolve to a Tenant
  in the gateway's namespace.
- At least one of `inference` or `mcp` must be configured. An `inference` block
  must select at least one supported API.
- When specified, `mcp.paths` must contain distinct absolute paths without
  queries or fragments. No path may conflict with another enabled API route
  on the listener.
- `endpoint` is required, with a port in the range 1–65535.
- A configured `endpoint.tls` block requires `certificateRef`, resolving in the
  gateway's namespace.
- Each inbound authentication entry, including MCP defaults and publication
  overrides, must match a type in the Tenant's `authorizedIdentities`. A subset
  is allowed; listing a type does not enable it.
- Tenant identity constraints validate type membership only; provider properties
  such as `issuerURL` are not checked against Tenant constraints in v1alpha1.

### Example

This gateway serves Chat Completions, Responses, and MCP through one TLS
endpoint on port 8443. It configures MCP caller authentication separately.

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: AIGateway
metadata:
  name: team-alpha-gw
  namespace: team-alpha
spec:
  tenantRef:
    name: team-alpha
  runtime:
    replicas: 2
  endpoint:
    port: 8443
    tls:
      certificateRef:
        name: gateway-tls
  inference:
    chatCompletions: {}
    responses:
      conversationState:
        secretRef:
          name: responses-state
  mcp:
    governance:
      authentication:
        - type: OIDC
          issuerURL: https://sso.example.com
          audiences: [team-alpha-mcp]
  governance:
    authentication: #gateway access auth not gateway administration auth
      - type: OIDC
        issuerURL: https://sso.example.com
        audiences:
          - team-alpha
      - type: APIKey
        header: X-API-Key
        keySource:
          secretRef:
            name: consumer-keys
            key: keys.yaml
        refreshSeconds: 5
        maxStalenessSeconds: 30
```

The TLS certificate Secret `gateway-tls` and storage connection Secret
`responses-state` must also be in the `team-alpha` namespace.

### Out of scope

- Configuration inheritance through `baseRef` or `AIGatewayConfig`.
- Referencing a Tenant or other Kubernetes resources in a different namespace.
- Tenant authorization checks on identity provider properties beyond the
  authentication type.
- Enforcing gateway governance at the Tenant level.
- Capability-specific governance overrides, custom API extension properties,
  and templates.
- Multiple endpoints per gateway or capability-specific port/TLS settings.

## ModelProviderConfig

### Definition

A deferred composition resource for reusable model provider configuration.

## ModelProvider

### Definition

A ModelProvider registers a reusable upstream model service, such as vLLM, llm-d,
or an external provider. It declares the connection target, credentials, and
native API format used to select protocol translation. Models reference it to
publish consumer-facing model names.

| Field | Purpose |
| --- | --- |
| `tenantRef` | Required, immutable reference to the Tenant the provider belongs to. |
| `format` | The upstream's native API format, such as `OpenAI`. |
| `backend.serviceRef` | An in-cluster Service reference, including its port and optional namespace. The Service may be in another namespace. |
| `endpoint` | An external upstream URL, as an alternative to `backend.serviceRef`. |
| `credentials.source.secretRef` | Reference to an upstream credential Secret authorized by the Tenant. |
| `credentials.inject.header` | The upstream HTTP header used to present the credential, such as `Authorization`. |
| `credentials.inject.valuePrefix` | Header value prefix; defaults to `Bearer`. |

### Namespace and tenancy

A ModelProvider must be in the same namespace as its Tenant and must reference
that Tenant through `spec.tenantRef`. Tenant and credential Secret references
resolve in the ModelProvider's namespace.

`backend.serviceRef.namespace` may identify a Service in another namespace. If
omitted, it defaults to the ModelProvider's namespace. Access is expected to be
controlled through user-provided NetworkPolicy for network connectivity and
ValidatingAdmissionPolicy (VAP) for permitted Service references. These policies
are provided and managed by the user in v1alpha1.

Configured credential Secrets must be in the Tenant's `authorizedCredentials`.
The gateway presents them to the upstream service. Credential values remain in
the Secret, outside the ModelProvider resource.

### Validation

- `tenantRef` is required, immutable after creation, and must resolve to a Tenant
  in the provider's namespace.
- Exactly one connection target must be configured: `backend.serviceRef` or
  `endpoint`.
- `format` must identify a supported upstream API format.
- A configured credential Secret reference must resolve in the provider's
  namespace and be authorized by the referenced Tenant.

### Example

The credential Secret is in `team-alpha`; the backend Service is in
`model-serving`. Users provide NetworkPolicy and VAP controls for Service access.

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: ModelProvider
metadata:
  name: llmd-prod
  namespace: team-alpha
spec:
  tenantRef:
    name: team-alpha
  format: OpenAI
  backend:
    serviceRef:
      name: llmd-gateway
      namespace: model-serving
      port: 8000
  credentials:
    source:
      secretRef:
        name: model-provider-key
        key: token
    inject:
      header: Authorization
      valuePrefix: Bearer
```

### Out of scope

- Configuration inheritance through `baseRef` or `ModelProviderConfig`.
- Cross-namespace Tenant or credential Secret references.
- Controller-provided NetworkPolicy or VAP resources for backend Service access.
- Provisioning or managing the upstream model-serving service itself.

## ModelConfig

### Definition

A deferred composition resource for reusable model configuration.

## Model

### Definition

A Model maps a consumer-facing `publishedName` to ModelProviders and their upstream
model names. Consumers send that name in the request's `model` field. The Model
belongs to a Tenant, carries inline governance, and exists independently of
individual gateway definitions.

| Field | Purpose |
| --- | --- |
| `tenantRef` | Required, immutable reference to the Tenant the model belongs to. |
| `publishedName` | The immutable model name exposed to consumers. |
| `providers` | One or more upstream provider mappings for the published model. |
| `providers[].providerRef` | Reference to a ModelProvider belonging to the same Tenant. |
| `providers[].upstreamModel` | The model name sent to that provider. |
| `governance` | Inline model authorization, token rate limits, and guardrails (observability remains a stretch goal). |
| `governance.authorization.cel` | CEL expression defining the model's authorization check. |
| `governance.rateLimits.tokens` | Ordered, identity-keyed token-budget rules for this model (first match wins). |
| `governance.guardrails` | Input/output checks applied to this model (additive with the gateway's). |

Selection among multiple provider mappings remains to be defined; weighting and
failover are out of scope.

### Governance scope

| Capability | v1alpha1 scope |
| --- | --- |
| `authentication` | Out of scope on Model; configured on the gateway. |
| `authorization` | In scope: access rules for the model. |
| `guardrails` | In scope: additive input/output checks (gateway + Model). Supported check set to be finalised. |
| `observability` | Stretch goal; supported controls remain to be defined. |
| `rateLimits` | In scope for token limits (identity-keyed budgets). Request-count limits out of scope. |

### Authentication and authorization

Authentication (AuthN) is configured on the AIGateway in v1alpha1. Model-level
authentication configuration and overrides are not supported in this version.

Model authorization (AuthZ) uses a boolean `governance.authorization.cel`
expression. Its `claim` map contains verified claims from gateway authentication.
The Model's authorization check succeeds only when the expression is `true`.

### Governance composition

Model authorization adds to gateway authorization; a request must satisfy both.
Model guardrails are additive with the gateway's and do not replace or disable
them. Model token rate limits are evaluated against the identity established by
gateway `governance.authentication`.

### Rate limits (token)

> **Status: speculative.** The field shape below illustrates the intended use
> case; the full API will emerge as token-based rate limiting is implemented in
> the policy engine — tracked in
> [praxis-proxy/policy#308](https://github.com/praxis-proxy/policy/issues/308).

Token limits are an ordered list of identity-keyed rules under
`governance.rateLimits.tokens`. A budget is a property of the (subject, model)
pair, not of the model alone — so one model can grant different budgets to
different subjects. This is what lets many MaaS subscriptions map onto a single
model (see [api.md](api.md) §9.1).

- Each rule has a `match` over the verified identity (claims from gateway
  `governance.authentication`) and one or more windowed `budgets` (e.g. an hourly
  and a daily limit).
- Rules are evaluated first-match-wins — ordered evaluation within this one list,
  not a cross-resource merge.
- A trailing catch-all (`match: {}`) with `deny: true` yields the
  "authorised-but-no-quota → 429" behaviour (the analog of gateway default-deny).

| Field | Purpose |
| --- | --- |
| `governance.rateLimits.tokens[].match` | Identity selector over verified claims; `{}` matches any authorised subject. |
| `governance.rateLimits.tokens[].budgets[]` | Windowed token budgets, each `{ window, limit }`. |
| `governance.rateLimits.tokens[].deny` | When `true`, deny the match (→ 429) instead of granting a budget. |

The full tokenomics surface (estimation, token-type weights, org/team/user
hierarchy) is in [api.md](api.md) §6.1; the above is the common-case shorthand.
Subscription priority (ordering / `inferencePriority`) is not surfaced in v1alpha1.

### Guardrails

Guardrails are input/output checks configured under `governance.guardrails`, at
the gateway (`AIGateway.spec.governance.guardrails`) and/or per Model. Gateway and
Model guardrails are additive — neither replaces the other. A configured check
that cannot be enforced must fail closed; it must not be silently dropped. The
supported check set and exact field surface are being finalised.

### Namespace and tenancy

A Model must be in the same namespace as its Tenant and must reference that
Tenant through `spec.tenantRef`. ModelProvider references resolve in the Model's
namespace and must belong to the same Tenant.

By default, a Model is exposed through the selected inference APIs on every
inference-enabled AIGateway belonging to its Tenant, all in the same namespace.
MCP-only gateways do not expose Models. No explicit gateway reference is provided
in v1alpha1.

### Validation

- `tenantRef` is required, immutable after creation, and must resolve to a Tenant
  in the Model's namespace.
- The Model and each gateway exposing it must be in the same namespace and
  belong to the same Tenant.
- `publishedName` is required, must be non-empty, and is immutable after creation.
- `publishedName` must be unique on a gateway; conflicts follow the rule below.
- `providers` must contain at least one entry. Each entry must specify a
  `providerRef` that resolves to a ModelProvider of the same Tenant and an
  `upstreamModel` name.
- Model-level `governance.authentication` must not be specified in v1alpha1.
- `governance.rateLimits.tokens` entries, when present, each require a `match` and
  either a non-empty `budgets` list (each `{ window, limit }` with a positive
  `limit`) or `deny: true`.

### Published-name conflicts

For conflicting published names on a gateway, the earliest
`metadata.creationTimestamp` wins; ties use `metadata.name` in lexicographic
ascending order. Only the winner is exposed. Losing Models report `Ready=False`,
reason `Conflict`, and a message identifying the winner.

### Example

This Model publishes `alpha-chat` through every inference-enabled gateway owned
by `team-alpha`. It uses gateway OIDC authentication and requires the verified `groups` claim to
include `alpha-model-users`; a missing claim or group fails authorization. Premium
and basic subscriber groups receive different token budgets; an authorised caller
in neither group is denied (429).

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: Model
metadata:
  name: alpha-chat
  namespace: team-alpha
spec:
  tenantRef:
    name: team-alpha
  publishedName: alpha-chat
  providers:
    - providerRef:
        name: llmd-prod
      upstreamModel: meta-llama/Llama-3.1-70B
  governance:
    authorization:
      cel: >-
        has(claim.groups) && "alpha-model-users" in claim.groups
    rateLimits:
      tokens:                                     # ordered; first match wins
        - match: { groups: ["team-alpha-premium"] }
          budgets: [ { window: 1h, limit: 500000 } ]
        - match: { groups: ["team-alpha-basic"] }
          budgets: [ { window: 1h, limit: 100000 }, { window: 24h, limit: 1000000 } ]
        - match: {}                               # authorised but unsubscribed
          deny: true                              # -> 429
```

### Out of scope

- Configuration inheritance through `baseRef` or `ModelConfig`.
- Cross-namespace Tenant, ModelProvider, or gateway references.
- Model-level authentication configuration and overrides.
- Request-count rate limits (token limits are in scope).
- Provider weighting and failover.
- Subscription priority / `inferencePriority` ordering inputs.

Spikes may assess filter changes needed for provider weighting and failover in a
later iteration.

## MCPProvider

### Definition

An MCPProvider registers one stateless MCP backend for a Tenant. It defines the
backend and its discovery settings for Praxis. Registration alone publishes no
catalog and creates no client route.

| Configuration | Purpose |
| --- | --- |
| `tenantRef` | Required, immutable reference to the owning Tenant. |
| Backend endpoint | Address of the MCP server. The provider owner may change it without replacing publications. |
| Discovery mode | The provider owner chooses broker discovery or per-user discovery. An MCPPublication cannot override this choice. |
| Discovery credential | Optional for shared discovery. Omit it for anonymous discovery when supported by the backend, or configure a Secret-backed API key or OAuth client credentials. Per-user discovery does not use a shared credential. |

### Discovery and credentials

With **broker discovery**, the existing Praxis broker discovers and caches a
shared catalog on demand. The controller renders settings; it does not fetch
catalogs. The provider's discovery credentials are not used for tool calls.

With **per-user discovery**, Praxis fetches `tools/list` with the credential
selected by aggregate governance for that backend and verified caller. Praxis
caches results by backend and caller credential scope and merges them with
shared catalogs. Authenticate the caller before caller-scoped discovery.

### Namespace, validation and readiness

- `tenantRef` resolves in the provider's namespace. A configured discovery
  Secret must resolve there and be authorized for use by the Tenant.
- A provider can be ready before any MCPPublication or MCP-enabled gateway exists.
  The controller writes its backend settings to a gateway only when a publication
  on that gateway references the provider. Writing the configuration to every
  eligible gateway is part of publication readiness, not provider readiness.
- A missing referenced Secret blocks readiness. A runtime discovery failure
  does not: [readiness](#readiness-by-resource) describes configuration, not
  backend health or the contents of a catalog.

### Example

This provider registers a server that allows anonymous shared discovery.
The endpoint and discovery field shapes in the examples are illustrative.

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: finance-tools
  namespace: team-alpha
spec:
  tenantRef:
    name: team-alpha
  endpoint: https://finance-tools.team-alpha.svc/mcp
  discovery:
    mode: Broker
```

### Out of scope

- Publishing capabilities, assigning public name prefixes, or granting client
  access through MCPProvider.

## MCPPublication

### Definition

An MCPPublication publishes one aggregate from a nonempty list of MCPProviders.
`match` attaches it to a gateway path, optionally with a single header match.
`catalog` curates the result independently of backend wiring and governance.

| Field | Purpose |
| --- | --- |
| `tenantRef` | Required, immutable reference to the owning Tenant. |
| `providers` | Required, nonempty list of upstream provider mappings. |
| `providers[].providerRef` | Required reference to an MCPProvider in the same namespace and Tenant. |
| `providers[].prefix` | Public name prefix for this provider within the aggregate. Optional for shared tool discovery, nonempty for per-user tool discovery and for `ui://` resource federation. |
| `match.path` | Exact public path to attach to. Defaults to `/mcp`. Only gateways that enable this path publish the aggregate. |
| `match.header` | Optional single exact match with a required `name` and a nonempty `value`. Omit to select requests without that path's selector header. |
| `catalog.tools` | Optional allowlist of exact public tool names. Omit to leave all discovered tools eligible for caller authorization; `[]` exposes no tools. |
| `catalog.prompts` | Optional allowlist of exact public prompt names. Omit to leave all discovered prompts eligible for caller authorization; `[]` exposes no prompts. |
| `governance` | Optional aggregate-level policy. It can override the gateway's MCP inbound authentication and authorization independently and configure upstream delegation. No governance fields on individual provider mappings. |

### Namespace, validation and publication

Like Model, MCPPublication references its Tenant rather than a gateway. The controller
publishes it to the Tenant's MCP-enabled gateways that enable its match path
and have controller-managed Proxies. It leaves external `spec.proxyRef` Proxies
untouched and excludes them from publication readiness.

The controller does not publish a new aggregate until all referenced providers
are ready and at least one gateway is eligible. Until then, it reports
`Ready=False` with reason `DependencyNotReady` and names the unmet dependency.
A per-user entry without a prefix is invalid and the aggregate is not published.
Provider and gateway changes trigger reconciliation without reapplying the
publication.

Open question: if a provider becomes unready without being deleted, does the
controller withdraw the existing aggregate or keep serving its last accepted
configuration?

If the controller can configure only some eligible gateways, it keeps the
successful configurations and reports `Ready=False` with the remaining
gateways. Deleting an MCPPublication withdraws only its aggregate. Deleting a
referenced provider also withdraws the affected aggregate but leaves the MCPPublication.
Withdrawal takes effect when Praxis loads the updated configuration.

### Virtual-server selection and catalog

The request must match the exact path and, if specified, the header value.
Header names are case-insensitive; values are matched exactly. All
header-based matches on an enabled path must use the same header name.
A request without that selector header uses the aggregate with no header
match, if present. A request with an empty or unknown value, or with multiple
values for that selector header, fails without falling back or contacting a
provider. Other headers do not affect aggregate selection. Use the same
selection for lists, calls, and retrieval. Providers outside the selected
aggregate are not routable there.

Duplicate headerless selectors, duplicate path/name/value selectors, and
mixed selector header names on the same enabled path are configuration
conflicts. The controller keeps the last valid data-plane configuration for
the affected selectors and does not apply the new or changed conflicting
configuration. The existing accepted publication remains `Ready=True` if
otherwise ready. The `MCPPublication` whose creation or update introduced the conflict
reports `Ready=False`, reason `Conflict`, with a message identifying the
gateway, selector, and existing publication. `Ready=False` for the new
generation does not mean that previously accepted configuration stopped
serving. If there is no accepted configuration for the disputed selectors,
leave them unpublished and mark all conflicting publications `Ready=False`
with reason `Conflict`. Reconciliation uses the last accepted configuration,
not resource creation time. These conflicts are distinct from runtime
tool-name conflicts.

After a restart, if the controller cannot establish which conflicting
configuration was accepted, the affected publications report `Ready=False`
with reason `Conflict`. The controller does not select a winner or replace
the last valid data-plane configuration. Praxis may still serve that configuration.

The selected providers contribute tools, prompts, and eligible resources without
separate enablement flags. Prefixes apply to tool and prompt names and to the
URI authority of `ui://` resources. Other resource schemes and `ui://` resources
without a prefix are not federated. Praxis reverses the public name or URI
mapping on dispatch and rewrites matching resource references in tool results.

Catalog allowlists use names after prefixing. A configured name need not
exist at admission: it becomes available only when it is discovered in the
selected aggregate and permitted by governance. Tool exclusions apply to
both `tools/list` and `tools/call`; prompt exclusions apply to both
`prompts/list` and `prompts/get`. There is no resource catalog allowlist.
Resource eligibility follows the provider scope and `ui://` rules, and caller
access follows governance.

For shared tool-name conflicts, the earlier backend in generated config order
keeps the name and the later backend's conflicting listing is excluded. The
controller renders a stable order. A call must match an exact public tool name
in the applicable catalog; there is no longest-prefix fallback. Runtime
catalog conflicts do not change readiness.

### Authentication and authorization

For inbound authentication and authorization, an MCPPublication inherits each
policy from `AIGateway.spec.mcp.governance` unless it supplies a replacement for
that policy. An omitted or empty governance block inherits both. Replacements
do not merge rules. If neither level configures authentication, MCP requests
are not authenticated. Flows that depend on a verified caller, such as
per-user discovery, still require one and cannot proceed anonymously.

Reuse OIDC and API-key verification. Serve one unauthenticated OAuth
protected-resource metadata document for the public MCP URL. It lists the
authorization servers configured by all effective policies on that URL,
requires no virtual-server header, and is omitted if no aggregate uses OAuth.

Pass native PPE authorization policy through without adding MCP-specific roles
or authorization rules. Filter each list and independently check each tool call,
prompt retrieval, or resource read. Authorize calls before delegating
credentials or dispatching upstream. Native policy belongs in governance.
Applying policy to list candidates is Praxis runtime work, not a separate
API field. See the [worked policy example](mcp.md#tool-authorization).

The YAML shape for supplying native policy is provisional. The
[controller prototype](mcp.md#tool-authorization) loaded both the gateway
authentication default and publication override with distinct fixed
call credentials for two backends in one publication. It did not verify
PPE delegation or establish the final governance YAML.

### Upstream authentication

Configure upstream delegation in `MCPPublication` governance, separately
from inbound authentication and from the provider's shared discovery credentials.
Call credentials can use a Secret-backed key, RFC 8693 exchange, or a
caller-specific Vault lookup. Rules that vary by backend belong in native
policy, not in per-provider API fields. Policy must receive a trusted backend
identity from routing, not from a caller-supplied header. Verify both paths:

- **`tools/call`:** Authenticate the caller when configured, then resolve the
  tool to a backend. On a cache miss, resolution can send `tools/list` using
  the configured discovery credential. Policy authorizes the resolved tool
  and backend. If policy denies the call, Praxis does not select a call
  credential or send `tools/call` upstream.
- **Per-user `tools/list`:** Authenticate the caller before discovery. Each
  upstream fetch exposes its own target to policy before credential selection.
  Verify that two caller-scoped backends receive only the credentials selected
  for their respective targets.

The pinned prototype used `mcp.tool.server_id` for call authorization. How PPE
receives the backend identity for policy-managed credential binding, on calls
and per-user discovery, remains open. Verify both paths by running the
controller-generated configuration in Praxis; loading the configuration alone
does not prove that PPE receives the target before each decision.

For per-user discovery use exchange or explicit passthrough for upstream
`tools/list` and `tools/call`. Enable passthrough only for the intended backend.
Both the gateway and that backend validate the token for their own resource.
Never forward a gateway-only token. Failed delegation blocks calls; a failed
per-user fetch omits that backend's tools without falling back to a shared
catalog or credential. See the [passthrough trade-off](api.md#55-mcp-publication-and-agent-routing-uc6).

### Example

This publication exposes the provider above. If its catalog contains `search`,
an authorized caller sees `finance_search` on the gateway's MCP endpoint (`/mcp` by default).

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPPublication
metadata:
  name: finance
  namespace: team-alpha
spec:
  tenantRef:
    name: team-alpha
  providers:
    - providerRef:
        name: finance-tools
      prefix: finance_
```

See the [worked MCP aggregation example](mcp.md) for the full Tenant and gateway configuration and the discovery and tool-call flows.

### Out of scope

- A client URL per backend, per-publication hostname, arbitrary match expressions,
  or a gateway selector on the publication.
- Resource catalog allowlists or discovery-only views that hide capabilities
  from lists but leave them callable.
- Stateful MCP and managed inference tool calling.

## Agent

### Definition

A deferred resource for registering and governing agent endpoints.

The entire Agent resource is out of scope for v1alpha1.
