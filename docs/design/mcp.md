# Worked example: Aggregate three MCP servers

One `AIGateway` exposes tools from `old-things`, `new-things`, and `peruser-things` at `https://things.example.com:8443/mcpstuff`. Clients authenticate to the gateway with OIDC. The first two providers use broker discovery. The third uses explicit token passthrough for per-user discovery and tool calls. The `MCP` publications set the public tool names and determine which backend receives each call.

This example is illustrative, not apply-ready. The [v1alpha1 design](api-v1alpha1.md#mcp) currently describes `/mcp`; `mcp.path` and the credential field shapes below show proposed configuration, not finalized API fields. The public path does not change the backends' `/mcp` endpoints.

## Configuration

The `things` namespace must contain these Secrets:

| Secret | Contents |
| --- | --- |
| `things-gateway-tls` | TLS certificate and key for `things.example.com`. |
| `old-things-discovery` | `api-key`: key for background `tools/list` requests. |
| `old-things-calls` | `api-key`: a different key for `tools/call` requests. |
| `new-things-oauth` | `client-id` and `client-secret`: OAuth client credentials for background discovery. |
| `new-things-exchange` | `client-secret`: OAuth client secret used by the gateway for tool-call token exchange. |

```yaml
apiVersion: aigateway.praxis.io/v1alpha1
kind: Tenant
metadata:
  name: things
  namespace: things
spec:
  authorizedIdentities:
    - type: OIDC
  authorizedCredentials:
    - secretRef: { name: old-things-discovery }
    - secretRef: { name: old-things-calls }
    - secretRef: { name: new-things-oauth }
    - secretRef: { name: new-things-exchange }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: AIGateway
metadata:
  name: things-gateway
  namespace: things
spec:
  tenantRef: { name: things }
  endpoint:
    port: 8443
    tls:
      certificateRef: { name: things-gateway-tls }
  mcp:
    path: /mcpstuff
  governance:
    authentication:
      - type: OIDC
        issuerURL: https://sso.example.com/realms/things
        audiences: [things-gateway]
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: old-things
  namespace: things
spec:
  tenantRef: { name: things }
  endpoint: https://old-things.example.com/mcp
  discovery:
    mode: Broker
    authentication:
      type: APIKey
      header: X-Discovery-Key
      secretRef: { name: old-things-discovery, key: api-key }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: new-things
  namespace: things
spec:
  tenantRef: { name: things }
  endpoint: https://new-things.example.com/mcp
  discovery:
    mode: Broker
    authentication:
      type: OAuth2ClientCredentials
      tokenURL: https://sso.example.com/realms/things/protocol/openid-connect/token
      clientIDRef: { name: new-things-oauth, key: client-id }
      clientSecretRef: { name: new-things-oauth, key: client-secret }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCPProvider
metadata:
  name: peruser-things
  namespace: things
spec:
  tenantRef: { name: things }
  endpoint: https://peruser-things.example.com/mcp
  discovery:
    mode: PerUser
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCP
metadata:
  name: old-things
  namespace: things
spec:
  tenantRef: { name: things }
  providers:
    - providerRef: { name: old-things }
  prefix: old_things_
  governance:
    authentication:
      type: APIKey
      header: X-Tool-Call-Key
      secretRef: { name: old-things-calls, key: api-key }
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCP
metadata:
  name: new-things
  namespace: things
spec:
  tenantRef: { name: things }
  providers:
    - providerRef: { name: new-things }
  prefix: new_things_
  governance:
    authentication:
      type: RFC8693
      tokenURL: https://sso.example.com/realms/things/protocol/openid-connect/token
      clientID: things-gateway-exchange
      clientSecretRef: { name: new-things-exchange, key: client-secret }
      resource: https://new-things.example.com/mcp
---
apiVersion: aigateway.praxis.io/v1alpha1
kind: MCP
metadata:
  name: peruser-things
  namespace: things
spec:
  tenantRef: { name: things }
  providers:
    - providerRef: { name: peruser-things }
  prefix: peruser_things_
  governance:
    authentication:
      type: Passthrough
```

## Background discovery and client listing

1. For `old-things`, the broker reads `old-things-discovery` and sends `tools/list` with `X-Discovery-Key`. It does not use the tool-call key.
2. For `new-things`, the broker reads the client ID and client secret from `new-things-oauth` and sends a client credentials request to the configured token URL. It sends `tools/list` with the resulting bearer token. The issuer sets the token lifetime; if it issues a long-lived token, the broker can reuse it and obtain a replacement before it expires. `peruser-things` has no background discovery request or credential.
3. The broker keeps a separate catalog of original tool names for each broker-discovered provider. When a client sends `tools/list` to `/mcpstuff`, the gateway authenticates the caller and combines the published broker catalogs with the caller's `peruser-things` catalog. If all three servers return `search`, the three public names are `old_things_search`, `new_things_search`, and `peruser_things_search`. The broker does not receive the caller's token. Per-tool filtering of the aggregate list is still open.

## Tool calls to `old-things`

1. The client sends `tools/call` for `old_things_search` to `/mcpstuff` with its OIDC bearer token. The gateway authenticates the client and applies any configured tool authorization.
2. The gateway selects the `old-things` publication and sends `tools/call` for `search` to the backend. It injects `X-Tool-Call-Key` from `old-things-calls`. It sends neither the caller's OIDC token nor `X-Discovery-Key`.

The call uses **credential substitution**, not per-user token exchange. Every authorized caller uses the same backend API key.

## Tool calls to `new-things`

1. The client sends `tools/call` for `new_things_search` to the same gateway endpoint. The gateway authenticates the client with OIDC and applies any configured tool authorization.
2. The gateway selects the `new-things` publication. After authorizing the call, it sends the caller's access token as the `subject_token` to the configured [RFC 8693 exchange endpoint](https://www.rfc-editor.org/rfc/rfc8693.html#section-2.1), using the configured exchange client and requesting a token for `new-things`. The issuer must permit the gateway to exchange the token on behalf of the caller for that resource.
3. The gateway sends `tools/call` for `search` with the exchanged bearer token. It sends neither the original caller token nor the broker's discovery token. If exchange fails, the call fails without fallback. The shared catalog still comes from broker discovery.

## Per-user discovery and calls to `peruser-things`

1. The issuer intentionally issues the caller an access token valid for both the gateway and `peruser-things`. The client presents it at `/mcpstuff`. The gateway validates the token for its own resource and checks that it is also intended for the configured MCP server before forwarding it.
2. For `tools/list`, the gateway forwards the unchanged bearer token to `peruser-things`. The server validates the token for its own resource and returns that caller's tools. The gateway prefixes the names before adding them to the aggregate list. No broker catalog is used for this provider.
3. For `tools/call` to `peruser_things_search`, the gateway checks any configured Praxis call policy before forwarding `search` with the same bearer token. The server validates the token for its own resource.

If the token is valid only for the gateway, do not forward it. Omit `peruser-things` from the caller's list and reject calls to it without falling back to a shared credential. The two broker-discovered providers remain available.

Passthrough is an explicit opt-in. Review which components receive the token and which trust boundaries it crosses. [The proposal recommends token exchange](api.md#55-mcp-publication-and-agent-routing-uc6) when the gateway and MCP server should not accept the same credential.

## Tool authorization exploration

Tool authorization is TBD. This example shows the native Praxis policy fragment as it would appear in the MCP chain's policy file, not a field on `AIGateway` or `MCP`. Keep the generated JWT authentication configuration and use the [Keycloak claim mapper](https://github.com/praxis-proxy/policy/blob/main/crates/builtins/src/plugins/identity_jwt/presets/keycloak.json) to populate `subject.roles` from the verified access token's `realm_access.roles` claim.

```yaml
routes:
  - tool: old_things_search
    authorization:
      pre_invocation:
        - cel:
            expr: >-
              has(subject.roles) &&
              'things-reader' in subject.roles &&
              'legacy-reader' in subject.roles
  - tool: new_things_search
    authorization:
      pre_invocation:
        - cel:
            expr: "has(subject.roles) && 'things-reader' in subject.roles"
  - tool: peruser_things_search
    authorization:
      pre_invocation:
        - cel:
            expr: "has(subject.roles) && 'things-reader' in subject.roles"
```

These [native APL tool routes](https://github.com/praxis-proxy/praxis/blob/main/docs/filters/http/security/policy.md) assume the classifier presents the public tool name to the policy filter before prefix stripping. A caller with `things-reader` passes the call check for `new_things_search` and `peruser_things_search`. Calling `old_things_search` also requires `legacy-reader`; if the check fails, the gateway does not send the backend API key.

`pre_invocation` checks calls only. These rules do not filter `tools/list` or produce the allowed-tool set that the Praxis MCP POC uses. The open question is how to apply the same policy to each list candidate so that tools a caller cannot invoke are also omitted.
