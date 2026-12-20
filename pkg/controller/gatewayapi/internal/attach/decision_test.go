package attach

import (
	"cmp"
	"net/http"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	gatewayv1 "sigs.k8s.io/gateway-api/apis/v1"

	"github.com/praxis-proxy/gateway-controller/pkg/controller/gatewayapi/internal/ir"
)

// decision is a case the conformance suite does not cover, decided from
// the specification.
type decision struct {
	name    string
	objects []any
	// gateway defaults to same-namespace.
	gateway string
	check   func(t *testing.T, c *cluster, in *Input, out *Output)
}

func decide(t *testing.T, decisions []decision) {
	t.Helper()

	for _, current := range decisions {
		t.Run(current.name, func(t *testing.T) {
			c := conformanceBase().add(suiteSecrets(), current.objects)
			in := c.input(cmp.Or(current.gateway, "same-namespace"))
			current.check(t, c, in, mustAttach(t, in))
		})
	}
}

// requireMessage checks that a condition explains itself with the text
// given.
func requireMessage(t *testing.T, conditions []metav1.Condition, kind string, text string) {
	t.Helper()

	at := slices.IndexFunc(conditions, func(condition metav1.Condition) bool { return condition.Type == kind })
	if at < 0 {
		t.Fatalf("no %s condition", kind)
	}
	if !strings.Contains(conditions[at].Message, text) {
		t.Errorf("%s message %q does not say %q", kind, conditions[at].Message, text)
	}
}

// decisionRoute is the route every rule decision is made on, with a last
// rule that always serves.
func decisionRoute(rules ...gatewayv1.HTTPRouteRule) *gatewayv1.HTTPRoute {
	parts := make([]any, 0, len(rules)+2)
	parts = append(parts, parent("same-namespace"))
	for _, current := range rules {
		parts = append(parts, current)
	}
	parts = append(parts, rule(match(prefix("/fallback")), backend("infra-backend-v2", 8080)))
	return route(infraNS, "decision", parts...)
}

// fallback is how the decision route's last rule is served.
func fallback(c *cluster, rules int) ir.Rule {
	return servedRule(c.source(infraNS, "decision", rules), anyHost, []ir.Match{matchPrefix("/fallback")},
		forwardTo(group(1, infraV2...)))
}

// dropped is a rule left out of what is served, which the route reports as
// PartiallyInvalid while its other rule serves.
func dropped(name, message string, unservable gatewayv1.HTTPRouteRule) decision {
	return decision{
		name:    name,
		objects: []any{decisionRoute(unservable)},
		check: func(t *testing.T, c *cluster, in *Input, out *Output) {
			requireRoutes(t, in, out, []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
				routeAccepted, routeResolved, partiallyInvalid,
			}}}})
			requireMessage(t, out.Routes[0].Parents[0].Conditions, string(gatewayv1.RouteConditionPartiallyInvalid),
				"Dropped Rule 0: "+message)
			requireServed(t, out, sameNamespaceRules(fallback(c, 1)))
		},
	}
}

// failsClosed is a rule behind a filter that cannot run, which answers 500
// rather than let its requests through, and is reported unresolved.
func failsClosed(name, message string, guarded gatewayv1.HTTPRouteRule) decision {
	return decision{
		name:    name,
		objects: []any{decisionRoute(guarded)},
		check: func(t *testing.T, c *cluster, in *Input, out *Output) {
			requireRoutes(t, in, out, []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonInvalidKind),
			}}}})
			conditions := out.Routes[0].Parents[0].Conditions
			requireMessage(t, conditions, string(gatewayv1.RouteConditionResolvedRefs), message)
			requireMessage(t, conditions, string(gatewayv1.RouteConditionResolvedRefs),
				"rules[0] answers 500 rather than serve without its filter")
			requireServed(t, out, sameNamespaceRules(
				servedRule(c.source(infraNS, "decision", 0), anyHost, []ir.Match{matchPrefix("/guarded")},
					answering(http.StatusInternalServerError)),
				fallback(c, 1)))
		},
	}
}

