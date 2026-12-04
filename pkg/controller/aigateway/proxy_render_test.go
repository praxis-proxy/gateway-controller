package aigateway

import (
	"encoding/json"
	"reflect"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	aigatewayv1alpha1 "github.com/praxis-proxy/gateway-controller/api/aigateway/v1alpha1"
	praxisv1alpha1 "github.com/praxis-proxy/gateway-controller/api/praxis/v1alpha1"
)

const testImage = "ghcr.io/praxis-proxy/praxis@sha256:test"

// testGateway builds a minimal valid gateway the cases below vary.
func testGateway(mutate func(*aigatewayv1alpha1.AIGateway)) *aigatewayv1alpha1.AIGateway {
	gw := &aigatewayv1alpha1.AIGateway{
		ObjectMeta: metav1.ObjectMeta{Name: "team-alpha-gw", Namespace: "team-alpha"},
		Spec: aigatewayv1alpha1.AIGatewaySpec{
			TenantRef: aigatewayv1alpha1.LocalObjectReference{Name: "team-alpha"},
			Endpoint:  aigatewayv1alpha1.EndpointSpec{Port: 8080},
			Inference: &aigatewayv1alpha1.InferenceSpec{
				ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
			},
		},
	}
	if mutate != nil {
		mutate(gw)
	}
	return gw
}

func TestRenderProxy_Chains(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		mutate     func(*aigatewayv1alpha1.AIGateway)
		wantChains []string
	}{
		{
			name: "chat completions only",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Inference = &aigatewayv1alpha1.InferenceSpec{
					ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
				}
			},
			wantChains: []string{"chat-completions"},
		},
		{
			name: "responses only",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Inference = &aigatewayv1alpha1.InferenceSpec{
					Responses: &aigatewayv1alpha1.ResponsesSpec{},
				}
			},
			wantChains: []string{"responses"},
		},
		{
			name: "mcp only",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Inference = nil
				gw.Spec.MCP = &aigatewayv1alpha1.MCPSpec{}
			},
			wantChains: []string{"mcp"},
		},
		{
			name: "both inference apis",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Inference = &aigatewayv1alpha1.InferenceSpec{
					ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
					Responses:       &aigatewayv1alpha1.ResponsesSpec{},
				}
			},
			wantChains: []string{"chat-completions", "responses"},
		},
		{
			name: "every capability",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Inference = &aigatewayv1alpha1.InferenceSpec{
					ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
					Responses:       &aigatewayv1alpha1.ResponsesSpec{},
				}
				gw.Spec.MCP = &aigatewayv1alpha1.MCPSpec{}
			},
			wantChains: []string{"chat-completions", "responses", "mcp"},
		},
		{
			name: "responses with conversation state selects the api once",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Inference = &aigatewayv1alpha1.InferenceSpec{
					Responses: &aigatewayv1alpha1.ResponsesSpec{
						ConversationState: &aigatewayv1alpha1.ConversationStateSpec{
							SecretRef: aigatewayv1alpha1.LocalObjectReference{Name: "state"},
						},
					},
				}
			},
			wantChains: []string{"responses"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			proxy := renderProxy(testGateway(tt.mutate), testImage)

			var gotChains []string
			for _, chain := range proxy.Spec.FilterChains {
				gotChains = append(gotChains, chain.Name)
			}
			if !reflect.DeepEqual(tt.wantChains, gotChains) {
				t.Errorf("chain names = %v, want %v", gotChains, tt.wantChains)
			}

			// The listener must reference every chain, in the same order.
			listener := proxy.Spec.Listeners[0]
			if !reflect.DeepEqual(tt.wantChains, listener.FilterChains) {
				t.Errorf("listener chain references = %v, want %v", listener.FilterChains, tt.wantChains)
			}
		})
	}
}

func TestRenderProxy_Dispatch(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		chain          string
		wantPath       string
		wantPathPrefix string
		wantMethods    []string
	}{
		{
			name:        "chat completions dispatches on its exact path",
			chain:       "chat-completions",
			wantPath:    "/v1/chat/completions",
			wantMethods: []string{"POST"},
		},
		{
			name:        "responses dispatches on its exact path",
			chain:       "responses",
			wantPath:    "/v1/responses",
			wantMethods: []string{"POST"},
		},
		{
			name:           "mcp dispatches on a path prefix",
			chain:          "mcp",
			wantPathPrefix: "/mcp",
		},
	}

	gw := testGateway(func(gw *aigatewayv1alpha1.AIGateway) {
		gw.Spec.Inference = &aigatewayv1alpha1.InferenceSpec{
			ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
			Responses:       &aigatewayv1alpha1.ResponsesSpec{},
		}
		gw.Spec.MCP = &aigatewayv1alpha1.MCPSpec{}
	})
	proxy := renderProxy(gw, testImage)

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			chain := findChain(t, proxy, tt.chain)
			if len(chain.Conditions) != 1 {
				t.Fatalf("chain %q has %d conditions, want exactly 1", tt.chain, len(chain.Conditions))
			}
			when := chain.Conditions[0].When
			if when == nil {
				t.Fatalf("chain %q gates on unless, want when", tt.chain)
			}

			gotPath := derefOr(when.Path, "")
			if gotPath != tt.wantPath {
				t.Errorf("chain %q path = %q, want %q", tt.chain, gotPath, tt.wantPath)
			}
			gotPrefix := derefOr(when.PathPrefix, "")
			if gotPrefix != tt.wantPathPrefix {
				t.Errorf("chain %q pathPrefix = %q, want %q", tt.chain, gotPrefix, tt.wantPathPrefix)
			}
			if !reflect.DeepEqual(tt.wantMethods, when.Methods) {
				t.Errorf("chain %q methods = %v, want %v", tt.chain, when.Methods, tt.wantMethods)
			}
		})
	}
}

