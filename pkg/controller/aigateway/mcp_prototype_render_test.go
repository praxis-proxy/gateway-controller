package aigateway

import (
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/yaml"

	gatewayapi "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	coreapi "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

// These inputs belong to the offline prototype, not the Kubernetes API.
type mcpPrototypeInput struct {
	Tenant        gatewayapi.Tenant    `json:"tenant"`
	Gateway       gatewayapi.AIGateway `json:"gateway"`
	MCPGovernance prototypeGovernance  `json:"mcpGovernance"`
	Providers     []struct {
		Name     string `json:"name"`
		Endpoint string `json:"endpoint"`
	} `json:"providers"`
	Publication struct {
		Governance prototypeGovernance `json:"governance"`
		Providers  []struct {
			ProviderRef    string `json:"providerRef"`
			Prefix         string `json:"prefix"`
			CallPolicyTool string `json:"callPolicyTool"`
			FixtureCallKey string `json:"fixtureCallKey"`
			Exchange       *struct {
				TokenURL        string `json:"tokenURL"`
				ClientID        string `json:"clientID"`
				Audience        string `json:"audience"`
				ClientSecretEnv string `json:"clientSecretEnv"`
			} `json:"exchange"`
		} `json:"providers"`
	} `json:"publication"`
}

type prototypeGovernance struct {
	Audiences []string `json:"audiences"`
	ToolRole  string   `json:"toolRole"`
}

type prototypeObject = map[string]any

func renderMCPPrototype(input *mcpPrototypeInput, image string) (*coreapi.Proxy, *coreapi.Policy, error) {
	gw := &input.Gateway
	if gw.Spec.MCP == nil || gw.Spec.Inference != nil || gw.Spec.TenantRef.Name != input.Tenant.Name || gw.Namespace != input.Tenant.Namespace {
		return nil, nil, fmt.Errorf("prototype requires an MCP-only gateway and its same-namespace tenant")
	}
	if !slices.ContainsFunc(input.Tenant.Spec.AuthorizedIdentities, func(identity gatewayapi.AuthorizedIdentity) bool { return identity.Type == "OIDC" }) {
		return nil, nil, fmt.Errorf("tenant must authorize OIDC")
	}
	if gw.Spec.Governance == nil || len(gw.Spec.Governance.Authentication) != 1 || gw.Spec.Governance.Authentication[0].Type != "OIDC" {
		return nil, nil, fmt.Errorf("prototype requires one gateway OIDC configuration")
	}
	identity := gw.Spec.Governance.Authentication[0]
	audiences := identity.Audiences
	if len(input.Publication.Governance.Audiences) != 0 {
		audiences = input.Publication.Governance.Audiences
	}
	role := input.Publication.Governance.ToolRole
	if role == "" {
		role = input.MCPGovernance.ToolRole
	}
	plugins := []prototypeObject{{
		"name": "gateway-oidc", "kind": "identity/jwt", "hooks": []string{"identity.resolve"}, "on_error": "fail",
		"config": prototypeObject{
			"role": "user", "credential": prototypeObject{"kind": "header", "name": "Authorization"}, "claim_mapper": "keycloak",
			"trusted_issuers": []prototypeObject{{
				"issuer": identity.IssuerURL, "audiences": audiences, "algorithms": []string{"RS256"},
				"decoding_key": prototypeObject{"kind": "pem_file", "path": "/etc/praxis/fixture/jwt.pem"},
			}},
		},
	}}
	policy := &coreapi.Policy{ObjectMeta: metav1.ObjectMeta{Name: gw.Name + "-mcp", Namespace: gw.Namespace}}
	entries := []coreapi.FilterEntry{
		prototypeFilter("mcp-classify", "mcp", nil),
		{Name: "mcp-policy", Ref: &coreapi.FilterReference{Group: coreapi.Group, Kind: coreapi.PolicyKind, Name: policy.Name}, FailureMode: new(defaultFailureMode)},
	}
	endpoints := make(map[string]*url.URL, len(input.Providers))
	for _, provider := range input.Providers {
		endpoint, err := url.Parse(provider.Endpoint)
		if err != nil || endpoint.Scheme != "http" || endpoint.Port() == "" || endpoint.Path == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
			return nil, nil, fmt.Errorf("provider %q requires a fixture HTTP endpoint with explicit port and path", provider.Name)
		}
		if _, exists := endpoints[provider.Name]; exists {
			return nil, nil, fmt.Errorf("duplicate provider %q", provider.Name)
		}
		endpoints[provider.Name] = endpoint
	}
	var servers, upstreams, routes []prototypeObject
	var clusters []coreapi.UpstreamCluster
	for _, mapping := range input.Publication.Providers {
		endpoint, ok := endpoints[mapping.ProviderRef]
		if !ok {
			return nil, nil, fmt.Errorf("provider %q not registered", mapping.ProviderRef)
		}
		tool := mapping.CallPolicyTool
		servers = append(servers, prototypeObject{"name": mapping.ProviderRef, "cluster": mapping.ProviderRef, "path": endpoint.EscapedPath(), "tool_prefix": mapping.Prefix,
			"discover": true})
		clusters = append(clusters, coreapi.UpstreamCluster{Name: mapping.ProviderRef, Endpoints: []string{endpoint.Host}})
		upstreams = append(upstreams, prototypeObject{"name": mapping.ProviderRef})
		if exchange := mapping.Exchange; exchange != nil {
			plugin := "ticket-exchange"
			plugins = append(plugins, prototypeObject{
				"name": plugin, "kind": "delegator/oauth", "hooks": []string{"token.delegate"},
				"capabilities": []string{"read_inbound_credentials", "write_delegated_tokens"},
				"config": prototypeObject{"token_endpoint": exchange.TokenURL, "client_id": exchange.ClientID,
					"client_secret_source": prototypeObject{"kind": "env_var", "name": exchange.ClientSecretEnv}},
			})
			routes = append(routes, prototypeObject{"tool": tool, "authorization": prototypeObject{
				"pre_invocation": []any{
					prototypeObject{"cel": prototypeObject{"expr": fmt.Sprintf("has(subject.roles) && %q in subject.roles", role)}},
					fmt.Sprintf("delegate(%s, target: %s, audience: %s)", plugin, mapping.ProviderRef, exchange.Audience),
				},
			}})
		} else if strings.HasSuffix(mapping.FixtureCallKey, "-fixture") {
			// Deliberately public sentinel, not a way to transport real Secrets.
			entry := prototypeFilter("knowledge-call-key", "headers", prototypeObject{
				"request_set":    []prototypeObject{{"name": "X-Tool-Call-Key", "value": mapping.FixtureCallKey}},
				"request_remove": []string{"Authorization"},
			})
			entry.Conditions = []coreapi.RequestCondition{{When: &coreapi.RequestMatch{Headers: map[string]string{"x-praxis-mcp-method": "tools/call", "x-praxis-mcp-name": tool}}}}
			entries = append(entries, entry)
		} else {
			return nil, nil, fmt.Errorf("provider %q requires exchange or a public fixture call key", mapping.ProviderRef)
		}
	}
	entries = append(entries,
		prototypeFilter("mcp-broker", "mcp", prototypeObject{"path": "/mcp", "protocol_profile": "stateless", "servers": servers}),
		prototypeFilter("mcp-upstreams", "load_balancer", prototypeObject{"clusters": upstreams}),
	)
	document, err := yaml.Marshal(prototypeObject{"plugins": plugins, "global": prototypeObject{"authentication": []string{"gateway-oidc"}}, "routes": routes})
	if err != nil {
		return nil, nil, err
	}
	policy.Spec.Document = string(document)
	proxy := renderProxy(gw, image)
	proxy.Spec.Clusters = clusters
	// Both offline smoke-test backends run in the isolated container's network.
	proxy.Spec.InsecureOptions = &coreapi.InsecureOptions{AllowPrivateEndpoints: new(true)}
	for i := range proxy.Spec.FilterChains {
		chain := &proxy.Spec.FilterChains[i]
		if chain.Name == mcpChainName {
			// Praxis applies chain conditions to the filters and rejects
			// conditional security filters. Start with an MCP-only listener.
			chain.Conditions = nil
			chain.Filters = entries
		}
	}
	return proxy, policy, nil
}

func prototypeFilter(name, kind string, config prototypeObject) coreapi.FilterEntry {
	entry := coreapi.FilterEntry{Name: name, FailureMode: new(defaultFailureMode), InlineFilter: &coreapi.InlineFilter{Type: kind}}
	if config != nil {
		// Only built-in JSON types are used in the native filter configs above.
		data, err := json.Marshal(config)
		if err != nil {
			panic(err)
		}
		entry.InlineFilter.Config = &runtime.RawExtension{Raw: data}
	}
	return entry
}