// failsClosedWider is a rule behind a filter that cannot run, with matches
// the proxy cannot express as written: it answers 500 on them with what
// cannot be expressed left out, which takes in every request written for,
// and says so.
func failsClosedWider(name, leftOut string, matches []ir.Match, guarded gatewayv1.HTTPRouteRule) decision {
	return decision{
		name:    name,
		objects: []any{decisionRoute(guarded)},
		check: func(t *testing.T, c *cluster, in *Input, out *Output) {
			requireRoutes(t, in, out, []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
				routeAccepted, unresolvedRoute(gatewayv1.RouteReasonInvalidKind),
			}}}})
			requireMessage(t, out.Routes[0].Parents[0].Conditions, string(gatewayv1.RouteConditionResolvedRefs),
				"rules[0] answers 500 rather than serve without its filter, on a wider match than written: "+leftOut)
			requireServed(t, out, sameNamespaceRules(
				servedRule(c.source(infraNS, "decision", 0), anyHost, matches, answering(http.StatusInternalServerError)),
				fallback(c, 1)))
		},
	}
}

// answered is a rule whose backends cannot all take requests, and how it
// is answered and reported.
func answered(name string, backend ir.Backend, resolved want, message string, refs ...gatewayv1.HTTPBackendRef) decision {
	parts := make([]any, 0, len(refs)+1)
	parts = append(parts, match(prefix("/answered")))
	for _, ref := range refs {
		parts = append(parts, ref)
	}
	return decision{
		name: name,
		objects: []any{decisionRoute(rule(parts...)),
			service(infraNS, "idle-backend", corev1.ServicePort{Protocol: corev1.ProtocolTCP, Port: 8080})},
		check: func(t *testing.T, c *cluster, in *Input, out *Output) {
			requireRoutes(t, in, out, []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
				routeAccepted, resolved,
			}}}})
			requireMessage(t, out.Routes[0].Parents[0].Conditions, string(gatewayv1.RouteConditionResolvedRefs), message)
			requireServed(t, out, sameNamespaceRules(
				servedRule(c.source(infraNS, "decision", 0), anyHost, []ir.Match{matchPrefix("/answered")}, backend),
				fallback(c, 1)))
		},
	}
}

