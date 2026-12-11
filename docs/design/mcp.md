# Worked example: IT service desk

One `AIGateway` serves `https://it-support.example.com:8443`. The main
publication at `/mcp` gives help-desk staff access to a knowledge base, a ticket
system, and device tools. A search bot uses `/mcp/knowledge`, which exposes only
the knowledge base. A first-line support assistant uses a header-selected
catalog on `/mcp` with just article search, ticket lookup, and a troubleshooting
prompt.

This example is illustrative, not apply-ready. The
[enabled gateway paths](api-v1alpha1.md#capability-configuration) do not
change any backend endpoint. Native policy attachment and the resolved
backend attribute are open, so upstream delegation is described below rather
than shown as runnable policy.

## Configuration

The `it-support` namespace must contain these Secrets:

| Secret | Contents |
| --- | --- |
| `it-support-tls` | TLS certificate and key for `it-support.example.com`. |
| `knowledge-discovery` | `api-key`: key for shared discovery requests. |
| `knowledge-calls` | `api-key`: a different key for tool calls. |
| `service-desk-discovery` | `client-id` and `client-secret`: OAuth client credentials for shared discovery. |
| `service-desk-exchange` | `client-secret`: OAuth client secret for tool-call token exchange. |

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: Tenant
metadata:
  name: it-support
  namespace: it-support
spec:
  authorizedIdentities:
    - type: OIDC
  authorizedCredentials:
    - secretRef: { name: knowledge-discovery }
    - secretRef: { name: knowledge-calls }
    - secretRef: { name: service-desk-discovery }
    - secretRef: { name: service-desk-exchange }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: AIGateway
metadata:
  name: it-support-gateway
  namespace: it-support
spec:
  tenantRef: { name: it-support }
  endpoint:
    port: 8443
    tls:
      certificateRef: { name: it-support-tls }
  mcp:
    paths: [/mcp, /mcp/knowledge]
    governance:
      authentication:
        - type: OIDC
          issuerURL: https://sso.example.com/realms/it-support
          audiences: [it-support-gateway]
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: knowledge-base
  namespace: it-support
spec:
  tenantRef: { name: it-support }
  endpoint: https://knowledge-base.example.com/mcp
  discovery:
    mode: Broker
    authentication:
      type: APIKey
      header: X-Discovery-Key
      secretRef: { name: knowledge-discovery, key: api-key }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: service-desk
  namespace: it-support
spec:
  tenantRef: { name: it-support }
  endpoint: https://service-desk.example.com/mcp
  discovery:
    mode: Broker
    authentication:
      type: OAuth2ClientCredentials
      tokenURL: https://sso.example.com/realms/it-support/protocol/openid-connect/token
      clientIDRef: { name: service-desk-discovery, key: client-id }
      clientSecretRef: { name: service-desk-discovery, key: client-secret }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: device-management
  namespace: it-support
spec:
  tenantRef: { name: it-support }
  endpoint: https://device-management.example.com/mcp
  discovery:
    mode: PerUser
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPPublication
metadata:
  name: it-support
  namespace: it-support
spec:
  tenantRef: { name: it-support }
  match:
    path: /mcp
  providers:
    - providerRef: { name: knowledge-base }
      prefix: knowledge_
    - providerRef: { name: service-desk }
      prefix: tickets_
    - providerRef: { name: device-management }
      prefix: devices_
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPPublication
metadata:
  name: knowledge-search
  namespace: it-support
spec:
  tenantRef: { name: it-support }
  match:
    path: /mcp/knowledge
  providers:
    - providerRef: { name: knowledge-base }
      prefix: knowledge_
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPPublication
metadata:
  name: first-line-support
  namespace: it-support
spec:
  tenantRef: { name: it-support }
  match:
    path: /mcp
    header:
      name: X-Mcp-Virtualserver
      value: it-support/first-line-support
  providers:
    - providerRef: { name: knowledge-base }
      prefix: knowledge_
    - providerRef: { name: service-desk }
      prefix: tickets_
  catalog:
    tools: [knowledge_search, tickets_lookup]
    prompts: [knowledge_troubleshoot]
```

## Shared discovery and client listing

1. On a shared cache miss or refresh, Praxis requests `tools/list` from
   `knowledge-base` with `X-Discovery-Key` from `knowledge-discovery`. It does
   not send the separate tool-call key.
2. Praxis uses OAuth client credentials from `service-desk-discovery` to obtain
   a shared discovery token. The issuer sets its lifetime. Praxis does not
   use this token for ticket calls.
3. `device-management` has no shared discovery credential. On `tools/list`,
   Praxis authenticates the caller, combines the selected publication's shared
   tools with any per-user results, and filters the list through policy.

## Select a publication

| Request | Publication | Use |
| --- | --- | --- |
| `/mcp`, no selector header | `it-support` | Help-desk staff use the full set of providers, subject to caller permissions. |
| `/mcp/knowledge` | `knowledge-search` | An internal search bot uses the same knowledge base without access to tickets or device tools on this path. |
| `/mcp` with `X-Mcp-Virtualserver: it-support/first-line-support` | `first-line-support` | A triage assistant can search articles, look up tickets, and use the troubleshooting prompt. |

An unknown selector value on `/mcp` fails without falling back. The knowledge
path has no header matcher. All three publications inherit the gateway's OIDC
settings. Each path has its own unauthenticated OAuth metadata document.

The header selects a catalog, not a role. For example, a support lead can
escalate a ticket on the full publication, but `tickets_escalate` is neither
listed nor callable on `first-line-support`. Device tools are also unavailable
there because that publication does not wire in `device-management`.
The allowlists cover tools and prompts, not resources. Omit an allowlist to
keep all discovered entries of that kind permitted by policy, or set it to
`[]` to expose none.

## Upstream credential rules

Configure native delegation policy in publication governance. `it-support`
needs all three backend rules below, `knowledge-search` needs only the
knowledge-base rule, and `first-line-support` needs the knowledge-base and
service-desk rules. Select credentials using the trusted resolved backend,
not the caller's selector header. The controller prototype will inform the
governance YAML, and the generated configuration must be run in Praxis to
verify which backend attribute PPE can use at each decision point.

## Call the knowledge base with a separate API key

1. A user or search bot calls `knowledge_search` with an OIDC access token.
   The gateway authenticates the caller.
2. Praxis resolves `knowledge_search` to `search` on `knowledge-base`.
   PPE checks that the caller has `knowledge-reader`.
3. After authorization, Praxis injects `X-Tool-Call-Key` from `knowledge-calls`
   and forwards the call. It sends neither the OIDC token nor the discovery key.

Every authorized caller uses the same backend call key.

## Exchange a caller token for ticket operations

1. An agent calls `tickets_lookup` with an OIDC access token. After authentication,
   Praxis resolves the call to `lookup` on `service-desk` and PPE checks for
   `support-agent`. On the full publication, `tickets_escalate` instead checks
   for `support-lead`.
2. After authorization, Praxis sends the caller's access token as the
   `subject_token` to the [RFC 8693 exchange endpoint](https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1).
   It uses the configured exchange client and `service-desk-exchange` Secret
   to request a token for `https://service-desk.example.com/mcp`. The issuer
   must permit the exchange.
3. Praxis calls the ticket system with the exchanged token so that the backend
   can act on behalf of the agent. It sends neither the original token nor
   the shared discovery token. Exchange failure blocks the call.

## Discover and call device tools with the caller's token

1. The issuer intentionally issues an access token valid for both the gateway
   and `device-management`. The gateway validates it for its own resource and
   checks that the token is also intended for the configured backend before
   forwarding it.
2. On a per-user cache miss or refresh, the explicit passthrough rule forwards
   the unchanged token to `device-management` for `tools/list`. The backend
   validates it and advertises `diagnose` only to callers with device diagnostics
   permissions. Praxis caches results by backend and caller credential scope.
3. A call to `devices_diagnose` resolves to `diagnose` on `device-management`.
   PPE checks for `endpoint-admin` before Praxis forwards the same token.
   The backend validates the token and enforces device access.

If the token is valid only for the gateway, do not forward it. The device tools
are omitted from the list and calls to them fail. The shared knowledge and
ticket catalogs remain available.

Passthrough is an explicit opt-in. Review which components receive the token and which trust boundaries it crosses. [The proposal recommends token exchange](api.md#55-mcp-publication-and-agent-routing-uc6) when the gateway and MCP server should not accept the same credential.

## Tool authorization

This native Praxis policy fragment illustrates call authorization. The
gateway uses its generated JWT authentication configuration and the
[Keycloak claim mapper](https://github.com/praxis-proxy/policy/blob/main/crates/builtins/src/plugins/identity_jwt/presets/keycloak.json)
to populate `subject.roles` from the verified token's `realm_access.roles` claim.

The call flows show the intended order. Praxis may need to classify and
resolve the backend locally first, then authenticate and authorize in one
PPE filter instead of putting separate policy filters around the MCP filter.
Local resolution does not send an upstream request or delegate credentials.

```yaml
routes:
  - tool: knowledge_search
    authorization:
      pre_invocation:
        - cel:
            expr: "has(subject.roles) && 'knowledge-reader' in subject.roles"
  - tool: tickets_lookup
    authorization:
      pre_invocation:
        - cel:
            expr: "has(subject.roles) && 'support-agent' in subject.roles"
  - tool: tickets_escalate
    authorization:
      pre_invocation:
        - cel:
            expr: "has(subject.roles) && 'support-lead' in subject.roles"
  - tool: devices_diagnose
    authorization:
      pre_invocation:
        - cel:
            expr: "has(subject.roles) && 'endpoint-admin' in subject.roles"
```

These [native APL tool routes](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/security/policy.md)
assume that the classifier presents public tool names to PPE before prefix
stripping. Use the routes for the tools exposed by each publication. For
example, a caller without `support-lead` is denied when calling
`tickets_escalate` on the full publication, before any token exchange.

`pre_invocation` checks calls only. The intended list policy also omits tools
that callers cannot invoke. [Praxis #2328](https://github.com/praxis-proxy/ai/issues/2328)
tracks the list-policy hook; this fragment does not implement it.
