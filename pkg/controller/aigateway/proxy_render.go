package aigateway

import (
	"fmt"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const (
	// sharedListenerName names the single listener every generated Proxy
	// carries. It doubles as a container and Service port name, so it must
	// be an RFC 6335 name of at most 15 characters.
	sharedListenerName = "shared"

	// Chain names, one per capability. Each is also the prefix of its filter
	// entry's name, which must be unique across the listener's chains.
	chatCompletionsChainName = "chat-completions"
	responsesChainName       = "responses"
	mcpChainName             = "mcp"

	// Request paths the generated dispatch routes to each capability.
	chatCompletionsPath = "/v1/chat/completions"
	responsesPath       = "/v1/responses"
	mcpPathPrefix       = "/mcp"

	// unimplementedFilterType answers a request without contacting an
	// upstream. Each capability's chain carries one until its real
	// processing lands.
	unimplementedFilterType = "static_response"

	// unimplementedStatus is the response to a dispatched request the
	// gateway cannot yet serve.
	unimplementedStatus = 501

	// defaultReplicas, defaultBindAddress and defaultFailureMode mirror the
	// Proxy CRD's own defaults for the fields rendered here. See renderProxy
	// on why they are written out rather than left to the API server.
	defaultReplicas    = int32(1)
	defaultBindAddress = "0.0.0.0"
	defaultFailureMode = praxisv1alpha1.FailureModeClosed
)

// renderProxy translates an AIGateway into the Proxy that realises it: a
// shared listener on spec.endpoint, and one filter chain per selected
// capability, dispatched by request method and path.
//
// It is a pure function of its arguments and must stay deterministic: the
// reconciler writes the result through CreateOrUpdate, and a render that
// varied between identical inputs would never settle.
//
// Every field the API server defaults on a stored Proxy — spec.replicas,
// each listener's bindAddress and each filter entry's failureMode — is
// rendered here with the value the server defaults it to. CreateOrUpdate
// compares the stored object against the rendered one, and the stored object
// carries the defaults, so an unrendered default would differ on every
// reconcile and send a pointless write each time.
//
// endpoint.tls.certificateRef is copied onto the listener unresolved. The
// Proxy controller resolves and mounts listener certificates.
//
// Three parts of the spec reach no filter yet, and their absence here is
// deliberate rather than an oversight: spec.governance, whose authentication
// and rate limiting need filters that do not exist; the Responses API's
// conversationState.secretRef, which has no store to point at; and
// keySource.secretRef, which only the unwritten authentication filter would
// read. Each capability's chain answers 501 until its processing lands, so
// rendering a reference nothing consumes would promise enforcement the
// runtime does not perform.
func renderProxy(gw *aigatewayv1alpha1.AIGateway, image string) *praxisv1alpha1.Proxy {
	chains := renderFilterChains(gw)

	chainNames := make([]string, 0, len(chains))
	for _, chain := range chains {
		chainNames = append(chainNames, chain.Name)
	}

	listener := praxisv1alpha1.Listener{
		Name:         sharedListenerName,
		Port:         gw.Spec.Endpoint.Port,
		BindAddress:  new(defaultBindAddress),
		FilterChains: chainNames,
	}
	if gw.Spec.Endpoint.TLS != nil {
		listener.TLS = &praxisv1alpha1.ListenerTLS{
			CertificateRef: praxisv1alpha1.LocalReference{
				Name: gw.Spec.Endpoint.TLS.CertificateRef.Name,
			},
		}
	}

	return &praxisv1alpha1.Proxy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      gw.Name,
			Namespace: gw.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "aigateway",
				"app.kubernetes.io/instance":   gw.Name,
				"app.kubernetes.io/managed-by": "gateway-controller",
			},
		},
		Spec: praxisv1alpha1.ProxySpec{
			Image:        image,
			Replicas:     renderReplicas(gw),
			FilterChains: chains,
			Listeners:    []praxisv1alpha1.Listener{listener},
		},
	}
}

// renderReplicas returns the gateway's replica count, or the Proxy CRD's own
// default where the gateway does not state one.
func renderReplicas(gw *aigatewayv1alpha1.AIGateway) *int32 {
	if gw.Spec.Runtime == nil || gw.Spec.Runtime.Replicas == nil {
		return new(defaultReplicas)
	}
	// Copy rather than alias: the gateway comes from a shared cache.
	return new(*gw.Spec.Runtime.Replicas)
}

// renderFilterChains returns one chain per selected capability, in a fixed
// order, gated on the requests that capability serves. The apiserver rejects
// a gateway that selects none, so the result is never empty.
func renderFilterChains(gw *aigatewayv1alpha1.AIGateway) []praxisv1alpha1.ProxyFilterChain {
	var chains []praxisv1alpha1.ProxyFilterChain

	if gw.Spec.Inference != nil {
		if gw.Spec.Inference.ChatCompletions != nil {
			chains = append(chains, unimplementedChain(chatCompletionsChainName,
				exactPathMatch(chatCompletionsPath, "POST")))
		}
		if gw.Spec.Inference.Responses != nil {
			chains = append(chains, unimplementedChain(responsesChainName,
				exactPathMatch(responsesPath, "POST")))
		}
	}

	if gw.Spec.MCP != nil {
		chains = append(chains, unimplementedChain(mcpChainName,
			prefixPathMatch(mcpPathPrefix)))
	}

	return chains
}

// unimplementedChain builds a capability's chain: the dispatch condition that
// selects it, and a placeholder response.
func unimplementedChain(name string, match praxisv1alpha1.RequestMatch) praxisv1alpha1.ProxyFilterChain {
	return praxisv1alpha1.ProxyFilterChain{
		Name: name,
		Conditions: []praxisv1alpha1.RequestCondition{
			{When: &match},
		},
		Filters: []praxisv1alpha1.FilterEntry{{
			Name:        fmt.Sprintf("%s-unimplemented", name),
			FailureMode: new(defaultFailureMode),
			InlineFilter: &praxisv1alpha1.InlineFilter{
				Type: unimplementedFilterType,
				Config: &runtime.RawExtension{
					Raw: fmt.Appendf(nil, `{"status":%d}`, unimplementedStatus),
				},
			},
		}},
	}
}

// exactPathMatch gates a chain on one path and method.
func exactPathMatch(path string, methods ...string) praxisv1alpha1.RequestMatch {
	return praxisv1alpha1.RequestMatch{
		Path:    &path,
		Methods: methods,
	}
}

// prefixPathMatch gates a chain on a path prefix.
func prefixPathMatch(prefix string) praxisv1alpha1.RequestMatch {
	return praxisv1alpha1.RequestMatch{
		PathPrefix: &prefix,
	}
}