func TestUnservableRules(t *testing.T) {
	headerFilter := func(modifier gatewayv1.HTTPHeaderFilter) gatewayv1.HTTPRouteFilter {
		return requestHeaderModifier(modifier)
	}
	v1 := backend("infra-backend-v1", 8080)
	gatekeeper := gatewayv1.HTTPRouteFilter{
		Type:         gatewayv1.HTTPRouteFilterExtensionRef,
		ExtensionRef: &gatewayv1.LocalObjectReference{Group: "example.com", Kind: "Auth", Name: "gatekeeper"},
	}
	regexPath := gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchRegularExpression), Value: new("/r.*")}
	regexVersion := gatewayv1.HTTPHeaderMatch{Type: new(gatewayv1.HeaderMatchRegularExpression), Name: "version", Value: "v.*"}

	decide(t, []decision{
		dropped("a regular expression path match", "matches[0]: regular expression path matches are not supported",
			rule(match(gatewayv1.HTTPPathMatch{Type: new(gatewayv1.PathMatchRegularExpression), Value: new("/r.*")}), v1)),
		dropped("a regular expression header match", "matches[1]: regular expression header matches are not supported",
			rule(match(prefix("/a")), match(gatewayv1.HTTPHeaderMatch{
				Type: new(gatewayv1.HeaderMatchRegularExpression), Name: "version", Value: "v.*",
			}), v1)),
		dropped("a query parameter match", "matches[0]: query parameter matches are not supported",
			rule(match(gatewayv1.HTTPQueryParamMatch{Name: "animal", Value: "whale"}), v1)),
		dropped("a header match value no request can carry", "matches[0]: the value matched on header version is not a header value",
			rule(match(header("version", "one\ntwo")), v1)),
		dropped("a RequestMirror filter", "filters[0]: RequestMirror filters are not supported",
			rule(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterRequestMirror,
				RequestMirror: &gatewayv1.HTTPRequestMirrorFilter{}}, v1)),
		dropped("a CORS filter", "filters[0]: CORS filters are not supported",
			rule(gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterCORS, CORS: &gatewayv1.HTTPCORSFilter{}}, v1)),
		dropped("a filter type this API version does not know", "filters[0]: filter type Teapot is not supported",
			rule(gatewayv1.HTTPRouteFilter{Type: "Teapot"}, v1)),
		dropped("a filter on a backendRef", "backendRefs[0]: filters on a backendRef are not supported",
			rule(backend("infra-backend-v1", 8080, headerFilter(gatewayv1.HTTPHeaderFilter{
				Set: setHeaders("X-Backend", "one"),
			})))),
		dropped("two actions on one header", "filters[0]: more than one action on header x-header",
			rule(headerFilter(gatewayv1.HTTPHeaderFilter{
				Set: setHeaders("X-Header", "one"), Remove: []string{"x-header"},
			}), v1)),
		dropped("a header value no request can carry", "filters[0]: the value given for header X-Header is not a header value",
			rule(headerFilter(gatewayv1.HTTPHeaderFilter{Add: setHeaders("X-Header", "one\r\ntwo")}), v1)),
		dropped("a header to remove that no request can carry", `filters[0]: "X Header" is not a header name`,
			rule(headerFilter(gatewayv1.HTTPHeaderFilter{Remove: []string{"X Header"}}), v1)),
		dropped("a request timeout", "timeouts other than 0s are not supported",
			rule(&gatewayv1.HTTPRouteTimeouts{Request: new(gatewayv1.Duration("10s"))}, v1)),
		dropped("a redirect status this API version does not know", "filters[0]: redirect status 399 is not supported",
			rule(requestRedirect(gatewayv1.HTTPRequestRedirectFilter{StatusCode: new(399)}))),

		failsClosed("an ExtensionRef filter", "rules[0].filters[0]: example.com/Auth gatekeeper is not a filter",
			rule(match(prefix("/guarded")), gatewayv1.HTTPRouteFilter{
				Type:         gatewayv1.HTTPRouteFilterExtensionRef,
				ExtensionRef: &gatewayv1.LocalObjectReference{Group: "example.com", Kind: "Auth", Name: "gatekeeper"},
			}, v1)),
		failsClosed("an ExternalAuth filter", "rules[0].filters[0]: ExternalAuth filters are not supported",
			rule(match(prefix("/guarded")), gatewayv1.HTTPRouteFilter{
				Type: gatewayv1.HTTPRouteFilterExternalAuth, ExternalAuth: &gatewayv1.HTTPExternalAuthFilter{},
			}, v1)),
		failsClosed("an ExtensionRef filter on a backendRef",
			"rules[0].backendRefs[0].filters[0]: example.com/Auth gatekeeper is not a filter",
			rule(match(prefix("/guarded")), backend("infra-backend-v1", 8080, gatewayv1.HTTPRouteFilter{
				Type:         gatewayv1.HTTPRouteFilterExtensionRef,
				ExtensionRef: &gatewayv1.LocalObjectReference{Group: "example.com", Kind: "Auth", Name: "gatekeeper"},
			}))),

		failsClosedWider("a guarded rule with a regular expression path match",
			"matches[0]: regular expression path matches are not supported", everything,
			rule(match(regexPath), gatekeeper, v1)),
		// a later match on the same header is ignored, as the api says, not
		// taken in place of the one left out
		failsClosedWider("a guarded rule with a regular expression header match",
			"matches[0]: regular expression header matches are not supported",
			[]ir.Match{matchPrefix("/a", headerIs("color", "blue"))},
			rule(match(prefix("/a"), regexVersion, header("version", "one"), header("color", "blue")), gatekeeper, v1)),
		failsClosedWider("a guarded rule with a query parameter match",
			"matches[0]: query parameter matches are not supported", []ir.Match{matchPrefix("/q")},
			rule(match(prefix("/q"), gatewayv1.HTTPQueryParamMatch{Name: "animal", Value: "whale"}), gatekeeper, v1)),
		failsClosedWider("a guarded rule with several matches, one of which cannot be expressed",
			"matches[1]: regular expression path matches are not supported",
			[]ir.Match{matchExact("/a", headerIs("version", "one")), matchPrefix("/")},
			rule(match(exact("/a"), header("version", "one")), match(regexPath), backend("infra-backend-v1", 8080, gatekeeper))),

		{
			name:    "a route whose every rule is dropped is not accepted",
			objects: []any{route(infraNS, "decision", parent("same-namespace"), rule(match(prefix("/a"), gatewayv1.HTTPQueryParamMatch{Name: "q", Value: "v"}), v1))},
			check: func(t *testing.T, _ *cluster, in *Input, out *Output) {
				requireListeners(t, in, out, []listenerWant{healthy("http", 0)})
				requireRoutes(t, in, out, []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
					rejectedRoute(gatewayv1.RouteReasonUnsupportedValue), routeResolved,
				}}}})
				requireMessage(t, out.Routes[0].Parents[0].Conditions, string(gatewayv1.RouteConditionAccepted),
					"Dropped Rule 0: matches[0]: query parameter matches are not supported")
				requireServed(t, out, sameNamespaceRules())
			},
		},
	})
}