// TestRenderProxy_UnimplementedPlaceholder pins the placeholder filter each
// chain carries.
func TestRenderProxy_UnimplementedPlaceholder(t *testing.T) {
	t.Parallel()

	gw := testGateway(func(gw *aigatewayv1alpha1.AIGateway) {
		gw.Spec.Inference = &aigatewayv1alpha1.InferenceSpec{
			ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
			Responses:       &aigatewayv1alpha1.ResponsesSpec{},
		}
		gw.Spec.MCP = &aigatewayv1alpha1.MCPSpec{}
	})
	proxy := renderProxy(gw, testImage)

	seen := map[string]bool{}
	for _, chain := range proxy.Spec.FilterChains {
		if len(chain.Filters) != 1 {
			t.Errorf("chain %q has %d filters, want exactly 1", chain.Name, len(chain.Filters))
			continue
		}
		entry := chain.Filters[0]

		// Entry names must be unique across the listener's chains.
		if seen[entry.Name] {
			t.Errorf("duplicate filter entry name %q in the listener pipeline", entry.Name)
		}
		seen[entry.Name] = true

		if entry.InlineFilter == nil {
			t.Fatalf("chain %q filter %q is not an inline filter", chain.Name, entry.Name)
		}
		if entry.InlineFilter.Type != "static_response" {
			t.Errorf("chain %q filter type = %q, want static_response", chain.Name, entry.InlineFilter.Type)
		}

		var config map[string]any
		if err := json.Unmarshal(entry.InlineFilter.Config.Raw, &config); err != nil {
			t.Fatalf("chain %q inline config is not valid JSON: %v", chain.Name, err)
		}
		if got := config["status"]; got != float64(501) {
			t.Errorf("chain %q status = %v, want 501", chain.Name, got)
		}
		// The Proxy renderer rejects reserved keys in an inline config.
		for _, reserved := range []string{"name", "filter", "failure_mode", "conditions", "response_conditions", "config_path"} {
			if _, ok := config[reserved]; ok {
				t.Errorf("chain %q inline config sets reserved key %q", chain.Name, reserved)
			}
		}
	}
}

func TestRenderProxy_Listener(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		mutate  func(*aigatewayv1alpha1.AIGateway)
		wantTLS string // certificateRef name, empty for no TLS
	}{
		{
			name:    "no tls",
			mutate:  nil,
			wantTLS: "",
		},
		{
			name: "tls certificate ref is passed through",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Endpoint.TLS = &aigatewayv1alpha1.EndpointTLSSpec{
					CertificateRef: aigatewayv1alpha1.LocalObjectReference{Name: "gateway-tls"},
				}
			},
			wantTLS: "gateway-tls",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gw := testGateway(tt.mutate)
			gw.Spec.Endpoint.Port = 8443
			proxy := renderProxy(gw, testImage)

			if len(proxy.Spec.Listeners) != 1 {
				t.Fatalf("got %d listeners, want exactly 1 shared listener", len(proxy.Spec.Listeners))
			}
			listener := proxy.Spec.Listeners[0]

			if listener.Name != "shared" {
				t.Errorf("listener name = %q, want shared", listener.Name)
			}
			if listener.Port != 8443 {
				t.Errorf("listener port = %d, want 8443", listener.Port)
			}

			switch {
			case tt.wantTLS == "" && listener.TLS != nil:
				t.Errorf("listener has TLS %+v, want none", listener.TLS)
			case tt.wantTLS != "" && listener.TLS == nil:
				t.Errorf("listener has no TLS, want certificateRef %q", tt.wantTLS)
			case tt.wantTLS != "":
				if got := listener.TLS.CertificateRef.Name; got != tt.wantTLS {
					t.Errorf("certificateRef = %q, want %q", got, tt.wantTLS)
				}
			}
		})
	}
}