func TestServedRules(t *testing.T) {
	decide(t, []decision{
		{
			name: "the forms the compile step decides on are handed over as written",
			objects: []any{decisionRoute(
				rule(match(prefix("/get"), gatewayv1.HTTPMethod("GET"), header("Version", "one"), header("version", "two")),
					&gatewayv1.HTTPRouteTimeouts{Request: new(gatewayv1.Duration("0s"))},
					gatewayv1.HTTPRouteFilter{
						Type:                   gatewayv1.HTTPRouteFilterResponseHeaderModifier,
						ResponseHeaderModifier: &gatewayv1.HTTPHeaderFilter{Set: setHeaders("X-Served-By", "praxis")},
					},
					gatewayv1.HTTPRouteFilter{Type: gatewayv1.HTTPRouteFilterURLRewrite, URLRewrite: &gatewayv1.HTTPURLRewriteFilter{
						Hostname: new(gatewayv1.PreciseHostname("rewritten.example.com")),
						Path: &gatewayv1.HTTPPathModifier{
							Type: gatewayv1.PrefixMatchHTTPPathModifier, ReplacePrefixMatch: new("/prefix"),
						},
					}},
					backend("infra-backend-v1", 8080)),
				rule(match(prefix("/redirect")), requestRedirect(gatewayv1.HTTPRequestRedirectFilter{
					Scheme: new("https"), Port: new(int32(8443)), StatusCode: new(http.StatusPermanentRedirect),
					Path: &gatewayv1.HTTPPathModifier{Type: gatewayv1.FullPathHTTPPathModifier, ReplaceFullPath: new("/moved")},
				})),
			)},
			check: func(t *testing.T, c *cluster, in *Input, out *Output) {
				requireRoutes(t, in, out, []routeWant{accepted(infraNS, "decision")})
				get := matchPrefix("/get", headerIs("version", "one"))
				get.Method = "GET"
				requireServed(t, out, sameNamespaceRules(
					servedRule(c.source(infraNS, "decision", 0), anyHost, []ir.Match{get}, forwardTo(group(1, infraV1...)),
						ir.Filter{ResponseHeaders: &ir.HeaderModifier{Set: irHeaders("X-Served-By", "praxis")}},
						ir.Filter{Rewrite: &ir.Rewrite{
							Hostname: "rewritten.example.com", Path: &ir.PathModifier{ReplacePrefixMatch: new("/prefix")},
						}}),
					servedRule(c.source(infraNS, "decision", 1), anyHost, []ir.Match{matchPrefix("/redirect")}, ir.Backend{},
						ir.Filter{Redirect: &ir.Redirect{
							Scheme: "https", Port: 8443, StatusCode: http.StatusPermanentRedirect,
							Path: &ir.PathModifier{ReplaceFullPath: new("/moved")},
						}}),
					fallback(c, 2)))
			},
		},
	})
}

func TestBackendAnswers(t *testing.T) {
	idle := backend("idle-backend", 8080)
	decide(t, []decision{
		answered("one backend that cannot be used fails the rule as a whole", answering(http.StatusInternalServerError),
			unresolvedRoute(gatewayv1.RouteReasonBackendNotFound), "answers 500 as a whole",
			backend("infra-backend-v1", 8080, weight(90)), backend("nonexistent", 8080, weight(10))),
		answered("a backend without ready endpoints gives up its share", forwardTo(group(9, infraV1...)),
			routeResolved, "forwards only to the backends with ready endpoints: Service gateway-conformance-infra/idle-backend has none",
			backend("infra-backend-v1", 8080, weight(9)), backend("idle-backend", 8080, weight(1))),
		answered("no backend with ready endpoints answers 503", answering(http.StatusServiceUnavailable),
			routeResolved, "answers 503: no ready endpoints behind Service gateway-conformance-infra/idle-backend", idle),
		answered("a backend weighted zero takes nothing, whatever it is", forwardTo(group(1, infraV1...)),
			unresolvedRoute(gatewayv1.RouteReasonBackendNotFound), "rules[0].backendRefs[1]: Service gateway-conformance-infra/nonexistent not found",
			backend("infra-backend-v1", 8080), backend("nonexistent", 8080, weight(0))),
		answered("backends that are all weighted zero leave nothing to forward to", answering(http.StatusInternalServerError),
			routeResolved, "answers 500: it has no backend to forward to",
			backend("infra-backend-v1", 8080, weight(0))),
		answered("a port that asks for another application protocol", answering(http.StatusInternalServerError),
			unresolvedRoute(gatewayv1.RouteReasonUnsupportedProtocol), "port 8081 has appProtocol kubernetes.io/h2c",
			backend("infra-backend-v1", 8081)),
		answered("a port the Service does not have", answering(http.StatusInternalServerError),
			unresolvedRoute(gatewayv1.RouteReasonBackendNotFound), "has no port 9090",
			backend("infra-backend-v1", 9090)),
		{
			name: "an ExternalName Service",
			objects: []any{decisionRoute(rule(match(prefix("/answered")), backend("external", 8080))), &corev1.Service{
				ObjectMeta: metav1.ObjectMeta{Namespace: infraNS, Name: "external"},
				Spec:       corev1.ServiceSpec{Type: corev1.ServiceTypeExternalName, ExternalName: "example.com"},
			}},
			check: func(t *testing.T, _ *cluster, in *Input, out *Output) {
				requireRoutes(t, in, out, []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
					routeAccepted, unresolvedRoute(gatewayv1.RouteReasonInvalidKind),
				}}}})
			},
		},
		{
			name: "endpoints that are not ready, or of the other family, or on another port are left out",
			objects: []any{
				decisionRoute(rule(match(prefix("/answered")), backend("mixed", 8080))),
				service(infraNS, "mixed", corev1.ServicePort{Name: "web", Protocol: corev1.ProtocolTCP, Port: 8080}),
				func() *discoveryv1.EndpointSlice {
					slice := endpointSlice(infraNS, "mixed", discoveryv1.AddressTypeIPv4,
						[]discoveryv1.EndpointPort{endpointPort("web", 3000)}, "10.9.0.2", "10.9.0.1", "fd00::1", "10.9.0.3")
					slice.Endpoints[3].Conditions.Ready = new(false)
					slice.Endpoints = append(slice.Endpoints, discoveryv1.Endpoint{Addresses: []string{"10.9.0.1"}})
					return slice
				}(),
				func() *discoveryv1.EndpointSlice {
					slice := endpointSlice(infraNS, "mixed", discoveryv1.AddressTypeIPv6,
						[]discoveryv1.EndpointPort{endpointPort("web", 3000)}, "fd00::2")
					return slice
				}(),
				func() *discoveryv1.EndpointSlice {
					slice := endpointSlice(infraNS, "mixed", discoveryv1.AddressTypeFQDN,
						[]discoveryv1.EndpointPort{endpointPort("web", 3000)}, "pod.example.com")
					return slice
				}(),
				func() *discoveryv1.EndpointSlice {
					slice := endpointSlice(infraNS, "mixed", discoveryv1.AddressTypeIPv4,
						[]discoveryv1.EndpointPort{endpointPort("metrics", 9090)}, "10.9.0.9")
					slice.Name = "mixed-metrics"
					return slice
				}(),
			},
			check: func(t *testing.T, c *cluster, _ *Input, out *Output) {
				requireServed(t, out, sameNamespaceRules(
					servedRule(c.source(infraNS, "decision", 0), anyHost, []ir.Match{matchPrefix("/answered")},
						forwardTo(group(1, "10.9.0.1", "10.9.0.2", "fd00::2"))),
					fallback(c, 1)))
			},
		},
	})
}