// TestRenderProxy_RendersServerDefaults pins the values the Proxy CRD
// defaults, which the render has to write out itself. CreateOrUpdate compares
// the rendered Proxy against the stored one, and the stored one carries the
// server's defaults, so any default left unrendered diffs on every reconcile.
// The expected values are stated literally rather than read back from the
// render's own constants: the point is that they match the CRD.
func TestRenderProxy_RendersServerDefaults(t *testing.T) {
	t.Parallel()

	gw := testGateway(func(gw *aigatewayv1alpha1.AIGateway) {
		gw.Spec.MCP = &aigatewayv1alpha1.MCPSpec{}
	})
	proxy := renderProxy(gw, testImage)

	if got := proxy.Spec.Replicas; got == nil || *got != 1 {
		t.Errorf("replicas = %v, want 1", derefOr(got, -1))
	}

	for _, listener := range proxy.Spec.Listeners {
		if got := listener.BindAddress; got == nil || *got != "0.0.0.0" {
			t.Errorf("listener %q bindAddress = %v, want 0.0.0.0", listener.Name, got)
		}
	}

	if len(proxy.Spec.FilterChains) < 2 {
		t.Fatalf("got %d chains, want the two selected capabilities", len(proxy.Spec.FilterChains))
	}
	for _, chain := range proxy.Spec.FilterChains {
		for _, filter := range chain.Filters {
			got := filter.FailureMode
			if got == nil || *got != praxisv1alpha1.FailureModeClosed {
				t.Errorf("chain %q filter %q failureMode = %v, want closed", chain.Name, filter.Name, got)
			}
		}
	}
}

func TestRenderProxy_Replicas(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		mutate func(*aigatewayv1alpha1.AIGateway)
		want   *int32
	}{
		{
			name:   "no runtime stanza renders the proxy default",
			mutate: nil,
			want:   new(int32(1)),
		},
		{
			name: "runtime without replicas renders the proxy default",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Runtime = &aigatewayv1alpha1.RuntimeSpec{}
			},
			want: new(int32(1)),
		},
		{
			name: "replicas are carried over",
			mutate: func(gw *aigatewayv1alpha1.AIGateway) {
				gw.Spec.Runtime = &aigatewayv1alpha1.RuntimeSpec{Replicas: new(int32(3))}
			},
			want: new(int32(3)),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gw := testGateway(tt.mutate)
			proxy := renderProxy(gw, testImage)

			if !reflect.DeepEqual(tt.want, proxy.Spec.Replicas) {
				t.Errorf("replicas = %v, want %v",
					derefOr(proxy.Spec.Replicas, -1), derefOr(tt.want, -1))
			}

			// The rendered Proxy must not alias the gateway's memory.
			if gw.Spec.Runtime != nil && gw.Spec.Runtime.Replicas != nil &&
				proxy.Spec.Replicas == gw.Spec.Runtime.Replicas {
				t.Error("rendered replicas alias the gateway's pointer")
			}
		})
	}
}

// TestRenderProxy_Identity covers what ties the generated Proxy to its
// gateway, and that the image is the one passed in.
func TestRenderProxy_Identity(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		image string
	}{
		{
			name:  "digest-pinned image",
			image: testImage,
		},
		{
			name:  "installation override",
			image: "registry.example.com/mirror/praxis:0.9.0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			gw := testGateway(nil)
			proxy := renderProxy(gw, tt.image)

			if proxy.Name != gw.Name {
				t.Errorf("proxy name = %q, want %q", proxy.Name, gw.Name)
			}
			if proxy.Namespace != gw.Namespace {
				t.Errorf("proxy namespace = %q, want %q", proxy.Namespace, gw.Namespace)
			}
			if proxy.Spec.Image != tt.image {
				t.Errorf("proxy image = %q, want %q", proxy.Spec.Image, tt.image)
			}
		})
	}
}

// TestRenderProxy_IsDeterministic guards against a reconcile hot loop: the
// reconciler writes the rendered Proxy through CreateOrUpdate.
func TestRenderProxy_IsDeterministic(t *testing.T) {
	t.Parallel()

	gw := testGateway(func(gw *aigatewayv1alpha1.AIGateway) {
		gw.Spec.Runtime = &aigatewayv1alpha1.RuntimeSpec{Replicas: new(int32(2))}
		gw.Spec.Endpoint.TLS = &aigatewayv1alpha1.EndpointTLSSpec{
			CertificateRef: aigatewayv1alpha1.LocalObjectReference{Name: "gateway-tls"},
		}
		gw.Spec.Inference = &aigatewayv1alpha1.InferenceSpec{
			ChatCompletions: &aigatewayv1alpha1.ChatCompletionsSpec{},
			Responses:       &aigatewayv1alpha1.ResponsesSpec{},
		}
		gw.Spec.MCP = &aigatewayv1alpha1.MCPSpec{}
	})

	first := renderProxy(gw, testImage)
	for i := range 10 {
		if got := renderProxy(gw, testImage); !reflect.DeepEqual(first, got) {
			t.Fatalf("render %d differs from the first\nfirst: %+v\ngot:   %+v", i+1, first, got)
		}
	}
}

func findChain(t *testing.T, proxy *praxisv1alpha1.Proxy, name string) praxisv1alpha1.ProxyFilterChain {
	t.Helper()
	for _, chain := range proxy.Spec.FilterChains {
		if chain.Name == name {
			return chain
		}
	}
	t.Fatalf("no chain named %q in the rendered proxy", name)
	return praxisv1alpha1.ProxyFilterChain{}
}

func derefOr[T any](p *T, fallback T) T {
	if p == nil {
		return fallback
	}
	return *p
}