// decisionGateway is a Gateway of the infra namespace for the listener
// decisions.
func decisionGateway(listeners ...gatewayv1.Listener) *gatewayv1.Gateway {
	return gateway("decision", listeners...)
}

func httpsDecision(parts ...any) gatewayv1.Listener {
	return listener("https", gatewayv1.HTTPSProtocolType, 443,
		append([]any{certificateRef(infraCertificate, "")}, parts...)...)
}

// refusedOnly is the status of a Gateway whose one listener is refused.
func refusedOnly(name string, cluster *cluster, refusal want, resolved want) scenario {
	return scenario{
		name:     name,
		cluster:  cluster,
		gateway:  "decision",
		accepted: fails(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
		listeners: []listenerWant{{
			name: "https", kinds: httpRouteKinds, conditions: []want{refusal, resolved, notConflicted},
		}},
		served: nothingServed,
	}
}

func TestListenerDecisions(t *testing.T) {
	withOptions := httpsDecision()
	withOptions.TLS.Options = map[gatewayv1.AnnotationKey]gatewayv1.AnnotationValue{"example.com/min-version": "1.3"}
	withoutTLS := listener("https", gatewayv1.HTTPSProtocolType, 443)
	validatingClients := decisionGateway(httpsDecision())
	validatingClients.Spec.TLS = &gatewayv1.GatewayTLSConfig{Frontend: &gatewayv1.FrontendTLSConfig{
		Default: gatewayv1.TLSConfig{Validation: &gatewayv1.FrontendTLSValidation{
			CACertificateRefs: []gatewayv1.ObjectReference{{Kind: "ConfigMap", Name: "ca"}},
		}},
	}}
	withParameters := decisionGateway(listener("http", gatewayv1.HTTPProtocolType, 80))
	withParameters.Spec.Infrastructure = &gatewayv1.GatewayInfrastructure{
		ParametersRef: &gatewayv1.LocalParametersReference{Kind: "ConfigMap", Name: "parameters"},
	}
	opaque := tlsSecret(infraNS, "opaque")
	opaque.Type = corev1.SecretTypeOpaque
	conflicted := []want{
		refusedListener(gatewayv1.ListenerReasonPortUnavailable), listenerResolved,
		holds(gatewayv1.ListenerConditionConflicted, gatewayv1.ListenerReasonProtocolConflict),
	}

	run(t, []scenario{
		refusedOnly("tls options are refused rather than ignored",
			conformanceBase().add(suiteSecrets(), decisionGateway(withOptions)),
			refusedListener(gatewayv1.ListenerReasonUnsupportedValue), listenerResolved),
		refusedOnly("more than one certificate reference is refused",
			conformanceBase().add(suiteSecrets(), decisionGateway(httpsDecision(certificateRef(infraCertificate, "")))),
			refusedListener(gatewayv1.ListenerReasonUnsupportedValue), listenerResolved),
		refusedOnly("an HTTPS listener without tls is invalid",
			conformanceBase().add(suiteSecrets(), decisionGateway(withoutTLS)),
			refusedListener(gatewayv1.ListenerReasonInvalid), listenerResolved),
		refusedOnly("client certificate validation is refused rather than ignored",
			conformanceBase().add(suiteSecrets(), validatingClients),
			refusedListener(gatewayv1.ListenerReasonUnsupportedValue), listenerResolved),
		{
			name:     "a Secret that is not of type kubernetes.io/tls",
			cluster:  conformanceBase().add(suiteSecrets(), opaque, decisionGateway(listener("https", gatewayv1.HTTPSProtocolType, 443, certificateRef("opaque", "")))),
			gateway:  "decision",
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{{name: "https", kinds: httpRouteKinds, conditions: []want{
				listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonInvalidCertificateRef), notConflicted,
			}}},
			served: nothingServed,
		},
		{
			// permission is asked first, so nothing is learnt about what is
			// in the other namespace
			name: "a reference into another namespace without a grant, to a kind that cannot be a certificate",
			cluster: conformanceBase().add(suiteSecrets(), decisionGateway(listener("https", gatewayv1.HTTPSProtocolType, 443,
				gatewayv1.SecretObjectReference{Kind: new(gatewayv1.Kind("ConfigMap")), Name: "certificate",
					Namespace: new(gatewayv1.Namespace(webNS))}))),
			gateway:  "decision",
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{{name: "https", kinds: httpRouteKinds, conditions: []want{
				listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonRefNotPermitted), notConflicted,
			}}},
			served: nothingServed,
		},
		{
			name: "listeners that share a port with another protocol are all refused",
			cluster: conformanceBase().add(suiteSecrets(), decisionGateway(
				listener("http-8080", gatewayv1.HTTPProtocolType, 8080),
				listener("https-8080", gatewayv1.HTTPSProtocolType, 8080, certificateRef(infraCertificate, "")),
				listener("http", gatewayv1.HTTPProtocolType, 80),
				listener("tcp-80", gatewayv1.TCPProtocolType, 80))),
			gateway:  "decision",
			accepted: holds(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{
				{name: "http-8080", kinds: httpRouteKinds, conditions: conflicted},
				{name: "https-8080", kinds: httpRouteKinds, conditions: conflicted},
				healthy("http", 0),
				withoutRouteKinds("tcp-80",
					refusedListener(gatewayv1.ListenerReasonUnsupportedProtocol), listenerResolved, notConflicted),
			},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
		{
			name: "a Selector without a selector admits nothing",
			cluster: conformanceBase().add(suiteSecrets(), decisionGateway(
				listener("http", gatewayv1.HTTPProtocolType, 80, gatewayv1.NamespacesFromSelector))),
			gateway:  "decision",
			accepted: fails(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonListenersNotValid),
			listeners: []listenerWant{{name: "http", kinds: httpRouteKinds, conditions: []want{
				refusedListener(gatewayv1.ListenerReasonInvalid), listenerResolved, notConflicted,
			}}},
			served: nothingServed,
		},
		{
			// attachment does not wait on the Gateway either
			name: "Gateway parameters are refused rather than ignored",
			cluster: conformanceBase().add(suiteSecrets(), withParameters,
				route(infraNS, "decision", parent("decision"), rule(backend("infra-backend-v1", 8080)))),
			gateway:   "decision",
			accepted:  fails(gatewayv1.GatewayConditionAccepted, gatewayv1.GatewayReasonInvalidParameters),
			listeners: []listenerWant{healthy("http", 1)},
			routes:    []routeWant{accepted(infraNS, "decision")},
			served:    nothingServed,
		},
	})
}

// twoListeners is a Gateway whose two listeners take a route that names
// neither.
func twoListeners() *cluster {
	return conformanceBase().add(suiteSecrets(),
		decisionGateway(
			listener("a", gatewayv1.HTTPProtocolType, 80, gatewayv1.Hostname("a.example.com")),
			listener("b", gatewayv1.HTTPProtocolType, 80, gatewayv1.Hostname("*.b.example.com"))),
		route(infraNS, "decision", parent("decision"),
			gatewayv1.Hostname("*.example.com"),
			rule(match(prefix("/zero")), backend("infra-backend-v1", 8080)),
			rule(match(prefix("/one")), backend("infra-backend-v2", 8080))))
}

func TestAttachmentDecisions(t *testing.T) {
	run(t, []scenario{
		{
			// the narrower of two hostnames is what both take
			name:      "a wildcard route takes the listener's narrower hostnames",
			cluster:   twoListeners(),
			gateway:   "decision",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("a", 1), healthy("b", 1)},
			routes:    []routeWant{accepted(infraNS, "decision")},
			served: func(c *cluster) *ir.Gateway {
				zero, one := c.source(infraNS, "decision", 0), c.source(infraNS, "decision", 1)
				rules := func(hostname string) []ir.Rule {
					return []ir.Rule{
						servedRule(zero, []string{hostname}, []ir.Match{matchPrefix("/zero")}, forwardTo(group(1, infraV1...))),
						servedRule(one, []string{hostname}, []ir.Match{matchPrefix("/one")}, forwardTo(group(1, infraV2...))),
					}
				}
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP,
					servedListener("a", "a.example.com", nil, rules("a.example.com")...),
					servedListener("b", "*.b.example.com", nil, rules("*.b.example.com")...))}}
			},
		},
		{
			name: "a parentRef by port takes only the listeners on it",
			cluster: conformanceBase().add(suiteSecrets(),
				decisionGateway(listener("http", gatewayv1.HTTPProtocolType, 80),
					listener("https", gatewayv1.HTTPSProtocolType, 443, certificateRef(infraCertificate, ""))),
				route(infraNS, "decision", parent("decision", int32(443)), parent("decision", int32(8443)),
					rule(backend("infra-backend-v1", 8080)))),
			gateway:   "decision",
			accepted:  gatewayAcceptedWant,
			listeners: []listenerWant{healthy("http", 0), healthy("https", 1)},
			routes: []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{
				{routeAccepted, routeResolved},
				{rejectedRoute(gatewayv1.RouteReasonNoMatchingParent), routeResolved},
			}}},
			served: func(c *cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{
					port(80, ir.ProtocolHTTP, servedListener("http", "", nil)),
					port(443, ir.ProtocolHTTPS, servedListener("https", "", infraCertificateRef, servedRule(
						c.source(infraNS, "decision", 0), anyHost, everything, forwardTo(group(1, infraV1...))))),
				}}
			},
		},
		{
			name: "a listener that takes no HTTPRoute does not take the route",
			cluster: conformanceBase().add(suiteSecrets(),
				decisionGateway(listener("http", gatewayv1.HTTPProtocolType, 80, routeKind("GRPCRoute"))),
				route(infraNS, "decision", parent("decision"), rule(backend("infra-backend-v1", 8080)))),
			gateway:  "decision",
			accepted: gatewayAcceptedWant,
			listeners: []listenerWant{withoutRouteKinds("http",
				listenerAccepted, unresolvedListener(gatewayv1.ListenerReasonInvalidRouteKinds), notConflicted)},
			routes: []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
				rejectedRoute(gatewayv1.RouteReasonNotAllowedByListeners), routeResolved,
			}}}},
			served: func(*cluster) *ir.Gateway {
				return &ir.Gateway{Ports: []ir.Port{port(80, ir.ProtocolHTTP, servedListener("http", "", nil))}}
			},
		},
	})
}

func TestMarkUnservedOnOneListener(t *testing.T) {
	c := twoListeners()
	in := c.input("decision")
	out := mustAttach(t, in)
	zero, one := c.source(infraNS, "decision", 0), c.source(infraNS, "decision", 1)

	out.MarkUnserved("a", one, "needs too many markers")
	requireListeners(t, in, out, []listenerWant{healthy("a", 1), healthy("b", 1)})
	requireRoutes(t, in, out, []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
		routeAccepted, routeResolved, partiallyInvalid,
	}}}})
	requireMessage(t, out.Routes[0].Parents[0].Conditions, string(gatewayv1.RouteConditionPartiallyInvalid),
		"Dropped Rule 1 on listener a: needs too many markers")

	// a listener left with no rule of the route still counts it while the
	// route stands on another
	out.MarkUnserved("a", zero, "needs too many markers")
	requireListeners(t, in, out, []listenerWant{healthy("a", 1), healthy("b", 1)})
	requireRoutes(t, in, out, []routeWant{{namespace: infraNS, name: "decision", parents: [][]want{{
		routeAccepted, routeResolved, partiallyInvalid,
	}}}})
	if rules := out.Gateway.Ports[0].Listeners[0].Rules; rules != nil {
		t.Errorf("listener a still serves %d rules", len(rules))
	}
	if rules := out.Gateway.Ports[0].Listeners[1].Rules; len(rules) != 2 {
		t.Errorf("listener b serves %d rules, want 2", len(rules))
	}
}
